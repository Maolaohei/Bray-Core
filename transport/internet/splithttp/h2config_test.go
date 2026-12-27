package splithttp

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/xtls/xray-core/common/http2"
	"github.com/xtls/xray-core/transport/internet/reality"
	"github.com/xtls/xray-core/transport/internet/tls"
)

func TestDecodeH2Params(t *testing.T) {
	raw := []byte(`{
		"maxConcurrentStreams":128,
		"MaxReadFrameSize":32768,
		"MaxReceiveBufferPerConnection":131072,
		"MaxReceiveBufferPerStream":65536,
		"StrictMaxConcurrentRequests":true,
		"PingTimeout":5000000000,
		"SendPingTimeout":2000000000,
		"h2Browser":" Chromium ",
		"maxBufferedBytes":16777216,
		"maxTotalPrepaidBytes":33554432,
		"maxStreamBufferBytes":8192,
		"streamFlushDelayMicros":250
	}`)
	config, options, err := DecodeH2Params(raw)
	if err != nil {
		t.Fatal(err)
	}
	if config == nil {
		t.Fatal("standard HTTP/2 configuration was dropped")
	}
	if config.MaxConcurrentStreams != 128 || config.MaxReadFrameSize != 32768 ||
		config.MaxReceiveBufferPerConnection != 131072 || config.MaxReceiveBufferPerStream != 65536 ||
		!config.StrictMaxConcurrentRequests || config.PingTimeout != 5*time.Second || config.SendPingTimeout != 2*time.Second {
		t.Fatalf("unexpected standard configuration: %+v", config)
	}
	if options.Browser != H2BrowserChromium || options.MaxBufferedBytes != 16<<20 || options.MaxTotalPrepaidBytes != 32<<20 || options.MaxStreamBufferBytes != 8192 || options.StreamFlushDelay != 250*time.Microsecond {
		t.Fatalf("unexpected Bray-Core options: %+v", options)
	}

	for _, raw := range [][]byte{nil, []byte("{}"), []byte(" { } ")} {
		config, options, err := DecodeH2Params(raw)
		if err != nil || config != nil || options.Browser != H2BrowserAuto || options.MaxBufferedBytes != 0 {
			t.Errorf("DecodeH2Params(%q) = %+v, %+v, %v; want nil, auto defaults, nil", raw, config, options, err)
		}
	}
	config, options, err = DecodeH2Params([]byte(`{"h2Browser":"golang","maxBufferedBytes":-1}`))
	if err != nil || config != nil || options.Browser != H2BrowserGolang || options.MaxBufferedBytes != -1 {
		t.Fatalf("extension-only h2Params = %+v, %+v, %v", config, options, err)
	}
	config, options, err = DecodeH2Params([]byte(`{"maxTotalPrepaidBytes":8388608}`))
	if err != nil || config != nil || options.Browser != H2BrowserAuto || options.MaxTotalPrepaidBytes != 8<<20 {
		t.Fatalf("aggregate-budget-only h2Params = %+v, %+v, %v", config, options, err)
	}
	config, options, err = DecodeH2Params([]byte(`{"h2Browser":" Firefox "}`))
	if err != nil || config != nil || options.Browser != H2BrowserFirefox {
		t.Fatalf("Firefox-only h2Params = %+v, %+v, %v", config, options, err)
	}
}

func TestDecodeH2ParamsRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"blank", `   `, "expected a JSON object"},
		{"null", `null`, "expected a JSON object"},
		{"array", `[]`, "invalid h2Params"},
		{"scalar", `"chromium"`, "invalid h2Params"},
		{"unknown browser", `{"h2Browser":"opera"}`, "invalid h2Browser"},
		{"non-string browser", `{"h2Browser":5}`, "expected a string"},
		{"string flush delay", `{"streamFlushDelayMicros":"250"}`, "expected an integer"},
		{"too large flush delay", `{"streamFlushDelayMicros":1000001}`, "expected -1 (disabled)"},
		{"too negative flush delay", `{"streamFlushDelayMicros":-2}`, "expected -1 (disabled)"},
		{"fractional budget", `{"maxBufferedBytes":1.5}`, "expected an integer"},
		{"string budget", `{"maxBufferedBytes":"1MiB"}`, "expected an integer"},
		{"negative budget", `{"maxBufferedBytes":-2}`, "expected -1 (disabled)"},
		{"fractional aggregate", `{"maxTotalPrepaidBytes":1.5}`, "expected an integer"},
		{"string aggregate", `{"maxTotalPrepaidBytes":"32MiB"}`, "expected an integer"},
		{"negative aggregate", `{"maxTotalPrepaidBytes":-1}`, "expected 0 (disabled)"},
		{"fractional scratch", `{"maxStreamBufferBytes":8192.5}`, "expected an integer"},
		{"negative scratch", `{"maxStreamBufferBytes":-1}`, "expected 0 (default)"},
		{"tiny scratch", `{"maxStreamBufferBytes":1023}`, "expected 0 (default)"},
		{"oversized scratch", `{"maxStreamBufferBytes":131073}`, "expected 0 (default)"},
		{"unknown field", `{"maxStreams":10}`, "unsupported h2Params field"},
		{"duplicate browser", `{"h2Browser":"chromium","H2BROWSER":"chromium"}`, "duplicate field"},
		{"duplicate standard field", `{"MaxReadFrameSize":32768,"maxreadframesize":32768}`, "duplicate field"},
		{"short read frame", `{"MaxReadFrameSize":1024}`, "invalid h2Params.MaxReadFrameSize"},
		{"large read frame", `{"MaxReadFrameSize":16777216}`, "invalid h2Params.MaxReadFrameSize"},
		{"negative concurrency", `{"MaxConcurrentStreams":-1}`, "invalid h2Params.MaxConcurrentStreams"},
		{"oversized concurrency", `{"MaxConcurrentStreams":4294967296}`, "invalid h2Params.MaxConcurrentStreams"},
		{"small connection buffer", `{"MaxReceiveBufferPerConnection":65534}`, "invalid h2Params.MaxReceiveBufferPerConnection"},
		{"oversized connection buffer", `{"MaxReceiveBufferPerConnection":2147483648}`, "invalid h2Params.MaxReceiveBufferPerConnection"},
		{"zero stream buffer is default, negative fails", `{"MaxReceiveBufferPerStream":-1}`, "invalid h2Params.MaxReceiveBufferPerStream"},
		{"negative ping timeout", `{"PingTimeout":-1}`, "invalid h2Params.PingTimeout"},
		{"wrong standard field type", `{"StrictMaxConcurrentRequests":"yes"}`, "invalid h2Params"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, _, err := DecodeH2Params([]byte(tt.raw)); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("DecodeH2Params(%s) error = %v, want substring %q", tt.raw, err, tt.want)
			}
		})
	}
}

func TestNormalizeH2Params(t *testing.T) {
	standard := []byte(`{"MaxReadFrameSize":32768}`)
	got, err := NormalizeH2Params(standard, "")
	if err != nil || !bytes.Equal(got, standard) {
		t.Fatalf("legacy h2Params mutated: %q, %v", got, err)
	}
	got, err = NormalizeH2Params(standard, " Chromium ")
	if err != nil {
		t.Fatal(err)
	}
	config, options, err := DecodeH2Params(got)
	if err != nil {
		t.Fatal(err)
	}
	if config == nil || config.MaxReadFrameSize != 32768 || options.Browser != H2BrowserChromium {
		t.Fatalf("normalized h2Params = %q, config %+v, options %+v", got, config, options)
	}

	embedded := []byte(`{"h2Browser":"chromium","maxBufferedBytes":1048576}`)
	got, err = NormalizeH2Params(embedded, "Chromium")
	if err != nil || !bytes.Equal(got, embedded) {
		t.Fatalf("matching embedded browser was rewritten: %q, %v", got, err)
	}
	if got, err = NormalizeH2Params(embedded, ""); err != nil || !bytes.Equal(got, embedded) {
		t.Fatalf("embedded-only h2Params was rewritten: %q, %v", got, err)
	}
	if _, err = NormalizeH2Params(embedded, "golang"); err == nil || !strings.Contains(err.Error(), "conflicts") {
		t.Fatalf("conflicting browsers error = %v", err)
	}
	if _, err = NormalizeH2Params(nil, "opera"); err == nil || !strings.Contains(err.Error(), "invalid h2Browser") {
		t.Fatalf("invalid top-level browser error = %v", err)
	}
	if _, err = NormalizeH2Params([]byte(`{"typo":1}`), ""); err == nil || !strings.Contains(err.Error(), "unsupported h2Params field") {
		t.Fatalf("invalid legacy h2Params error = %v", err)
	}
}

func TestResolveH2BrowserUnifiedTLSFamily(t *testing.T) {
	tests := []struct {
		name      string
		mode      string
		hasTLS    bool
		tlsFP     string
		realityFP string
		want      http2.Browser
		wantErr   string
	}{
		{name: "cleartext auto", mode: "", want: http2.Golang},
		{name: "cleartext explicit chromium", mode: "chromium", want: http2.Chromium},
		{name: "cleartext explicit firefox", mode: "firefox", want: http2.Firefox},
		{name: "empty TLS fingerprint is uTLS Chrome", mode: "auto", hasTLS: true, want: http2.Chromium},
		{name: "Chrome auto", mode: "", hasTLS: true, tlsFP: "chrome", want: http2.Chromium},
		{name: "Chrome explicit", mode: " Chromium ", hasTLS: true, tlsFP: "chrome", want: http2.Chromium},
		{name: "Chrome versioned explicit", mode: "chromium", hasTLS: true, tlsFP: "hellochrome_133", want: http2.Chromium},
		{name: "Edge auto", hasTLS: true, tlsFP: "edge", want: http2.Chromium},
		{name: "360 auto", hasTLS: true, tlsFP: "360", want: http2.Chromium},
		{name: "QQ auto", hasTLS: true, tlsFP: "qq", want: http2.Chromium},
		{name: "Firefox auto", hasTLS: true, tlsFP: "firefox", want: http2.Firefox},
		{name: "Firefox explicit", mode: " Firefox ", hasTLS: true, tlsFP: "hellofirefox_148", want: http2.Firefox},
		{name: "Go fingerprint auto", hasTLS: true, tlsFP: "hellogolang", want: http2.Golang},
		{name: "Go fingerprint explicit", mode: "golang", hasTLS: true, tlsFP: "hellogolang", want: http2.Golang},
		{name: "Chrome explicit golang conflict", mode: "golang", hasTLS: true, tlsFP: "chrome", wantErr: `family Chrome requires h2Browser "chromium"`},
		{name: "Chrome explicit firefox conflict", mode: "firefox", hasTLS: true, tlsFP: "hellochrome_120", wantErr: `family Chrome requires h2Browser "chromium"`},
		{name: "Firefox explicit chromium conflict", mode: "chromium", hasTLS: true, tlsFP: "firefox", wantErr: `family Firefox requires h2Browser "firefox"`},
		{name: "Safari auto", hasTLS: true, tlsFP: "safari", want: http2.Safari},
		{name: "Safari explicit", mode: "safari", hasTLS: true, tlsFP: "hellosafari_16_0", want: http2.Safari},
		{name: "Safari explicit chromium rejected", mode: "chromium", hasTLS: true, tlsFP: "safari", wantErr: `family Safari requires h2Browser "safari"`},
		{name: "Safari explicit firefox rejected", mode: "firefox", hasTLS: true, tlsFP: "safari", wantErr: `family Safari requires h2Browser "safari"`},
		{name: "Safari explicit golang rejected", mode: "golang", hasTLS: true, tlsFP: "safari", wantErr: `family Safari requires h2Browser "safari"`},
		{name: "iOS explicit rejected", mode: "golang", hasTLS: true, tlsFP: "ios", wantErr: "incompatible"},
		{name: "REALITY Chrome overrides unused TLS field", mode: "auto", tlsFP: "firefox", realityFP: "chrome", want: http2.Chromium},
		{name: "REALITY Firefox auto", hasTLS: true, tlsFP: "chrome", realityFP: "firefox", want: http2.Firefox},
		{name: "REALITY Chrome explicit firefox conflict", mode: "firefox", tlsFP: "firefox", realityFP: "chrome", wantErr: `family Chrome requires h2Browser "chromium"`},
		{name: "REALITY Safari auto", hasTLS: true, tlsFP: "chrome", realityFP: "safari", want: http2.Safari},
		{name: "REALITY unsupported explicit rejected", mode: "chromium", realityFP: "ios", wantErr: "incompatible"},
		{name: "unknown TLS fingerprint uses crypto/tls", hasTLS: true, tlsFP: "not-a-fingerprint", want: http2.Golang},
		{name: "invalid explicit selector", mode: "unknown", hasTLS: true, tlsFP: "chrome", wantErr: "invalid h2Browser"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var tlsConfig *tls.Config
			if tt.hasTLS || tt.realityFP != "" {
				tlsConfig = &tls.Config{Fingerprint: tt.tlsFP}
			}
			var realityConfig *reality.Config
			if tt.realityFP != "" {
				realityConfig = &reality.Config{Fingerprint: tt.realityFP}
			}
			got, err := ResolveH2Browser(tt.mode, tlsConfig, realityConfig)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("ResolveH2Browser(%q, tls=%q, reality=%q) error = %v, want substring %q", tt.mode, tt.tlsFP, tt.realityFP, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveH2Browser(%q, tls=%q, reality=%q): %v", tt.mode, tt.tlsFP, tt.realityFP, err)
			}
			if got != tt.want {
				t.Fatalf("ResolveH2Browser(%q, tls=%q, reality=%q) = %v, want %v", tt.mode, tt.tlsFP, tt.realityFP, got, tt.want)
			}
		})
	}
}
