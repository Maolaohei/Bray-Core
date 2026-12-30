package splithttp

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/xtls/xray-core/common/buf"
)

func TestPacketUpH1ResponseDrainAndStatus(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer serverConn.Close()
	statuses := make(chan int, 8)

	go func() {
		defer clientConn.Close()
		br := bufio.NewReader(serverConn)
		for {
			req, err := http.ReadRequest(br)
			if err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, req.Body)
			req.Body.Close()
			status := 200
			if req.URL.Query().Get("status") == "bad" {
				status = 400
			}
			statuses <- status
			// Exercise padded 200 responses as the real XHTTP server emits.
			_, err = io.WriteString(serverConn, "HTTP/1.1 "+strconv.Itoa(status)+" "+http.StatusText(status)+"\r\n"+
				"X-Padding: "+strings.Repeat("X", 512)+"\r\nContent-Length: 3\r\n\r\n"+
				"pad")
			if err != nil {
				return
			}
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &DefaultDialerClient{
		ctx:             ctx,
		cancel:          cancel,
		transportConfig: &Config{Path: "/tcp", XPaddingBytes: &RangeConfig{From: 16, To: 16}},
		client:          &http.Client{},
		dialUploadConn: func(context.Context) (net.Conn, error) {
			return clientConn, nil
		},
	}

	for i := 0; i < 6; i++ {
		postCtx, postCancel := context.WithTimeout(ctx, 5*time.Second)
		mb := buf.MultiBuffer{buf.FromBytes([]byte("packet"))}
		url := "http://example.test/tcp/session/" + string(rune('0'+i))
		err := c.PostPacket(postCtx, url, "session", string(rune('0'+i)), mb)
		postCancel()
		if status := <-statuses; status != 200 {
			t.Fatalf("server status = %d", status)
		}
		if err != nil {
			t.Fatalf("packet %d: %v", i, err)
		}
	}
	if got := c.takeUploadConn(); got == nil {
		t.Fatal("expected pooled HTTP/1.1 upload connection")
	} else {
		c.putUploadConn(got)
	}

	postCtx, postCancel := context.WithTimeout(ctx, 5*time.Second)
	defer postCancel()
	err := c.PostPacket(postCtx, "http://example.test/tcp/session/9?status=bad", "session", "9", buf.MultiBuffer{buf.FromBytes([]byte("packet"))})
	if <-statuses != 400 {
		t.Fatal("expected bad status request")
	}
	if err != nil {
		t.Fatalf("pipelined POST should not read its own response: %v", err)
	}
	// HTTP/1.1 pipelining reads the previous response at the start of the next POST.
	err = c.PostPacket(postCtx, "http://example.test/tcp/session/10", "session", "10", buf.MultiBuffer{buf.FromBytes([]byte("packet"))})
	var statusErr *packetHTTPStatusError
	if !errors.As(err, &statusErr) || statusErr.code != 400 {
		t.Fatalf("expected packetHTTPStatusError 400, got %v", err)
	}
}

func TestReadH1ResponseChunked(t *testing.T) {
	raw := "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nX-Padding: " + strings.Repeat("X", 128) + "\r\n\r\n5\r\nhello\r\n0\r\n\r\n"
	r := bufio.NewReader(strings.NewReader(raw))
	code, err := readH1Response(r)
	if err != nil {
		t.Fatal(err)
	}
	if code != 200 {
		t.Fatalf("status = %d", code)
	}
	if r.Buffered() != 0 {
		t.Fatalf("unconsumed response bytes: %d", r.Buffered())
	}
}
