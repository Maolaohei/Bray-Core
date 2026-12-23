package splithttp

import (
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/xtls/xray-core/common/http2"
)

const (
	// Leave room for the DATA frame header in one full 16 KiB HTTP/2 frame,
	// which fits one Chrome-sized TLS record without splitting it.
	chromiumStreamChunkSize = http2.DefaultMaxStreamBufferBytes

	// A stream can end or a request can be interactive before a full frame is
	// available. Bound how long a partial chunk is retained. Continuous bulk
	// uploads fill the chunk immediately; this only delays sparse writes.
	chromiumStreamCoalesceDelay = 500 * time.Microsecond
)

// chromiumResponseCoalescing reports whether the server-side full-frame
// response prototype is selected. Source-boundary shaping is intentionally
// not layered under it: the handler's writes are handed to net/http as-is.
func chromiumResponseCoalescing(browser, policy string) bool {
	return browser == H2BrowserChromium && policy != "source"
}

// effectiveStreamFlushDelay resolves the XHTTP tuning option. Zero selects
// the Chromium prototype default; a negative option disables coalescing.
func effectiveStreamFlushDelay(configured time.Duration) time.Duration {
	if configured < 0 {
		return 0
	}
	if configured == 0 {
		return chromiumStreamCoalesceDelay
	}
	return configured
}

// streamBodyReader combines writes from an in-memory pipe into full
// Chromium-sized upload chunks. The original pipe exposed each source buffer
// as a separate Read, which made stream-up/stream-one issue 8 KiB DATA frames
// even though packet-up already issued full-sized frames. A bounded read deadline flushes
// a trailing partial chunk instead of waiting indefinitely for more data.
type streamBodyReader struct {
	pipe  net.Conn
	limit int
	delay time.Duration
}

func isReadDeadlineExceeded(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	// Some net.Conn wrappers preserve Timeout but do not unwrap to the exact
	// os.ErrDeadlineExceeded sentinel. Our read deadline is only used as the
	// quiet-burst flush signal.
	var timeout net.Error
	return errors.As(err, &timeout) && timeout.Timeout()
}

func newStreamBodyReader(pipe net.Conn, limit int, delay time.Duration) *streamBodyReader {
	if limit <= 0 || limit > chromiumStreamChunkSize {
		limit = chromiumStreamChunkSize
	}
	return &streamBodyReader{pipe: pipe, limit: limit, delay: delay}
}

func (r *streamBodyReader) Close() error {
	return r.pipe.Close()
}

func (r *streamBodyReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(p) > r.limit {
		// Keep one Chrome-sized frame even if an explicit scratch setting or a
		// peer allowance lets the HTTP/2 writer offer a larger buffer.
		p = p[:r.limit]
	}
	n, err := r.pipe.Read(p)
	if err != nil || n == 0 || n == len(p) || r.delay <= 0 {
		return n, err
	}
	if err := r.pipe.SetReadDeadline(time.Now().Add(r.delay)); err != nil {
		return n, nil
	}
	for n < len(p) {
		m, readErr := r.pipe.Read(p[n:])
		n += m
		if readErr == nil {
			continue
		}
		_ = r.pipe.SetReadDeadline(time.Time{})
		if isReadDeadlineExceeded(readErr) {
			// The deadline ending a quiet burst is our flush signal, not an
			// error in the upload. The next Read establishes a new deadline.
			return n, nil
		}
		return n, readErr
	}
	_ = r.pipe.SetReadDeadline(time.Time{})
	return n, nil
}

// streamSourceChunkReader is the boundary-preserving alternative to the
// timer-assisted full-frame coalescer. A net.Pipe Read returns after the
// Write that fed it has been consumed, so one Read reflects one application
// write (capped at limit) rather than being held open until a fixed frame
// fills. A 64 KiB write becomes four 16,375-byte slices and one 36-byte
// tail, like the observed Chrome upload; an 8 KiB write stays an 8 KiB
// frame. No bytes are added, and there is no delay waiting for unrelated
// writes to fill a nominal frame.
type streamSourceChunkReader struct {
	pipe  net.Conn
	limit int
}

func newStreamSourceChunkReader(pipe net.Conn, limit int) *streamSourceChunkReader {
	if limit <= 0 || limit > chromiumStreamChunkSize {
		limit = chromiumStreamChunkSize
	}
	return &streamSourceChunkReader{pipe: pipe, limit: limit}
}

func (r *streamSourceChunkReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(p) > r.limit {
		p = p[:r.limit]
	}
	return r.pipe.Read(p)
}

func (r *streamSourceChunkReader) Close() error { return r.pipe.Close() }

// responseCoalescer batches a streaming response into Chromium-sized DATA
// frames. It is attached only to explicitly configured Chromium servers;
// callers synchronize access with httpServerConn.Mutex.
//
// A single lazily started worker owns the reusable timer. Full chunks bypass
// both the staging buffer and the timer. This avoids allocating a new
// time.AfterFunc closure for every partial write on a sustained bulk stream.
type responseCoalescer struct {
	pending    []byte
	generation uint64
	scheduled  bool
	err        error
	delay      time.Duration
	wake       chan uint64
	stop       chan struct{}
	closed     bool
}

func (c *httpServerConn) writeAndFlushLocked(p []byte) error {
	n, err := c.ResponseWriter.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err == nil {
		c.ResponseWriter.(http.Flusher).Flush()
	}
	return err
}

// scheduleLocked tells the timer worker to flush the current partial chunk.
// The latest generation replaces any queued stale wakeup.
func (b *responseCoalescer) scheduleLocked(c *httpServerConn) {
	if b.scheduled {
		return
	}
	b.generation++
	generation := b.generation
	if b.wake == nil {
		b.wake = make(chan uint64, 1)
		b.stop = make(chan struct{})
		go c.runResponseCoalescerWorker()
	}
	for {
		select {
		case b.wake <- generation:
			b.scheduled = true
			return
		default:
			select {
			case <-b.wake:
			default:
			}
		}
	}
}

func resetResponseTimer(timer *time.Timer, delay time.Duration) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(delay)
}

func (c *httpServerConn) runResponseCoalescerWorker() {
	b := c.coalescer
	delay := b.delay
	if delay <= 0 {
		delay = chromiumStreamCoalesceDelay
	}
	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()
	for {
		var generation uint64
		select {
		case <-b.stop:
			return
		case generation = <-b.wake:
		}
		resetResponseTimer(timer, delay)
		for {
			select {
			case <-b.stop:
				return
			case next := <-b.wake:
				generation = next
				resetResponseTimer(timer, delay)
			case <-timer.C:
				c.Lock()
				if !b.closed && b.scheduled && b.generation == generation {
					if len(b.pending) > 0 {
						if err := c.writeAndFlushLocked(b.pending); err != nil {
							b.err = err
						}
						b.pending = b.pending[:0]
					}
					b.scheduled = false
					b.generation++
				}
				// This worker exits after its delay expires. A later partial
				// burst starts a fresh worker lazily under the same lock.
				b.wake = nil
				b.stop = nil
				c.Unlock()
				return
			}
		}
	}
}

func (b *responseCoalescer) writeLocked(c *httpServerConn, p []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	if len(p) == 0 {
		return 0, nil
	}
	original := len(p)

	// With no staged prefix, complete chunks need no copy into pending:
	// ResponseWriter consumes its argument before returning. Invalidate any
	// timer from an earlier partial burst before exposing these full chunks.
	if len(b.pending) == 0 && len(p) >= chromiumStreamChunkSize {
		b.generation++
		b.scheduled = false
		full := len(p) / chromiumStreamChunkSize * chromiumStreamChunkSize
		for offset := 0; offset < full; offset += chromiumStreamChunkSize {
			if err := c.writeAndFlushLocked(p[offset : offset+chromiumStreamChunkSize]); err != nil {
				b.err = err
				return 0, err
			}
		}
		p = p[full:]
		if len(p) == 0 {
			return original, nil
		}
	}

	if len(p) > 0 && b.pending == nil {
		b.pending = make([]byte, 0, chromiumStreamChunkSize)
	}
	for len(p) > 0 {
		space := chromiumStreamChunkSize - len(b.pending)
		take := min(space, len(p))
		b.pending = append(b.pending, p[:take]...)
		p = p[take:]
		if len(b.pending) == chromiumStreamChunkSize {
			// A full chunk is flushed immediately and invalidates the token
			// of a timer that may still be waiting for a partial prefix.
			b.generation++
			b.scheduled = false
			if err := c.writeAndFlushLocked(b.pending); err != nil {
				b.pending = b.pending[:0]
				b.err = err
				return 0, err
			}
			b.pending = b.pending[:0]
		}
	}
	if len(b.pending) > 0 {
		b.scheduleLocked(c)
	}
	return original, nil
}

func (c *httpServerConn) closeCoalescedLocked() error {
	b := c.coalescer
	if b == nil {
		return nil
	}
	if !b.closed {
		b.closed = true
		b.generation++
		b.scheduled = false
		if b.stop != nil {
			close(b.stop)
		}
	}
	err := b.err
	if err == nil && len(b.pending) > 0 {
		err = c.writeAndFlushLocked(b.pending)
		if err != nil {
			b.err = err
		}
	}
	b.pending = b.pending[:0]
	return err
}
