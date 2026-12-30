package splithttp

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/xtls/xray-core/common/buf"
)

// packet-up on raw HTTP/1.1 serializes the request body and sends it through
// the real PostPacket path, including a payload above the buffer-pool
// retention limit. sync.Pool may legitimately discard entries, so reuse and
// retention are measured separately by BenchmarkPacketUpHTTP1RequestSerialization.
func TestPacketUpHTTP1RequestBufferPool(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer serverConn.Close()
	received := make(chan []byte, 3)
	go func() {
		defer clientConn.Close()
		br := bufio.NewReader(serverConn)
		for range 3 {
			req, err := http.ReadRequest(br)
			if err != nil {
				return
			}
			body, err := io.ReadAll(req.Body)
			req.Body.Close()
			if err != nil {
				return
			}
			received <- body
			if _, err := serverConn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n")); err != nil {
				return
			}
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &DefaultDialerClient{
		ctx:             ctx,
		cancel:          cancel,
		transportConfig: &Config{},
		client:          &http.Client{},
		uploadRawPool:   &sync.Pool{},
		dialUploadConn: func(context.Context) (net.Conn, error) {
			return clientConn, nil
		},
	}

	post := func(payload []byte) {
		t.Helper()
		mb := buf.MultiBuffer{buf.FromBytes(payload)}
		postCtx, postCancel := context.WithTimeout(ctx, 5*time.Second)
		defer postCancel()
		if err := c.PostPacket(postCtx, "http://example.test/upload", "session", "1", mb); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-received:
			if !bytes.Equal(got, payload) {
				t.Fatalf("received %d bytes, want exact %d-byte payload", len(got), len(payload))
			}
		case <-postCtx.Done():
			t.Fatal("timed out waiting for HTTP/1.1 packet")
		}
	}

	post([]byte("first packet"))
	post([]byte("second packet"))
	post(make([]byte, 200<<10))
}

type benchRequestBody struct {
	data []byte
	off  int
}

func (r *benchRequestBody) Read(p []byte) (int, error) {
	if r.off == len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.off:])
	r.off += n
	return n, nil
}

func (r *benchRequestBody) Close() error { return nil }

// BenchmarkPacketUpHTTP1RequestSerialization exercises the req.Write path used
// by packet-up. Compare pooled against a fresh bytes.Buffer per request; the
// actual benefit depends on GC pressure and batching in the caller.
func BenchmarkPacketUpHTTP1RequestSerialization(b *testing.B) {
	u, err := url.Parse("http://example.test/upload")
	if err != nil {
		b.Fatal(err)
	}
	for _, size := range []int{8 << 10, 64 << 10, 1 << 20} {
		payload := make([]byte, size)
		body := &benchRequestBody{data: payload}
		req := &http.Request{
			Method:        "POST",
			URL:           u,
			Host:          "example.test",
			Header:        make(http.Header),
			ContentLength: int64(size),
			Body:          body,
		}
		for _, pooled := range []bool{false, true} {
			name := "new"
			if pooled {
				name = "pooled"
			}
			b.Run(fmt.Sprintf("%d/%s", size, name), func(b *testing.B) {
				b.ReportAllocs()
				c := &DefaultDialerClient{}
				for i := 0; i < b.N; i++ {
					body.off = 0
					var requestBuff *bytes.Buffer
					if pooled {
						requestBuff = c.acquireUploadRequestBuffer()
					} else {
						requestBuff = new(bytes.Buffer)
					}
					requestBuff.Grow(512 + size)
					if err := req.Write(requestBuff); err != nil {
						b.Fatal(err)
					}
					if pooled {
						c.releaseUploadRequestBuffer(requestBuff)
					}
				}
			})
		}
	}
}
