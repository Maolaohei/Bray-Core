package splithttp

import (
	"io"
	"sync"

	"github.com/xtls/xray-core/common/http2"
)

// chromiumStreamBufferedFrames lets a producer stay ahead of an HTTP/2 write
// without turning a slow flow-controlled peer into unbounded memory growth.
// Full frames that cannot be sent yet leave the newest partial frame open,
// giving later source writes a chance to arrive before it is drained.
const chromiumStreamBufferedFrames = 8

type streamChunkBuffer struct {
	data [http2.DataFrameHeaderLen + chromiumStreamChunkSize]byte
}

var streamChunkBufferPool = sync.Pool{
	New: func() any { return new(streamChunkBuffer) },
}

// streamChunkPipe is a bounded in-memory byte queue between an upload source
// and the HTTP/2 request-body reader. Unlike a byte-count-only coalescer, it
// seals full chunks while keeping the trailing partial chunk open behind
// queued work. Whether several source writes meet in that tail depends on
// their actual overlap with the reader, as in Chromium's upload pipeline.
type streamChunkPipe struct {
	mu     sync.Mutex
	limit  int
	max    int
	wakeAt int
	reads  *sync.Cond
	writes *sync.Cond

	buffered int
	// ready is a FIFO ring of sealed chunks.
	ready      []*streamChunkBuffer
	head, used int
	readOffset int
	// The reader borrows a chunk until it has supplied all of its bytes.
	current      *streamChunkBuffer
	currentLen   int
	currentOff   int
	tail         *streamChunkBuffer
	tailLen      int
	writerClosed bool
	readerClosed bool
}

type streamChunkPipeReader struct {
	pipe *streamChunkPipe
}

type streamChunkPipeWriter struct {
	pipe *streamChunkPipe
}

func newChromiumStreamPipe(limit int) (io.ReadCloser, io.WriteCloser) {
	if limit <= 0 || limit > chromiumStreamChunkSize {
		limit = chromiumStreamChunkSize
	}
	p := &streamChunkPipe{
		limit: limit,
		max:   chromiumStreamBufferedFrames * limit,
		// Refill in small bursts. Waking the writer after every single frame
		// would ping-pong the two goroutines while only a sliver of room exists.
		wakeAt: (chromiumStreamBufferedFrames - 2) * limit,
		ready:  make([]*streamChunkBuffer, chromiumStreamBufferedFrames+1),
	}
	p.reads = sync.NewCond(&p.mu)
	p.writes = sync.NewCond(&p.mu)
	return &streamChunkPipeReader{pipe: p}, &streamChunkPipeWriter{pipe: p}
}

func (w *streamChunkPipeWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c := w.pipe
	c.mu.Lock()
	defer c.mu.Unlock()

	written := 0
	for len(p) > 0 {
		if c.readerClosed || c.writerClosed {
			return written, io.ErrClosedPipe
		}
		for c.buffered >= c.max && !c.readerClosed {
			if c.writerClosed {
				return written, io.ErrClosedPipe
			}
			c.writes.Wait()
		}
		if c.readerClosed || c.writerClosed {
			return written, io.ErrClosedPipe
		}
		if c.tail == nil {
			c.tail = streamChunkBufferPool.Get().(*streamChunkBuffer)
		}
		room := c.limit - c.tailLen
		if credit := c.max - c.buffered; room > credit {
			room = credit
		}
		start := http2.DataFrameHeaderLen + c.tailLen
		n := copy(c.tail.data[start:start+room], p)
		c.tailLen += n
		c.buffered += n
		written += n
		p = p[n:]
		if c.tailLen == c.limit {
			next := (c.head + c.used) % len(c.ready)
			c.ready[next] = c.tail
			c.used++
			c.tail = nil
			c.tailLen = 0
		}
		c.reads.Signal()
	}
	return written, nil
}

func (w *streamChunkPipeWriter) Close() error {
	c := w.pipe
	c.mu.Lock()
	c.writerClosed = true
	c.reads.Broadcast()
	c.writes.Broadcast()
	c.mu.Unlock()
	return nil
}

func (p *streamChunkPipe) takeCurrent() bool {
	if p.current != nil {
		return true
	}
	if p.used > 0 {
		p.current = p.ready[p.head]
		p.ready[p.head] = nil
		p.head = (p.head + 1) % len(p.ready)
		p.used--
		p.currentLen = p.limit
		p.currentOff = 0
		return true
	}
	if p.tail != nil {
		p.current = p.tail
		p.currentLen = p.tailLen
		p.currentOff = 0
		p.tail = nil
		p.tailLen = 0
		return true
	}
	return false
}

func (r *streamChunkPipeReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c := r.pipe
	c.mu.Lock()
	defer c.mu.Unlock()

	for {
		if c.readerClosed {
			return 0, io.ErrClosedPipe
		}
		if c.takeCurrent() {
			start := http2.DataFrameHeaderLen + c.currentOff
			n := copy(p, c.current.data[start:start+(c.currentLen-c.currentOff)])
			c.currentOff += n
			c.buffered -= n
			if c.currentOff == c.currentLen {
				streamChunkBufferPool.Put(c.current)
				c.current = nil
				c.currentLen = 0
				c.currentOff = 0
			}
			if c.buffered <= c.wakeAt {
				c.writes.Signal()
			}
			return n, nil
		}
		if c.writerClosed {
			return 0, io.EOF
		}
		c.reads.Wait()
	}
}

// NextDirectFrames transfers ready payload buffers to the HTTP/2 transport.
// Each reserved header prefix stays at the front so the transport can frame
// the payload without copying it. Taking a burst amortizes queue locking,
// flow-control reservation and frame-writer locking downstream.
func (r *streamChunkPipeReader) NextDirectFrames(dst []http2.DirectFrame) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	c := r.pipe
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		if c.readerClosed {
			return 0, io.ErrClosedPipe
		}
		if c.current != nil {
			return 0, io.ErrNoProgress
		}
		taken := 0
		for taken < len(dst) && c.takeCurrent() {
			buf := c.current
			n := c.currentLen
			c.current = nil
			c.currentLen = 0
			c.currentOff = 0
			c.buffered -= n
			dst[taken] = http2.MakeDirectFrame(buf.data[:http2.DataFrameHeaderLen+n], n, buf)
			taken++
		}
		if taken > 0 {
			if c.buffered <= c.wakeAt {
				c.writes.Signal()
			}
			return taken, nil
		}
		if c.writerClosed {
			return 0, io.EOF
		}
		c.reads.Wait()
	}
}

func (r *streamChunkPipeReader) ReleaseDirectFrame(frame http2.DirectFrame) {
	owner := frame.Owner()
	if owner == nil {
		return
	}
	if buf, ok := owner.(*streamChunkBuffer); ok {
		streamChunkBufferPool.Put(buf)
	}
}

func (r *streamChunkPipeReader) Close() error {
	c := r.pipe
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.readerClosed {
		return nil
	}
	c.readerClosed = true
	if c.current != nil {
		streamChunkBufferPool.Put(c.current)
		c.current = nil
	}
	if c.tail != nil {
		streamChunkBufferPool.Put(c.tail)
		c.tail = nil
	}
	for i := 0; i < c.used; i++ {
		idx := (c.head + i) % len(c.ready)
		streamChunkBufferPool.Put(c.ready[idx])
		c.ready[idx] = nil
	}
	c.used = 0
	c.head = 0
	c.buffered = 0
	c.reads.Broadcast()
	c.writes.Broadcast()
	return nil
}

var _ http2.DirectFrameReader = (*streamChunkPipeReader)(nil)
