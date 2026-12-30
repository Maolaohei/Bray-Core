package splithttp

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"testing"

	"github.com/xtls/xray-core/common/buf"
	"github.com/xtls/xray-core/common/utils"
)

var tcpXHTTPBenchSink *h1PacketTemplate
var tcpXHTTPBenchBuffer *bytes.Buffer

// buildRequestHeaderUncached reproduces the original per-packet default header
// construction (before the per-Config template cache) so the improvement is
// reproducible from this tree alone.
func buildRequestHeaderUncached(c *Config) http.Header {
	header := http.Header{}
	for k, v := range c.Headers {
		header.Add(k, v)
	}
	utils.TryDefaultHeadersWith(header, "fetch")
	return header
}

// BenchmarkTCPXHTTPPacketUpHeaderTemplate measures the TCP XHTTP packet-up
// browser-header acquisition cost: rebuilding the Chrome fetch header map for
// every POST versus loading the immutable wire-formatted template cached on the
// dialer client.
func BenchmarkTCPXHTTPPacketUpHeaderTemplate(b *testing.B) {
	cfg := &Config{Path: "/tcp", Mode: "packet-up"}
	client := &DefaultDialerClient{}
	client.packetTemplate.Store(cfg.getPacketUpH1Template())

	b.Run("rebuild", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = buildRequestHeaderUncached(cfg)
		}
	})
	b.Run("cached", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			tcpXHTTPBenchSink = client.packetTemplate.Load()
		}
	})
}

// BenchmarkTCPXHTTPPacketUpSerialize compares net/http request serialization
// with the direct HTTP/1.1 encoder used by the packet-up fast path.
func BenchmarkTCPXHTTPPacketUpSerialize(b *testing.B) {
	cfg := &Config{Path: "/tcp", Mode: "packet-up", XPaddingBytes: &RangeConfig{From: 100, To: 1000}}
	raw := "http://127.0.0.1:8080/tcp"
	u, err := url.Parse(raw)
	if err != nil {
		b.Fatal(err)
	}
	base := u.Scheme + "://" + u.Host + u.EscapedPath()
	prefix := u.EscapedPath() + "/"
	tmpl := cfg.getPacketUpH1Template()
	payload := make([]byte, 64)

	b.Run("net_http", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			req, err := http.NewRequestWithContext(context.Background(), "POST", raw, nil)
			if err != nil {
				b.Fatal(err)
			}
			if err := cfg.FillPacketRequest(req, "session", "1", buf.MultiBuffer{buf.FromBytes(payload)}); err != nil {
				b.Fatal(err)
			}
			var dst bytes.Buffer
			if err := req.Write(&dst); err != nil {
				b.Fatal(err)
			}
			tcpXHTTPBenchBuffer = &dst
		}
	})
	b.Run("direct", func(b *testing.B) {
		var dst bytes.Buffer
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			dst.Reset()
			cfg.writePacketUpH1Request(&dst, tmpl, "POST", base, prefix+"session/1", u.Host, payload)
		}
		tcpXHTTPBenchBuffer = &dst
	})
}
