package splithttp

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func coalesceTestPayload(n int) []byte {
	p := make([]byte, n)
	for i := range p {
		p[i] = byte(i*37 + (i>>8)*13)
	}
	return p
}

func netPipeForCoalesceTest(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() {
		a.Close()
		b.Close()
	})
	return a, b
}

func TestStreamBodyReaderFillsChunksAndKeepsTailOnEOF(t *testing.T) {
	pipeReader, pipeWriter := netPipeForCoalesceTest(t)

	const chunk = chromiumStreamChunkSize
	payload := coalesceTestPayload(1<<20 + 137)
	reader := newStreamBodyReader(pipeReader, chromiumStreamChunkSize, 2*time.Second)
	writeErr := make(chan error, 1)
	go func() {
		for off := 0; off < len(payload); off += 8192 {
			end := min(off+8192, len(payload))
			if n, err := pipeWriter.Write(payload[off:end]); err != nil || n != end-off {
				writeErr <- errors.New("short or failed pipe write")
				return
			}
		}
		writeErr <- pipeWriter.Close()
	}()

	got := make([]byte, 0, len(payload))
	var chunkSizes []int
	buf := make([]byte, chunk)
	for {
		n, err := reader.Read(buf)
		if n > 0 {
			chunkSizes = append(chunkSizes, n)
			got = append(got, buf[:n]...)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Read returned %v after %d bytes", err, len(got))
		}
		if n == 0 {
			t.Fatal("Read made no progress without an error")
		}
	}
	if err := <-writeErr; err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("coalesced upload changed the payload")
	}
	wantChunks := (len(payload) + chunk - 1) / chunk
	if len(chunkSizes) != wantChunks {
		t.Fatalf("got %d reads for %d bytes, want %d chunks of at most %d bytes: %v", len(chunkSizes), len(payload), wantChunks, chunk, chunkSizes)
	}
	for i, n := range chunkSizes[:len(chunkSizes)-1] {
		if n != chunk {
			t.Fatalf("chunk %d has %d bytes, want %d", i, n, chunk)
		}
	}
	if tail := len(payload) % chunk; chunkSizes[len(chunkSizes)-1] != tail {
		t.Fatalf("last read = %d, want %d", chunkSizes[len(chunkSizes)-1], tail)
	}
}

func TestStreamBodyReaderFlushesQuietPartialChunk(t *testing.T) {
	pipeReader, pipeWriter := netPipeForCoalesceTest(t)
	const delay = 20 * time.Millisecond
	reader := newStreamBodyReader(pipeReader, chromiumStreamChunkSize, delay)
	writeErr := make(chan error, 1)
	go func() {
		_, err := pipeWriter.Write([]byte("hello"))
		writeErr <- err
	}()

	type result struct {
		data []byte
		err  error
		at   time.Time
	}
	resultCh := make(chan result, 1)
	readNext := func() {
		go func() {
			buf := make([]byte, chromiumStreamChunkSize)
			n, err := reader.Read(buf)
			resultCh <- result{data: buf[:n], err: err, at: time.Now()}
		}()
	}
	readNext()
	select {
	case err := <-writeErr:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("the source write remains blocked")
	}
	select {
	case first := <-resultCh:
		if first.err != nil || string(first.data) != "hello" {
			t.Fatalf("first partial read = %q, %v", first.data, first.err)
		}
		if time.Since(first.at) > time.Second {
			t.Fatal("partial chunk was not flushed promptly")
		}
	case <-time.After(2*delay + time.Second):
		t.Fatal("quiet partial chunk was not flushed")
	}
	// A second reader is waiting while the connection stays open. It must
	// receive the next write after the first reader cleared its deadline.
	go func() {
		_, err := pipeWriter.Write([]byte("again"))
		writeErr <- err
	}()
	readNext()
	select {
	case err := <-writeErr:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("the next source write remains blocked")
	}
	select {
	case second := <-resultCh:
		if second.err != nil || string(second.data) != "again" {
			t.Fatalf("second partial read = %q, %v", second.data, second.err)
		}
	case <-time.After(2*delay + time.Second):
		t.Fatal("the second quiet partial chunk was not flushed")
	}
	if err := pipeWriter.Close(); err != nil {
		t.Fatal(err)
	}
}

type captureResponseWriter struct {
	mu       sync.Mutex
	raw      []byte
	writes   []int
	flushes  int
	writeErr error
	written  chan struct{}
}

func newCaptureResponseWriter() *captureResponseWriter {
	return &captureResponseWriter{written: make(chan struct{}, 16)}
}

func (w *captureResponseWriter) Header() http.Header { return http.Header{} }

func (w *captureResponseWriter) WriteHeader(int) {}

func (w *captureResponseWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	if w.writeErr != nil {
		err := w.writeErr
		w.mu.Unlock()
		return 0, err
	}
	n := len(p)
	w.raw = append(w.raw, p...)
	w.writes = append(w.writes, n)
	w.mu.Unlock()
	select {
	case w.written <- struct{}{}:
	default:
	}
	return n, nil
}

func (w *captureResponseWriter) Flush() {
	w.mu.Lock()
	w.flushes++
	w.mu.Unlock()
}

func (w *captureResponseWriter) snapshot() (raw []byte, writes []int, flushes int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]byte(nil), w.raw...), append([]int(nil), w.writes...), w.flushes
}

func newCoalescingTestServerConn(w http.ResponseWriter, delay time.Duration) *httpServerConn {
	h := &requestHandler{chromiumStreamResponses: true}
	c := h.newHTTPServerConn(strings.NewReader(""), w)
	c.coalescer.delay = delay
	return c
}

func TestResponseCoalescerFullChunksAndFlushOnClose(t *testing.T) {
	w := newCaptureResponseWriter()
	c := newCoalescingTestServerConn(w, time.Hour)
	payload := coalesceTestPayload(3*chromiumStreamChunkSize + 77)
	part1 := payload[:1000]
	part2 := payload[1000 : chromiumStreamChunkSize+1000]
	part3 := payload[chromiumStreamChunkSize+1000 : 2*chromiumStreamChunkSize+7]
	for _, p := range [][]byte{part1, part2, part3} {
		n, err := c.Write(p)
		if err != nil || n != len(p) {
			t.Fatalf("Write(%d) = %d, %v", len(p), n, err)
		}
	}
	raw, writes, flushes := w.snapshot()
	if len(writes) != 2 || writes[0] != chromiumStreamChunkSize || writes[1] != chromiumStreamChunkSize || flushes != 2 {
		t.Fatalf("full chunks not flushed immediately: writes=%v flushes=%d", writes, flushes)
	}
	if !bytes.Equal(raw, payload[:2*chromiumStreamChunkSize]) {
		t.Fatal("flushed response bytes differ from input prefix")
	}
	if n, err := c.Write(payload[2*chromiumStreamChunkSize+7:]); err != nil || n != len(payload)-(2*chromiumStreamChunkSize+7) {
		t.Fatalf("final Write = %d, %v", n, err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	raw, writes, flushes = w.snapshot()
	if len(writes) != 4 || writes[2] != chromiumStreamChunkSize || writes[3] != 77 || flushes != 4 {
		t.Fatalf("tail/close flush mismatch: writes=%v flushes=%d", writes, flushes)
	}
	if !bytes.Equal(raw, payload) {
		t.Fatal("coalesced response changed payload bytes or order")
	}
	if n, err := c.Write([]byte("late")); n != 0 || !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("Write after Close = %d, %v", n, err)
	}
}

func TestResponseCoalescerTimerFlushesAndRearms(t *testing.T) {
	w := newCaptureResponseWriter()
	c := newCoalescingTestServerConn(w, 15*time.Millisecond)
	defer c.Close()
	for i, want := range []string{"hello", "world"} {
		if _, writes, _ := w.snapshot(); len(writes) != i {
			t.Fatalf("before Write(%q), flushed writes = %d, want %d", want, len(writes), i)
		}
		if n, err := c.Write([]byte(want)); n != len(want) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", want, n, err)
		}
		if _, writes, _ := w.snapshot(); len(writes) != i {
			t.Fatal("partial write bypassed coalescing")
		}
		select {
		case <-w.written:
		case <-time.After(time.Second):
			t.Fatalf("timer did not flush %q", want)
		}
		raw, writes, flushes := w.snapshot()
		if !bytes.HasSuffix(raw, []byte(want)) || len(writes) != i+1 || writes[i] != len(want) || flushes != i+1 {
			t.Fatalf("first timer flush = raw %q writes=%v flushes=%d", raw, writes, flushes)
		}
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	raw, writes, _ := w.snapshot()
	if string(raw) != "helloworld" || len(writes) != 2 {
		t.Fatalf("two timed flushes = %q writes=%v", raw, writes)
	}
}

func TestResponseCoalescerPropagatesWriteError(t *testing.T) {
	w := newCaptureResponseWriter()
	c := newCoalescingTestServerConn(w, 10*time.Millisecond)
	wantErr := errors.New("response writer failed")
	// A failing write is reported immediately when a complete chunk forces
	// a flush, and the coalescer keeps returning that error on later writes.
	c.Lock()
	w.writeErr = wantErr
	c.Unlock()
	if _, err := c.Write(make([]byte, chromiumStreamChunkSize)); !errors.Is(err, wantErr) {
		t.Fatalf("full chunk Write error = %v", err)
	}
	if _, err := c.Write([]byte("more")); !errors.Is(err, wantErr) {
		t.Fatalf("Write after flush error = %v", err)
	}
	if err := c.Close(); !errors.Is(err, wantErr) {
		t.Fatalf("Close error = %v", err)
	}
	if _, writes, _ := w.snapshot(); len(writes) != 0 {
		t.Fatalf("failed writer unexpectedly received %d accepted writes", len(writes))
	}
}

func TestResponseCoalescingIsOptIn(t *testing.T) {
	w := newCaptureResponseWriter()
	c := (&requestHandler{}).newHTTPServerConn(strings.NewReader(""), w)
	if c.coalescer != nil {
		t.Fatal("default server unexpectedly enabled Chromium coalescing")
	}
	if n, err := c.Write([]byte("small")); n != 5 || err != nil {
		t.Fatalf("Write = %d, %v", n, err)
	}
	raw, writes, flushes := w.snapshot()
	if string(raw) != "small" || len(writes) != 1 || flushes != 1 {
		t.Fatalf("unbatched write = %q %v flushes=%d", raw, writes, flushes)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestStreamCoalescingDelayTuning(t *testing.T) {
	if got := effectiveStreamFlushDelay(0); got != chromiumStreamCoalesceDelay {
		t.Fatalf("default delay = %v", got)
	}
	if got := effectiveStreamFlushDelay(250 * time.Microsecond); got != 250*time.Microsecond {
		t.Fatalf("custom delay = %v", got)
	}
	if got := effectiveStreamFlushDelay(-time.Microsecond); got != 0 {
		t.Fatalf("disabled delay = %v, want 0", got)
	}
	w := newCaptureResponseWriter()
	h := &requestHandler{chromiumStreamResponses: true, streamFlushDelay: -time.Microsecond}
	c := h.newHTTPServerConn(strings.NewReader(""), w)
	if c.coalescer != nil {
		t.Fatal("negative tuning option did not disable response coalescing")
	}
	if n, err := c.Write([]byte("small")); n != 5 || err != nil {
		t.Fatalf("Write = %d, %v", n, err)
	}
	if raw, writes, flushes := w.snapshot(); string(raw) != "small" || len(writes) != 1 || flushes != 1 {
		t.Fatalf("disabled coalescer = %q writes=%v flushes=%d", raw, writes, flushes)
	}
	_ = c.Close()
}

func TestResponseCoalescerSustainedSmallWritesOnlyFlushTailOnTimer(t *testing.T) {
	w := newCaptureResponseWriter()
	c := newCoalescingTestServerConn(w, 30*time.Millisecond)
	defer c.Close()
	const writes = 64
	part := coalesceTestPayload(8192)
	for i := 0; i < writes; i++ {
		if n, err := c.Write(part); n != len(part) || err != nil {
			t.Fatalf("Write %d = %d, %v", i, n, err)
		}
	}
	raw, sizes, flushes := w.snapshot()
	if len(sizes) != 32 || len(raw) != 32*chromiumStreamChunkSize || flushes != 32 {
		t.Fatalf("timer fired inside sustained writes: raw=%d sizes=%d flushes=%d", len(raw), len(sizes), flushes)
	}
drain:
	for {
		select {
		case <-w.written:
			continue
		default:
			break drain
		}
	}
	select {
	case <-w.written:
	case <-time.After(time.Second):
		t.Fatal("tail was not flushed after the stream went quiet")
	}
	raw, sizes, flushes = w.snapshot()
	if len(raw) != writes*len(part) || len(sizes) != 33 || sizes[32] != writes*len(part)-32*chromiumStreamChunkSize || flushes != 33 {
		t.Fatalf("sustained write totals: raw=%d sizes=%v flushes=%d", len(raw), sizes, flushes)
	}
}

func TestResponseCoalescerPropagatesTimerFlushError(t *testing.T) {
	w := newCaptureResponseWriter()
	c := newCoalescingTestServerConn(w, 5*time.Millisecond)
	wantErr := errors.New("timer response write failed")
	c.Lock()
	w.writeErr = wantErr
	c.Unlock()
	if n, err := c.Write([]byte("tail")); n != 4 || err != nil {
		t.Fatalf("staging Write = %d, %v", n, err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		c.Lock()
		failed := c.coalescer.err
		c.Unlock()
		if failed != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timer flush error was not retained")
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := c.Write([]byte("next")); !errors.Is(err, wantErr) {
		t.Fatalf("Write after timer error = %v", err)
	}
	if err := c.Close(); !errors.Is(err, wantErr) {
		t.Fatalf("Close after timer error = %v", err)
	}
}
