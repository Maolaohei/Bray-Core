package splithttp

import (
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/xtls/xray-core/common/signal/done"
)

// coalesceBenchSink has the same Write/Flush contract needed by the streaming
// server, without a real socket or TLS. It measures coalescer bookkeeping and
// copying, not network/TLS throughput.
type coalesceBenchSink struct {
	bytes   int64
	writes  int64
	flushes int64
}

func (s *coalesceBenchSink) Header() http.Header { return nil }
func (s *coalesceBenchSink) WriteHeader(int)     {}
func (s *coalesceBenchSink) Write(p []byte) (int, error) {
	s.bytes += int64(len(p))
	s.writes++
	return len(p), nil
}
func (s *coalesceBenchSink) Flush() { s.flushes++ }

func BenchmarkStreamResponseCoalescing(b *testing.B) {
	const blocks = 256
	small := make([]byte, 8192)
	full := make([]byte, chromiumStreamChunkSize)
	cases := []struct {
		name      string
		payload   []byte
		coalesced bool
	}{
		{"direct-8KiB", small, false},
		{"coalesced-8KiB", small, true},
		{"direct-16375", full, false},
		{"coalesced-16375-full", full, true},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				sink := &coalesceBenchSink{}
				conn := &httpServerConn{ResponseWriter: sink}
				conn.Instance = done.New()
				if tc.coalesced {
					conn.coalescer = &responseCoalescer{delay: time.Hour}
				}
				for j := 0; j < blocks; j++ {
					if n, err := conn.Write(tc.payload); err != nil || n != len(tc.payload) {
						b.Fatalf("Write = %d, %v", n, err)
					}
				}
				if tc.coalesced {
					if err := conn.Close(); err != nil {
						b.Fatal(err)
					}
				}
				if sink.bytes != int64(blocks*len(tc.payload)) {
					b.Fatalf("sink got %d bytes", sink.bytes)
				}
			}
			b.SetBytes(int64(blocks * len(tc.payload)))
		})
	}
}

func BenchmarkStreamBodyReaderCoalescing(b *testing.B) {
	const blocks = 128
	payload := make([]byte, 8192)
	buf := make([]byte, chromiumStreamChunkSize)
	for _, tc := range []struct {
		name      string
		coalesced bool
	}{
		{"pipe-direct-8KiB", false},
		{"pipe-coalesced", true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				pr, pw := net.Pipe()
				var r io.Reader = pr
				if tc.coalesced {
					r = newStreamBodyReader(pr, chromiumStreamChunkSize, chromiumStreamCoalesceDelay)
				}
				writeErr := make(chan error, 1)
				go func() {
					for j := 0; j < blocks; j++ {
						if n, err := pw.Write(payload); err != nil || n != len(payload) {
							writeErr <- err
							return
						}
					}
					writeErr <- pw.Close()
				}()
				total := 0
				for {
					n, err := r.Read(buf)
					total += n
					if err == io.EOF {
						break
					}
					if err != nil {
						b.Fatalf("Read: %v", err)
					}
				}
				if err := <-writeErr; err != nil {
					b.Fatalf("Write: %v", err)
				}
				pr.Close()
				if total != blocks*len(payload) {
					b.Fatalf("read %d bytes", total)
				}
			}
			b.SetBytes(int64(blocks * len(payload)))
		})
	}
}
