package splithttp

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/xtls/xray-core/common/http2"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/transport/internet"
	"github.com/xtls/xray-core/transport/internet/tls"
)

func TestStreamRequestContentTypeFollowsProfile(t *testing.T) {
	requestBody := func() *http.Request {
		req, err := http.NewRequest(http.MethodPost, "https://example.test/stream", strings.NewReader("payload"))
		if err != nil {
			t.Fatal(err)
		}
		return req
	}

	t.Run("legacy exported request keeps gRPC default", func(t *testing.T) {
		cfg := &Config{Path: "/stream"}
		req := requestBody()
		cfg.FillStreamRequest(req, "session", "")
		if got := req.Header.Get("Content-Type"); got != "application/grpc" {
			t.Fatalf("legacy Content-Type = %q", got)
		}
	})
	t.Run("Chromium fetch stream has no synthetic Content-Type", func(t *testing.T) {
		cfg := &Config{Path: "/stream"}
		req := requestBody()
		cfg.fillStreamRequest(req, "session", "", http2.Chromium)
		if got := req.Header.Get("Content-Type"); got != "" {
			t.Fatalf("Chromium Content-Type = %q, want absent", got)
		}
		if got := req.Header.Get("Sec-Fetch-Mode"); got != "cors" {
			t.Fatalf("Chromium Sec-Fetch-Mode = %q", got)
		}
		if got := req.Header.Get("Priority"); got != "u=1, i" {
			t.Fatalf("Chromium Priority = %q", got)
		}
	})
	t.Run("explicit Content-Type wins", func(t *testing.T) {
		for _, browser := range []http2.Browser{http2.Chromium, http2.Firefox, http2.Golang} {
			cfg := &Config{Path: "/stream", Headers: map[string]string{"Content-Type": "application/octet-stream"}}
			req := requestBody()
			cfg.fillStreamRequest(req, "session", "", browser)
			if got := req.Header.Get("Content-Type"); got != "application/octet-stream" {
				t.Fatalf("browser %v Content-Type = %q", browser, got)
			}
		}
	})
	t.Run("Firefox fetch stream omits gRPC default", func(t *testing.T) {
		cfg := &Config{Path: "/stream"}
		req := requestBody()
		cfg.fillStreamRequest(req, "session", "", http2.Firefox)
		if got := req.Header.Get("Content-Type"); got != "" {
			t.Fatalf("Firefox Content-Type = %q, want absent", got)
		}
	})
	t.Run("Go profile remains compatible", func(t *testing.T) {
		cfg := &Config{Path: "/stream"}
		req := requestBody()
		cfg.fillStreamRequest(req, "session", "", http2.Golang)
		if got := req.Header.Get("Content-Type"); got != "application/grpc" {
			t.Fatalf("Go Content-Type = %q", got)
		}
	})
	t.Run("noGRPCHeader still suppresses default", func(t *testing.T) {
		cfg := &Config{Path: "/stream", NoGRPCHeader: true}
		req := requestBody()
		cfg.FillStreamRequest(req, "session", "")
		if got := req.Header.Get("Content-Type"); got != "" {
			t.Fatalf("NoGRPCHeader Content-Type = %q", got)
		}
	})
}

func TestDialRejectsMismatchedTLSAndH2BeforeConnecting(t *testing.T) {
	stream := &internet.MemoryStreamConfig{
		ProtocolName: "xhttp",
		ProtocolSettings: &Config{
			Path: "/stream", Mode: "stream-one",
			H2Params: []byte(`{"h2Browser":"firefox"}`),
		},
		SecurityType: "tls",
		SecuritySettings: &tls.Config{
			Fingerprint:  "chrome",
			NextProtocol: []string{"h2"},
		},
	}
	d, err := NewDialer(context.Background(), stream)
	if err != nil {
		t.Fatal(err)
	}
	if closer, ok := d.(interface{ Close() error }); ok {
		defer closer.Close()
	}
	_, err = d.Dial(context.Background(), xnet.TCPDestination(xnet.LocalHostIP, xnet.Port(1)))
	if err == nil || !strings.Contains(err.Error(), "inconsistent XHTTP TLS/HTTP2 profile") ||
		!strings.Contains(err.Error(), `family Chrome requires h2Browser "chromium"`) {
		t.Fatalf("Dial error = %v, want explicit TLS/HTTP2 conflict", err)
	}
}

func TestStreamFlushDelayConfigReachesClient(t *testing.T) {
	stream := &internet.MemoryStreamConfig{
		ProtocolName: "xhttp",
		ProtocolSettings: &Config{
			Path: "/stream", Mode: "stream-one",
			H2Params: []byte(`{"h2Browser":"chromium","streamFlushDelayMicros":-1}`),
		},
		SecurityType: "tls",
		SecuritySettings: &tls.Config{
			Fingerprint:  "chrome",
			NextProtocol: []string{"h2"},
		},
	}
	cfg := stream.ProtocolSettings.(*Config)
	clientForDelay := func(delay string) *DefaultDialerClient {
		cfg.H2Params = []byte(`{"h2Browser":"chromium","streamFlushDelayMicros":` + delay + `}`)
		_, options, err := DecodeH2Params(cfg.H2Params)
		if err != nil {
			t.Fatal(err)
		}
		return createHTTPClient(context.Background(), xnet.TCPDestination(xnet.LocalHostIP, xnet.Port(1)), stream, nil, options, http2.Chromium).(*DefaultDialerClient)
	}
	disabled := clientForDelay("-1")
	if disabled.streamUploadChunk != 0 || disabled.streamFlushDelay != 0 {
		t.Fatalf("disabled upload tuning = chunk %d delay %v", disabled.streamUploadChunk, disabled.streamFlushDelay)
	}
	disabled.cancel()
	custom := clientForDelay("250")
	if custom.streamUploadChunk != http2.DefaultMaxStreamBufferBytes || custom.streamFlushDelay != 250*time.Microsecond {
		t.Fatalf("custom upload tuning = chunk %d delay %v", custom.streamUploadChunk, custom.streamFlushDelay)
	}
	custom.cancel()
	defaults := clientForDelay("0")
	if defaults.streamUploadChunk != http2.DefaultMaxStreamBufferBytes || defaults.streamFlushDelay != chromiumStreamCoalesceDelay {
		t.Fatalf("default upload tuning = chunk %d delay %v", defaults.streamUploadChunk, defaults.streamFlushDelay)
	}
	defaults.cancel()
}

func TestLegacySourcePolicySelectsChromiumClient(t *testing.T) {
	stream := &internet.MemoryStreamConfig{
		ProtocolName: "xhttp",
		ProtocolSettings: &Config{
			Path: "/stream", Mode: "stream-one",
			H2Params: []byte(`{"h2Browser":"chromium","streamChunkPolicy":"source"}`),
		},
		SecurityType: "tls",
		SecuritySettings: &tls.Config{
			Fingerprint:  "chrome",
			NextProtocol: []string{"h2"},
		},
	}
	_, options, err := DecodeH2Params(stream.ProtocolSettings.(*Config).H2Params)
	if err != nil {
		t.Fatal(err)
	}
	if options.StreamChunkPolicy != "chromium" {
		t.Fatalf("legacy source option = %q, want chromium", options.StreamChunkPolicy)
	}
	client := createHTTPClient(context.Background(), xnet.TCPDestination(xnet.LocalHostIP, xnet.Port(1)), stream, nil, options, http2.Chromium).(*DefaultDialerClient)
	defer client.cancel()
	if client.streamChunkPolicy != "chromium" || client.streamUploadChunk != http2.DefaultMaxStreamBufferBytes {
		t.Fatalf("legacy source client = policy %q chunk %d, want chromium/%d", client.streamChunkPolicy, client.streamUploadChunk, http2.DefaultMaxStreamBufferBytes)
	}
}
