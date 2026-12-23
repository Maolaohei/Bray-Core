package splithttp

import (
	"bytes"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"
)

// blockingFirstWriteResponseWriter blocks only the first body write. This lets
// the coalescer timer expire while a Write still holds httpServerConn.Mutex,
// which is the race window that used to lose the wakeup for the final tail.
type blockingFirstWriteResponseWriter struct {
	entered chan struct{}
	release chan struct{}

	mu    sync.Mutex
	raw   []byte
	wrote bool
}

func (w *blockingFirstWriteResponseWriter) Header() http.Header { return http.Header{} }
func (w *blockingFirstWriteResponseWriter) WriteHeader(int)     {}
func (w *blockingFirstWriteResponseWriter) Flush()              {}

func (w *blockingFirstWriteResponseWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	first := !w.wrote
	w.wrote = true
	w.mu.Unlock()
	if first {
		close(w.entered)
		<-w.release
	}
	w.mu.Lock()
	w.raw = append(w.raw, p...)
	w.mu.Unlock()
	return len(p), nil
}

func (w *blockingFirstWriteResponseWriter) snapshot() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]byte(nil), w.raw...)
}

func TestResponseCoalescerTimerRaceDoesNotLoseTail(t *testing.T) {
	const delay = 30 * time.Millisecond
	w := &blockingFirstWriteResponseWriter{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	h := &requestHandler{chromiumStreamResponses: true}
	c := h.newHTTPServerConn(nil, w)
	c.coalescer.delay = delay
	defer c.Close()

	// Stage a partial chunk and let the timer worker consume this generation.
	const prefix = "partial-before-race"
	if n, err := c.Write([]byte(prefix)); n != len(prefix) || err != nil {
		t.Fatalf("initial Write = %d, %v", n, err)
	}
	time.Sleep(delay / 4)

	// This Write holds c.Mutex while flushing full chunks. The first flush
	// blocks long enough for the old timer to expire and wait on c.Mutex.
	// After it resumes, the same Write stages a new partial tail and wakes the
	// worker with a newer generation. The stale timer must not consume/drop
	// that wakeup and abandon the tail.
	payload := coalesceTestPayload(2*chromiumStreamChunkSize + 101)
	writeDone := make(chan error, 1)
	go func() {
		n, err := c.Write(payload)
		if err == nil && n != len(payload) {
			err = io.ErrShortWrite
		}
		writeDone <- err
	}()
	select {
	case <-w.entered:
	case <-time.After(time.Second):
		t.Fatal("first full-chunk flush never reached ResponseWriter")
	}
	time.Sleep(6 * delay)
	close(w.release)
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("racing Write: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("racing Write did not return")
	}

	want := append([]byte(prefix), payload...)
	deadline := time.Now().Add(time.Second)
	for !bytes.Equal(w.snapshot(), want) {
		if time.Now().After(deadline) {
			got := w.snapshot()
			t.Fatalf("timer race lost response tail: delivered %d of %d bytes (missing %d)", len(got), len(want), len(want)-len(got))
		}
		time.Sleep(time.Millisecond)
	}
}
