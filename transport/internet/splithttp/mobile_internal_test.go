package splithttp

import (
	"context"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xtls/xray-core/common/buf"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/netmon"
)

type trackingXmuxConn struct {
	closed atomic.Bool
}

func (c *trackingXmuxConn) IsClosed() bool { return c.closed.Load() }
func (c *trackingXmuxConn) Close() error   { c.closed.Store(true); return nil }

func TestResetXmuxOnNetworkChange(t *testing.T) {
	d := &dialer{ctx: context.Background(), xmux: make(map[dialerConf]*XmuxManager)}
	conn := &trackingXmuxConn{}
	d.xmux[dialerConf{}] = &XmuxManager{xmuxClients: []*XmuxClient{{XmuxConn: conn}}}

	cancel := netmon.Subscribe(d.resetXmux)
	defer cancel()
	netmon.Notify()

	if !conn.IsClosed() {
		t.Fatal("network change did not close the old xmux client")
	}
	if len(d.xmux) != 0 {
		t.Fatal("network change did not clear xmux manager map")
	}
}

type blockingRoundTripper struct{}

func (blockingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func TestOpenStreamConnectionTimeout(t *testing.T) {
	old := openStreamConnectionTimeout
	openStreamConnectionTimeout = 50 * time.Millisecond
	defer func() { openStreamConnectionTimeout = old }()
	if netmon.Epoch() == 0 {
		netmon.Notify()
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &DefaultDialerClient{
		ctx:             ctx,
		cancel:          cancel,
		transportConfig: &Config{},
		client:          &http.Client{Transport: blockingRoundTripper{}},
		httpVersion:     "1.1",
		uploadRawPool:   &sync.Pool{},
	}

	start := time.Now()
	_, _, _, err := c.OpenStream(context.Background(), "http://example.invalid/", "", nil, false)
	if err == nil {
		t.Fatal("OpenStream did not time out")
	}
	if time.Since(start) > time.Second {
		t.Fatalf("OpenStream timeout took %v", time.Since(start))
	}
}

type retryDialerClient struct {
	calls   int
	fail    int
	payload []string
	err     error
}

func (*retryDialerClient) IsClosed() bool { return false }
func (*retryDialerClient) OpenStream(context.Context, string, string, io.Reader, bool) (io.ReadCloser, xnet.Addr, xnet.Addr, error) {
	return nil, nil, nil, nil
}

func (c *retryDialerClient) PostPacket(_ context.Context, _, _, _ string, payload buf.MultiBuffer) error {
	data := make([]byte, payload.Len())
	payload.Copy(data)
	c.payload = append(c.payload, string(data))
	buf.ReleaseMulti(payload)
	c.calls++
	if c.calls <= c.fail {
		if c.err != nil {
			return c.err
		}
		return &retryTestError{}
	}
	return nil
}

type retryTestError struct{}

func (*retryTestError) Error() string   { return "transient upload error" }
func (*retryTestError) Timeout() bool   { return true }
func (*retryTestError) Temporary() bool { return true }

func TestPostPacketWithRetry(t *testing.T) {
	old := uploadPacketRetryDelay
	uploadPacketRetryDelay = time.Millisecond
	defer func() { uploadPacketRetryDelay = old }()

	c := &retryDialerClient{fail: 2}
	if err := postPacketWithRetry(c, context.Background(), "http://example.invalid/", "sid", "7", []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if c.calls != uploadPacketMaxAttempts {
		t.Fatalf("calls=%d, want %d", c.calls, uploadPacketMaxAttempts)
	}
	for i, got := range c.payload {
		if got != "hello" {
			t.Fatalf("attempt %d payload=%q", i, got)
		}
	}
}

func TestPostPacketWithRetryDoesNotRetryPermanentError(t *testing.T) {
	c := &retryDialerClient{fail: 100}
	c.err = &packetHTTPStatusError{code: 400}
	if err := postPacketWithRetry(c, context.Background(), "http://example.invalid/", "sid", "7", []byte("hello")); err == nil {
		t.Fatal("expected an error")
	}
	if c.calls != 1 {
		t.Fatalf("calls=%d, want 1", c.calls)
	}
}

func TestPostPacketWithRetryStopsOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := &retryDialerClient{fail: 1}
	if err := postPacketWithRetry(c, ctx, "http://example.invalid/", "sid", "7", []byte("hello")); err == nil {
		t.Fatal("expected context error")
	}
	if c.calls != 0 {
		t.Fatalf("calls=%d, want 0", c.calls)
	}
}
