package splithttp

import (
	stdnet "net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/xtls/xray-core/common/utils"
)

var xhttpStreamHeaderSink *http.Header
var xhttpPaddingSink string

// buildStreamHeaderUncached reproduces the original per-stream header
// construction (before header template caching and zero-copy padding) so the
// improvement is reproducible from this tree alone.
func buildStreamHeaderUncached(c *Config, req *http.Request, hasBody bool) {
	header := http.Header{}
	for k, v := range c.Headers {
		header.Add(k, v)
	}
	utils.TryDefaultHeadersWith(header, "fetch")
	length := int(c.GetNormalizedXPaddingBytes().rand())
	u, err := url.Parse(req.URL.String())
	if err != nil {
		return
	}
	u.RawQuery = "x_padding=" + strings.Repeat("X", length)
	header.Set("Referer", u.String())
	if hasBody && c.XPaddingMethod == "" {
		header.Set("Content-Type", "application/grpc")
	}
	req.Header = header
}

// BenchmarkXHTTPStreamHeaderTemplate measures the stream-one / stream-down /
// H2-upload request header construction: rebuilding the Chrome fetch header
// map and url.Parse/url.String X-Padding Referer per stream versus loading the
// immutable wire-formatted header cached on the dialer client.
func BenchmarkXHTTPStreamHeaderTemplate(b *testing.B) {
	cfg := &Config{Path: "/tcp", Mode: "stream-one"}
	const rawURL = "http://127.0.0.1:8080/tcp"
	req, _ := http.NewRequest("POST", rawURL, nil)
	client := &DefaultDialerClient{transportConfig: cfg, client: &http.Client{}}
	padLen, ok := cfg.fastPaddingLength()
	if !ok {
		b.Fatal("no fast padding")
	}
	client.getStreamHeader(rawURL, true, padLen)
	entries := &client.streamHeaders.Load().entries[1]

	b.Run("rebuild", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			buildStreamHeaderUncached(cfg, req, true)
		}
		xhttpStreamHeaderSink = &req.Header
	})
	b.Run("cached", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			xhttpStreamHeaderSink = entries[int(padLen)&(streamHeaderCacheSlots-1)].Load()
		}
	})
	b.Run("cached_lookup", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			xhttpStreamHeaderSink = client.getStreamHeader(rawURL, true, padLen)
		}
	})
}

// BenchmarkXHTTPServerEnvelope measures the shared per-request server-side
// preprocessing executed by every XHTTP mode (packet-up, stream-one,
// stream-up, stream-down, H1/H2/H3).
func BenchmarkXHTTPServerEnvelope(b *testing.B) {
	cfg := &Config{Path: "/tcp", Mode: "packet-up"}
	padCfg := XPaddingConfig{Length: 550, Placement: XPaddingPlacement{Placement: PlacementHeader, Header: "X-Padding"}, Method: PaddingMethodRepeatX}
	req, _ := http.NewRequest("POST", "http://127.0.0.1:8080/tcp/session/1?x_padding="+repeatXAll[:550], nil)
	refReq, _ := http.NewRequest("POST", "http://127.0.0.1:8080/tcp/session/1", nil)
	refReq.Header.Set("Referer", "http://127.0.0.1:8080/?x_padding="+repeatXAll[:550])
	w := httptest.NewRecorder()
	const addr = "127.0.0.1:54321"

	b.Run("GeneratePadding", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			xhttpPaddingSink = GeneratePadding(PaddingMethodRepeatX, 550)
		}
	})
	b.Run("ApplyXPaddingToResponse", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			w.Header().Del("X-Padding")
			cfg.ApplyXPaddingToResponse(w, padCfg)
		}
	})
	b.Run("ExtractQuery", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			cfg.ExtractXPaddingFromRequest(req, false)
		}
	})
	b.Run("ExtractReferer", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			cfg.ExtractXPaddingFromRequest(refReq, false)
		}
	})
	b.Run("ParseRemoteAddr", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = parseRemoteAddr(addr, 1)
		}
	})
	b.Run("ResolveTCPAddr", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_, _ = stdnet.ResolveTCPAddr("tcp", addr)
		}
	})
}
