package http2

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// BenchmarkMemoryBodyUpload compares direct framing of an in-memory request
// body with the generic scratch-buffer read path. Both use the same loopback
// TLS HTTP/2 server and a reused connection; bytes allocated include the whole
// client round trip, not just the scratch buffer.
func BenchmarkMemoryBodyUpload(b *testing.B) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	tr := &Transport{
		Browser:         Chromium,
		TLSClientConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig,
	}
	defer tr.CloseIdleConnections()
	ctx := context.Background()

	for _, size := range []int{8 << 10, 64 << 10, 1 << 20} {
		payload := bytes.Repeat([]byte{0x5a}, size)
		for _, direct := range []bool{true, false} {
			mode := "scratch"
			if direct {
				mode = "direct"
			}
			b.Run(fmt.Sprintf("%dB/%s", size, mode), func(b *testing.B) {
				b.ReportAllocs()
				b.SetBytes(int64(size))
				b.ResetTimer()
				for range b.N {
					var body io.Reader = bytes.NewReader(payload)
					if direct {
						body = NewMemoryBody(payload)
					}
					req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, body)
					if err != nil {
						b.Fatal(err)
					}
					req.ContentLength = int64(size)
					resp, err := tr.RoundTrip(req)
					if err != nil {
						b.Fatal(err)
					}
					io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
					if resp.StatusCode != http.StatusNoContent {
						b.Fatalf("status = %d", resp.StatusCode)
					}
				}
			})
		}
	}
}
