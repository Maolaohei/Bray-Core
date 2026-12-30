package splithttp

import (
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/xtls/xray-core/common/http2"
)

func TestStreamHeaderFastPathMatchesFillStreamRequest(t *testing.T) {
	cases := []struct {
		name    string
		cfg     *Config
		rawURL  string
		hasBody bool
		browser http2.Browser
	}{
		{"download", &Config{Path: "/tcp", Mode: "stream-down"}, "http://127.0.0.1:8080/tcp", false, http2.Chromium},
		{"stream-one-golang", &Config{Path: "/tcp", Mode: "stream-one"}, "http://127.0.0.1:8080/tcp", true, http2.Golang},
		{"stream-one-chromium", &Config{Path: "/tcp", Mode: "stream-one"}, "http://127.0.0.1:8080/tcp", true, http2.Chromium},
		{"with-query", &Config{Path: "/tcp?ed=2048", Mode: "stream-one"}, "http://127.0.0.1:8080/tcp?ed=2048", true, http2.Chromium},
		{"no-grpc", &Config{Path: "/tcp", Mode: "stream-one", NoGRPCHeader: true}, "http://127.0.0.1:8080/tcp", true, http2.Golang},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &DefaultDialerClient{transportConfig: tc.cfg, client: &http.Client{}, browser: tc.browser}
			if !client.canUseStreamHeaderFastPath() {
				t.Fatal("expected fast path to be eligible")
			}
			var body io.Reader
			if tc.hasBody {
				body = strings.NewReader("payload")
			}
			slowReq, _ := http.NewRequest("POST", tc.rawURL, body)
			tc.cfg.fillStreamRequest(slowReq, "", "", tc.browser)
			fastReq, _ := http.NewRequest("POST", tc.rawURL, nil)
			client.fillStreamRequestHeader(fastReq, tc.rawURL, "", tc.hasBody)
			slowHeader, fastHeader := slowReq.Header.Clone(), fastReq.Header.Clone()
			slowRef, fastRef := slowHeader.Get("Referer"), fastHeader.Get("Referer")
			slowHeader.Del("Referer")
			fastHeader.Del("Referer")
			if !reflect.DeepEqual(slowHeader, fastHeader) {
				t.Fatalf("header mismatch:\nslow: %v\nfast: %v", slowReq.Header, fastReq.Header)
			}
			const prefix = "x_padding="
			slowIdx, fastIdx := strings.Index(slowRef, prefix), strings.Index(fastRef, prefix)
			if slowIdx < 0 || fastIdx < 0 {
				t.Fatalf("missing x_padding: slow=%q fast=%q", slowRef, fastRef)
			}
			if slowRef[:slowIdx] != fastRef[:fastIdx] {
				t.Fatalf("Referer base mismatch: slow=%q fast=%q", slowRef, fastRef)
			}
			for _, ref := range []string{slowRef, fastRef} {
				pad := ref[strings.Index(ref, prefix)+len(prefix):]
				if len(pad) < 100 || len(pad) >= 1000 || strings.Trim(pad, "X") != "" {
					t.Fatalf("invalid x_padding in Referer: %q", ref)
				}
			}
		})
	}
}

func TestStreamHeaderFastPathFallback(t *testing.T) {
	cfg := &Config{Path: "/tcp", Headers: map[string]string{"X-Custom": "keep"}}
	client := &DefaultDialerClient{transportConfig: cfg, client: &http.Client{}, browser: http2.Chromium}
	if client.canUseStreamHeaderFastPath() {
		t.Fatal("custom headers must take the slow path")
	}
	req, _ := http.NewRequest("POST", "http://127.0.0.1:8080/tcp", nil)
	client.fillStreamRequestHeader(req, "http://127.0.0.1:8080/tcp", "session-id", false)
	if req.Header.Get("X-Custom") != "keep" {
		t.Fatal("slow path lost custom headers")
	}
	if !strings.HasSuffix(req.URL.Path, "/session-id") {
		t.Fatal("slow path lost session metadata")
	}
}

func TestFastPaddingLengthDistribution(t *testing.T) {
	cfg := &Config{}
	seen := make(map[int32]struct{})
	for i := 0; i < 5000; i++ {
		n, ok := cfg.fastPaddingLength()
		if !ok || n < 100 || n >= 1000 {
			t.Fatalf("padding out of range: %d (ok=%v)", n, ok)
		}
		seen[n] = struct{}{}
	}
	if len(seen) < 500 {
		t.Fatalf("padding lengths too repetitive: %d distinct", len(seen))
	}
	if _, ok := (&Config{XPaddingBytes: &RangeConfig{From: 16, To: 16}}).fastPaddingLength(); ok {
		t.Fatal("custom padding range must not use the default ring")
	}
}

func TestGeneratePaddingRepeatX(t *testing.T) {
	for _, n := range []int{1, 100, 550, 999, 4096, 4097, 9000} {
		if got := GeneratePadding(PaddingMethodRepeatX, n); got != strings.Repeat("X", n) {
			t.Fatalf("n=%d mismatch", n)
		}
	}
}

func TestFastXPaddingFromRaw(t *testing.T) {
	cases := []struct {
		raw  string
		want string
		ok   bool
	}{
		{"x_padding=" + repeatXAll[:550], repeatXAll[:550], true},
		{"ed=2048&x_padding=XXX&foo=bar", "XXX", true},
		{"http://127.0.0.1:8080/?x_padding=XXXX", "XXXX", true},
		{"x_padding=%58%58", "", false},
		{"other=1", "", false},
		{"prefix_x_padding=XXX", "", false},
	}
	for _, tc := range cases {
		got, ok := fastXPaddingFromRaw(tc.raw)
		if got != tc.want || ok != tc.ok {
			t.Fatalf("raw=%q got=(%q,%v) want=(%q,%v)", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
	// Equivalence with url.Values on percent-encoded and multi-parameter queries.
	for _, raw := range []string{"a=1&x_padding=%58%58&b=2", "x_padding=XYZ", "x_padding=AAA&x_padding=BBB"} {
		u, _ := url.Parse("http://x/?" + raw)
		want := u.Query().Get("x_padding")
		got, ok := fastXPaddingFromRaw(raw)
		if !ok {
			if !strings.Contains(raw, "%") && !strings.Contains(raw, "+") {
				t.Fatalf("raw=%q unexpectedly fell back", raw)
			}
			got = want // url.Values fallback handles percent-escaping
		}
		if got != want {
			t.Fatalf("raw=%q got=%q want=%q", raw, got, want)
		}
	}
}

func TestParseRemoteAddr(t *testing.T) {
	v4 := parseRemoteAddr("127.0.0.1:54321", 1)
	if v4.Network() != "tcp" || v4.String() != "127.0.0.1:54321" {
		t.Fatalf("v4 = %v", v4)
	}
	v6 := parseRemoteAddr("[::1]:443", 1)
	if v6.Network() != "tcp" || v6.String() != "[::1]:443" {
		t.Fatalf("v6 = %v", v6)
	}
	udp := parseRemoteAddr("127.0.0.1:443", 3)
	if udp.Network() != "udp" || udp.String() != "127.0.0.1:443" {
		t.Fatalf("udp = %v", udp)
	}
	bad := parseRemoteAddr("not-an-address", 1)
	if bad == nil || bad.String() != "0.0.0.0:0" {
		t.Fatalf("bad = %v", bad)
	}
}

func TestStreamHeaderFastPathConcurrent(t *testing.T) {
	cfg := &Config{Path: "/tcp", Mode: "stream-one"}
	const rawURL = "http://127.0.0.1:8080/tcp"
	client := &DefaultDialerClient{transportConfig: cfg, client: &http.Client{}, browser: http2.Golang}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				padLen, ok := cfg.fastPaddingLength()
				if !ok {
					t.Error("no fast padding")
					return
				}
				hdr := client.getStreamHeader(rawURL, true, padLen)
				idx := int(padLen) & (streamHeaderCacheSlots - 1)
				slotPadLen := int32(defaultXPaddingBytes.From) +
					int32(idx)*(int32(defaultXPaddingBytes.To)-int32(defaultXPaddingBytes.From))/streamHeaderCacheSlots
				if hdr == nil || hdr.Get("Referer") != rawURL+"?x_padding="+repeatXAll[:slotPadLen] {
					t.Errorf("bad header for padLen %d", padLen)
					return
				}
			}
		}()
	}
	wg.Wait()
}
