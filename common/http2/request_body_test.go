package http2

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMemoryBodyRead(t *testing.T) {
	data := []byte("hello xray")
	body := NewMemoryBody(data)
	direct, ok := body.(directRequestBody)
	if !ok {
		t.Fatal("memory body does not expose the direct-write interface")
	}
	if got := direct.Remaining(); !bytes.Equal(got, data) {
		t.Fatalf("Remaining() = %q, want %q", got, data)
	}
	direct.Consume(6)
	rest, err := io.ReadAll(body)
	if err != nil || string(rest) != "xray" {
		t.Fatalf("Read after Consume = %q, %v", rest, err)
	}
	if len(direct.Remaining()) != 0 {
		t.Fatalf("Remaining() after EOF = %q", direct.Remaining())
	}
	if n, err := body.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Fatalf("Read at EOF = %d, %v", n, err)
	}
	if err := body.Close(); err != nil {
		t.Fatal(err)
	}
}

type uploadResult struct {
	data    []byte
	err     error
	length  int64
	trailer string
}

func TestHTTP2DirectMemoryBodyUpload(t *testing.T) {
	results := make(chan uploadResult, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		results <- uploadResult{data: data, err: err, length: r.ContentLength, trailer: r.Trailer.Get("X-Upload-Test")}
		w.WriteHeader(http.StatusNoContent)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	tr := &Transport{
		Browser:              Chromium,
		MaxStreamBufferBytes: 8 << 10,
		TLSClientConfig:      srv.Client().Transport.(*http.Transport).TLSClientConfig,
	}
	defer tr.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	for _, size := range []int{0, 1, 100, DefaultMaxStreamBufferBytes, maxKnownLengthBuffer - frameHeaderLen, 1<<20 + 17, 8<<20 + 123} {
		t.Run(fmt.Sprintf("bytes_%d", size), func(t *testing.T) {
			payload := make([]byte, size)
			for i := range payload {
				payload[i] = byte(i*31 + size)
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, NewMemoryBody(payload))
			if err != nil {
				t.Fatal(err)
			}
			req.ContentLength = int64(size)
			if size > 0 {
				if _, ok := req.Body.(directRequestBody); !ok {
					t.Fatal("packet body is not direct-writable")
				}
			}
			if size == DefaultMaxStreamBufferBytes {
				req.Trailer = http.Header{"X-Upload-Test": []string{"done"}}
			}
			resp, err := tr.RoundTrip(req)
			if err != nil {
				t.Fatal(err)
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				t.Fatalf("status = %d", resp.StatusCode)
			}

			select {
			case got := <-results:
				if got.err != nil {
					t.Fatalf("server reading body: %v", got.err)
				}
				wantLength := int64(size)
				if size == 0 {
					// With no body bytes the generic path sends no Content-Length.
					wantLength = -1
				}
				if got.length != wantLength || len(got.data) != size || !bytes.Equal(got.data, payload) {
					t.Fatalf("server got length %d / %d, want %d, equal=%v", got.length, len(got.data), size, bytes.Equal(got.data, payload))
				}
				if size == DefaultMaxStreamBufferBytes && got.trailer != "done" {
					t.Fatalf("trailer = %q, want done", got.trailer)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("server did not finish reading the upload")
			}
		})
	}
}

func TestHTTP2DirectMemoryBodyRejectsOverlong(t *testing.T) {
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
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, NewMemoryBody([]byte("longer than declared")))
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = 4
	if resp, err := tr.RoundTrip(req); err == nil {
		resp.Body.Close()
		t.Fatal("overlong memory body was accepted")
	} else if !strings.Contains(err.Error(), "larger than specified content length") {
		t.Fatalf("overlong error = %v", err)
	}
}
