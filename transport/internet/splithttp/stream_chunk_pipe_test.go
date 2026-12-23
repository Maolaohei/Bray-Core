package splithttp

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/xtls/xray-core/common/http2"
)

func readChunkPipe(t *testing.T, r io.Reader, limit, total int) ([]int, []byte) {
	t.Helper()
	type result struct {
		n   int
		buf []byte
		err error
	}
	got := make([]int, 0, total/limit+2)
	all := make([]byte, 0, total)
	buf := make([]byte, limit)
	for len(all) < total {
		done := make(chan result, 1)
		go func() {
			n, err := r.Read(buf)
			done <- result{n, append([]byte(nil), buf[:n]...), err}
		}()
		select {
		case res := <-done:
			if res.err != nil {
				t.Fatalf("Read after %d bytes: %v", len(all), res.err)
			}
			if res.n == 0 {
				t.Fatal("Read made no progress")
			}
			got = append(got, res.n)
			all = append(all, res.buf...)
		case <-time.After(5 * time.Second):
			t.Fatal("Read remained blocked with upload bytes available")
		}
	}
	return got, all
}

func TestChromiumStreamPipeCoalescesOverlappingWrites(t *testing.T) {
	r, w := newChromiumStreamPipe(chromiumStreamChunkSize)
	payload := make([]byte, 0, 5*8192)
	for i := 0; i < 5; i++ {
		p := bytes.Repeat([]byte{byte(i + 1)}, 8192)
		payload = append(payload, p...)
		if n, err := w.Write(p); err != nil || n != len(p) {
			t.Fatalf("Write %d = (%d, %v), want (%d, nil)", i+1, n, err, len(p))
		}
	}
	got, all := readChunkPipe(t, r, chromiumStreamChunkSize, len(payload))
	want := []int{16375, 16375, 8210}
	if len(got) != len(want) {
		t.Fatalf("chunks = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("chunk %d = %d, want %d (all %v)", i, got[i], want[i], got)
		}
	}
	if !bytes.Equal(all, payload) {
		t.Fatal("payload changed while overlapping upload writes were queued")
	}
}

func TestChromiumStreamPipeReadsAvailablePartialWithoutWaiting(t *testing.T) {
	r, w := newChromiumStreamPipe(chromiumStreamChunkSize)
	if _, err := w.Write(bytes.Repeat([]byte("a"), 8192)); err != nil {
		t.Fatal(err)
	}
	got, all := readChunkPipe(t, r, chromiumStreamChunkSize, 8192)
	if len(got) != 1 || got[0] != 8192 || !bytes.Equal(all, bytes.Repeat([]byte("a"), 8192)) {
		t.Fatalf("first available partial = %v / %d bytes", got, len(all))
	}
	// Once the reader caught up, later queued writes may fill the next frame.
	for i := 0; i < 2; i++ {
		if _, err := w.Write(bytes.Repeat([]byte{byte('b' + i)}, 8192)); err != nil {
			t.Fatal(err)
		}
	}
	got, all = readChunkPipe(t, r, chromiumStreamChunkSize, 16384)
	if len(got) != 2 || got[0] != 16375 || got[1] != 9 {
		t.Fatalf("queued chunks = %v, want [16375 9]", got)
	}
	if !bytes.Equal(all, append(bytes.Repeat([]byte("b"), 8192), bytes.Repeat([]byte("c"), 8192)...)) {
		t.Fatal("payload changed")
	}
}

func TestChromiumStreamPipeBoundsUnconsumedBytes(t *testing.T) {
	const limit = 1024
	r, w := newChromiumStreamPipe(limit)
	payload := bytes.Repeat([]byte{7}, (chromiumStreamBufferedFrames+1)*limit)
	done := make(chan error, 1)
	go func() {
		n, err := w.Write(payload)
		if err == nil && n != len(payload) {
			err = io.ErrShortWrite
		}
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("Write completed with %d bytes; configured buffer is only %d: %v", len(payload), chromiumStreamBufferedFrames*limit, err)
	case <-time.After(100 * time.Millisecond):
	}
	// The writer refills in two-frame bursts so it does not wake for every
	// single-frame sleep. Two consumed frames release the credit for its last
	// frame.
	first := make([]byte, 0, 2*limit)
	for i := 0; i < 2; i++ {
		buf := make([]byte, limit)
		if n, err := r.Read(buf); err != nil || n != limit {
			t.Fatalf("Read %d = (%d, %v), want (%d, nil)", i, n, err, limit)
		}
		first = append(first, buf...)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Write remained failed after credit was released: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Write stayed blocked after the reader freed space")
	}
	got, rest := readChunkPipe(t, r, limit, len(payload)-len(first))
	if len(got) != chromiumStreamBufferedFrames-1 {
		t.Fatalf("consumed chunk counts = %v, want %d full frames", got, chromiumStreamBufferedFrames-1)
	}
	if !bytes.Equal(append(first, rest...), payload) {
		t.Fatal("payload changed across bounded backpressure")
	}
}

func TestChromiumStreamPipeCloseAndDrain(t *testing.T) {
	r, w := newChromiumStreamPipe(chromiumStreamChunkSize)
	payload := bytes.Repeat([]byte{9}, 8192)
	if _, err := w.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	nc, ok := r.(io.ReadCloser)
	if !ok {
		t.Fatal("reader lacks Close")
	}
	got, all := readChunkPipe(t, nc, chromiumStreamChunkSize, len(payload))
	if len(got) != 1 || got[0] != 8192 || !bytes.Equal(all, payload) {
		t.Fatalf("drained frame = %v, %d bytes", got, len(all))
	}
	if n, err := nc.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("Read after drain = (%d, %v), want (0, EOF)", n, err)
	}
	if _, err := w.Write([]byte{1}); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("Write after Close = %v, want io.ErrClosedPipe", err)
	}
	_ = nc.Close()
}

func TestChromiumStreamPipeReaderCloseUnblocksWriter(t *testing.T) {
	const limit = 1024
	r, w := newChromiumStreamPipe(limit)
	first := bytes.Repeat([]byte{3}, chromiumStreamBufferedFrames*limit)
	if _, err := w.Write(first); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := w.Write(bytes.Repeat([]byte{4}, limit))
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("Write unexpectedly finished before space was released: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("blocked Write after Reader.Close = %v, want io.ErrClosedPipe", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Reader.Close did not unblock the writer")
	}
}

func TestChromiumStreamPipeReaderCloseUnblocksFrames(t *testing.T) {
	r, _ := newChromiumStreamPipe(chromiumStreamChunkSize)
	frames := r.(http2.DirectFrameReader)
	var dst [1]http2.DirectFrame
	done := make(chan error, 1)
	go func() {
		_, err := frames.NextDirectFrames(dst[:])
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("NextDirectFrames returned before data or close: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("waiting NextDirectFrames after Close = %v, want io.ErrClosedPipe", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Reader.Close did not unblock NextDirectFrames")
	}
}

func TestChromiumStreamPipeDirectBurstAndRelease(t *testing.T) {
	r, w := newChromiumStreamPipe(chromiumStreamChunkSize)
	payload := make([]byte, 0, 5*8192)
	for i := 0; i < 5; i++ {
		p := bytes.Repeat([]byte{byte(i + 1)}, 8192)
		payload = append(payload, p...)
		if _, err := w.Write(p); err != nil {
			t.Fatal(err)
		}
	}
	direct := r.(http2.DirectFrameReader)
	var burst [8]http2.DirectFrame
	n, err := direct.NextDirectFrames(burst[:])
	if err != nil || n != 3 {
		t.Fatalf("NextDirectFrames = (%d, %v), want (3, nil)", n, err)
	}
	want := []int{16375, 16375, 8210}
	got := make([]byte, 0, len(payload))
	for i := 0; i < n; i++ {
		if burst[i].PayloadLen != want[i] {
			t.Fatalf("burst frame %d payload = %d, want %d", i, burst[i].PayloadLen, want[i])
		}
		if len(burst[i].Buffer) != http2.DataFrameHeaderLen+want[i] {
			t.Fatalf("burst frame %d buffer = %d, want %d", i, len(burst[i].Buffer), http2.DataFrameHeaderLen+want[i])
		}
		got = append(got, burst[i].Buffer[http2.DataFrameHeaderLen:]...)
		direct.ReleaseDirectFrame(burst[i])
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("payload changed through direct frame burst")
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := direct.NextDirectFrames(burst[:]); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("NextDirectFrames after drain/close = (%d, %v), want (0, EOF)", n, err)
	}
}
