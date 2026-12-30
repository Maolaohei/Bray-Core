package splithttp

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"testing"

	"github.com/xtls/xray-core/common/buf"
)

func TestPacketUpH1FastPathMatchesRequestWrite(t *testing.T) {
	cases := []struct {
		name string
		cfg  *Config
		raw  string
	}{
		{"default", &Config{Path: "/tcp", Mode: "packet-up"}, "http://127.0.0.1:8080/tcp"},
		{"path-query", &Config{Path: "/tcp?ed=2048", Mode: "packet-up"}, "http://127.0.0.1:8080/tcp?ed=2048"},
		{"custom-headers", &Config{Path: "/sh", Headers: map[string]string{"X-Test": "v", "User-Agent": "curl"}}, "http://example.test/sh"},
		{"uplink-options", &Config{Path: "/sh", UplinkHTTPMethod: "OPTIONS"}, "http://example.test/sh"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			cfg.XPaddingBytes = &RangeConfig{From: 128, To: 128}
			if !cfg.canUsePacketUpH1FastPath() {
				t.Fatal("expected fast path eligibility")
			}
			payload := []byte("hello TCP XHTTP")
			sessionID, seqStr := "AbC123", "42"

			req, err := http.NewRequestWithContext(context.Background(), cfg.GetNormalizedUplinkHTTPMethod(), tc.raw, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := cfg.FillPacketRequest(req, sessionID, seqStr, buf.MultiBuffer{buf.FromBytes(payload)}); err != nil {
				t.Fatal(err)
			}
			var slow bytes.Buffer
			if err := req.Write(&slow); err != nil {
				t.Fatal(err)
			}

			u, err := url.Parse(tc.raw)
			if err != nil {
				t.Fatal(err)
			}
			base := u.Scheme + "://" + u.Host + u.EscapedPath()
			prefix := u.EscapedPath()
			if prefix == "" {
				prefix = "/"
			}
			if prefix[len(prefix)-1] != '/' {
				prefix += "/"
			}
			reqURI := prefix + sessionID + "/" + seqStr
			if u.RawQuery != "" {
				reqURI += "?" + u.RawQuery
			}
			var fast bytes.Buffer
			cfg.writePacketUpH1Request(&fast, cfg.getPacketUpH1Template(), cfg.GetNormalizedUplinkHTTPMethod(), base, reqURI, u.Host, payload)
			if fast.String() != slow.String() {
				t.Fatalf("wire mismatch\nslow: %q\nfast: %q", slow.String(), fast.String())
			}
		})
	}
}

func TestPacketUpH1TemplateHeadersCanonical(t *testing.T) {
	cfg := &Config{Path: "/sh", Headers: map[string]string{"x-custom": "abc"}}
	tmpl := cfg.getPacketUpH1Template()
	all := append(append([]byte(nil), tmpl.beforeReferer...), tmpl.afterReferer...)
	if !bytes.Contains(all, []byte("X-Custom: abc\r\n")) {
		t.Fatalf("canonical header missing: %q", all)
	}
	if !bytes.Contains(all, []byte("Sec-CH-UA: ")) {
		t.Fatalf("masquerade header missing: %q", all)
	}
}
