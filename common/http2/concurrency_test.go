package http2

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"
)

// TestChromiumConcurrentStreamsBudgetSoak uses one real loopback TLS/HTTP2
// connection for 32 simultaneous responses. The response total exceeds both
// the initial connection window and the aggregate prepaid allowance, so the
// connection must repeatedly stop refunding, resume from application Reads,
// and return the aggregate allowance on completion. This is a correctness and
// race soak, not a wide-area-network benchmark.
func TestChromiumConcurrentStreamsBudgetSoak(t *testing.T) {
	const (
		streams     = 32
		payloadSize = 1 << 20
		rounds      = 2
	)
	payloads := make([][]byte, streams)
	for i := range payloads {
		payloads[i] = bytes.Repeat([]byte{byte(i + 1)}, payloadSize)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.Atoi(r.URL.Query().Get("id"))
		if err != nil || id < 0 || id >= len(payloads) {
			http.Error(w, "bad id", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(payloads[id])))
		if _, err := w.Write(payloads[id]); err != nil {
			return
		}
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	tr := &Transport{
		Browser:              Chromium,
		MaxBufferedBytes:     24 << 20,
		MaxTotalPrepaidBytes: 4 << 20,
		TLSClientConfig:      srv.Client().Transport.(*http.Transport).TLSClientConfig,
	}
	defer tr.CloseIdleConnections()

	for round := 0; round < rounds; round++ {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		errs := make(chan error, streams)
		var wg sync.WaitGroup
		for id := range streams {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/?id=%d", srv.URL, id), nil)
				if err != nil {
					errs <- err
					return
				}
				resp, err := tr.RoundTrip(req)
				if err != nil {
					errs <- fmt.Errorf("stream %d: %w", id, err)
					return
				}
				body, readErr := io.ReadAll(resp.Body)
				closeErr := resp.Body.Close()
				if readErr != nil {
					errs <- fmt.Errorf("stream %d read: %w", id, readErr)
				} else if closeErr != nil {
					errs <- fmt.Errorf("stream %d close: %w", id, closeErr)
				} else if resp.StatusCode != http.StatusOK {
					errs <- fmt.Errorf("stream %d status %d", id, resp.StatusCode)
				} else if !bytes.Equal(body, payloads[id]) {
					errs <- fmt.Errorf("stream %d response differs (%d bytes, want %d)", id, len(body), len(payloads[id]))
				}
			}(id)
		}
		wg.Wait()
		close(errs)
		cancel()
		for err := range errs {
			t.Errorf("round %d: %v", round+1, err)
		}
		if t.Failed() {
			break
		}
	}
	if got := tr.totalPrepaid.Load(); got != 0 {
		t.Fatalf("aggregate prepaid bytes still charged after draining: %d", got)
	}
}

// BenchmarkHTTP2DownloadStreams measures concurrent downloads on one TLS
// connection over loopback. It includes the test server and client TLS work
// and goroutine per stream; use it to compare the local profiles, not as a
// prediction of throughput on a wide-area link.
func BenchmarkHTTP2DownloadStreams(b *testing.B) {
	const payloadSize = 256 << 10
	payload := bytes.Repeat([]byte{0x5a}, payloadSize)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.Write(payload)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	tlsConfig := srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	tlsConfig.InsecureSkipVerify = true

	profiles := []struct {
		name    string
		browser Browser
	}{
		{"golang", Golang},
		{"chromium", Chromium},
		{"firefox", Firefox},
	}
	for _, profile := range profiles {
		for _, streams := range []int{1, 8, 32} {
			b.Run(fmt.Sprintf("%s/%d", profile.name, streams), func(b *testing.B) {
				tr := &Transport{Browser: profile.browser, TLSClientConfig: tlsConfig}
				defer tr.CloseIdleConnections()
				ctx := context.Background()
				download := func() error {
					var wg sync.WaitGroup
					errs := make(chan error, streams)
					for range streams {
						wg.Add(1)
						go func() {
							defer wg.Done()
							req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
							if err != nil {
								errs <- err
								return
							}
							resp, err := tr.RoundTrip(req)
							if err != nil {
								errs <- err
								return
							}
							n, readErr := io.Copy(io.Discard, resp.Body)
							closeErr := resp.Body.Close()
							if readErr != nil {
								errs <- readErr
							} else if closeErr != nil {
								errs <- closeErr
							} else if resp.StatusCode != http.StatusOK || n != payloadSize {
								errs <- fmt.Errorf("status %d, body %d bytes", resp.StatusCode, n)
							}
						}()
					}
					wg.Wait()
					close(errs)
					for err := range errs {
						return err
					}
					return nil
				}
				// Establish and reuse the connection before measuring.
				if err := download(); err != nil {
					b.Fatal(err)
				}
				b.ReportAllocs()
				b.SetBytes(int64(payloadSize * streams))
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if err := download(); err != nil {
						b.Fatal(err)
					}
				}
				secondsPerOp := b.Elapsed().Seconds() / float64(b.N)
				b.ReportMetric(float64(payloadSize*streams)/secondsPerOp/1e6, "MB/s")
			})
		}
	}

}
