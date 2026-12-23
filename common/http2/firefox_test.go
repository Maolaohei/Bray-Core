package http2

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"golang.org/x/net/http2/hpack"
)

func TestFirefoxFirstFrames(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	tr := &Transport{Browser: Firefox, DialTLSContext: func(context.Context, string, string, *tls.Config) (net.Conn, error) {
		return client, nil
	}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		req, _ := http.NewRequest("POST", "https://example.com/x?y", bytes.NewReader(make([]byte, 10)))
		for _, k := range []string{"TE", "Priority", "Cookie", "Authorization", "Origin", "Content-Type", "Referer", "Accept-Language", "Accept", "User-Agent", "X-Own"} {
			req.Header.Set(k, "v")
		}
		tr.RoundTrip(req)
	}()
	defer func() {
		server.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("RoundTrip did not return after closing the test peer")
		}
	}()

	server.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.ReadFull(server, make([]byte, len(clientPreface))); err != nil {
		t.Fatal(err)
	}
	fr := NewFramer(server, server)
	fr.ReadMetaHeaders = hpack.NewDecoder(firefoxHeaderTableSize, nil)
	f, err := fr.ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	var settings []Setting
	f.(*SettingsFrame).ForeachSetting(func(s Setting) error { settings = append(settings, s); return nil })
	if want := []Setting{{1, 65536}, {2, 0}, {4, 131072}, {5, 16384}}; !slices.Equal(settings, want) {
		t.Error("settings ", settings, ", want ", want)
	}
	if f, err = fr.ReadFrame(); err != nil {
		t.Fatal(err)
	}
	if wu, ok := f.(*WindowUpdateFrame); !ok || wu.Increment != 12517377 {
		t.Errorf("connection window update = %v, want increment 12517377", f)
	}
	if f, err = fr.ReadFrame(); err != nil {
		t.Fatal(err)
	}
	h := f.(*MetaHeadersFrame)
	if want := (PriorityParam{Exclusive: false, StreamDep: 0, Weight: firefoxNormalPriorityWeight}); h.Priority != want {
		t.Error("priority ", h.Priority, ", want ", want)
	}
	var names []string
	var encoding []string
	for _, field := range h.Fields {
		names = append(names, field.Name)
		if field.Name == "accept-encoding" {
			encoding = append(encoding, field.Value)
		}
	}
	if want := []string{
		":method", ":path", ":authority", ":scheme", "user-agent", "accept", "accept-language",
		"accept-encoding", "referer", "content-type", "content-length", "origin", "authorization",
		"cookie", "priority", "te", "x-own",
	}; !slices.Equal(names, want) {
		t.Error("headers ", names, ", want ", want)
	}
	if !slices.Equal(encoding, []string{"gzip"}) {
		t.Error("accept-encoding ", encoding, ", want [gzip]")
	}
	if f, err = fr.ReadFrame(); err != nil {
		t.Fatal(err)
	}
	if wu, ok := f.(*WindowUpdateFrame); !ok || wu.StreamID != 1 || wu.Increment != firefoxConnWindow-firefoxAdvertisedStream {
		t.Errorf("stream window update = %v, want stream 1 increment %d", f, firefoxConnWindow-firefoxAdvertisedStream)
	}
}

func TestFirefoxWindowDefaultsAndOverrides(t *testing.T) {
	conf := configFromTransport(&Transport{Browser: Firefox})
	if conf.MaxDecoderHeaderTableSize != firefoxHeaderTableSize || conf.MaxEncoderHeaderTableSize != firefoxHeaderTableSize ||
		conf.MaxReadFrameSize != minMaxFrameSize || conf.MaxUploadBufferPerStream != firefoxConnWindow ||
		conf.MaxUploadBufferPerConnection != firefoxConnWindow || conf.refundOnArrival {
		t.Fatalf("unexpected Firefox defaults: %+v", conf)
	}
	if got := firefoxSettings(&conf); !slices.Equal(got, []Setting{{1, 65536}, {2, 0}, {4, 131072}, {5, 16384}}) {
		t.Fatalf("Firefox settings = %v", got)
	}
	if got := firefoxStreamWindowUpdate(conf.MaxUploadBufferPerStream); got != 12451840 {
		t.Fatalf("default stream update = %d, want 12451840", got)
	}

	// Explicit smaller values are respected. A larger effective stream window
	// keeps the advertised 128 KiB but is expanded immediately per stream.
	conf = http2Config{
		MaxDecoderHeaderTableSize:    8192,
		MaxEncoderHeaderTableSize:    16384,
		MaxReadFrameSize:             32768,
		MaxUploadBufferPerStream:     262144,
		MaxUploadBufferPerConnection: 8 << 20,
	}
	conf.setFirefoxDefaults()
	if conf.MaxDecoderHeaderTableSize != 8192 || conf.MaxEncoderHeaderTableSize != 16384 || conf.MaxReadFrameSize != 32768 ||
		conf.MaxUploadBufferPerStream != 262144 || conf.MaxUploadBufferPerConnection != 8<<20 {
		t.Fatalf("explicit Firefox values overwritten: %+v", conf)
	}
	if got := firefoxSettings(&conf); !slices.Equal(got, []Setting{{1, 8192}, {2, 0}, {4, 131072}, {5, 32768}}) {
		t.Fatalf("custom Firefox settings = %v", got)
	}
	if got := firefoxStreamWindowUpdate(conf.MaxUploadBufferPerStream); got != 131072 {
		t.Fatalf("expanded stream update = %d, want 131072", got)
	}
	for effective, want := range map[int32]uint32{65536: 0, 131072: 0, 131073: 1, 262144: 131072} {
		if got := firefoxStreamWindowUpdate(effective); got != want {
			t.Errorf("firefoxStreamWindowUpdate(%d) = %d, want %d", effective, got, want)
		}
	}
}

func TestFirefoxAcceptEncoding(t *testing.T) {
	for _, vv := range [][]string{nil, {""}} {
		req, _ := http.NewRequest("GET", "https://example.com/", nil)
		if vv != nil {
			req.Header["Accept-Encoding"] = vv
		}
		var got []string
		encodeRequestHeaders(req, true, Firefox, 1<<20, func(name, value string) {
			if name == "accept-encoding" {
				got = append(got, value)
			}
		})
		if want := append(slices.Clone(vv), "gzip"); !slices.Equal(got, want) {
			t.Errorf("accept-encoding %q, want %q", got, want)
		}
	}
}

func TestFirefoxDefaultTE(t *testing.T) {
	req, _ := http.NewRequest("GET", "https://example.com/", nil)
	collectTE := func() []string {
		var got []string
		encodeRequestHeaders(req, true, Firefox, 1<<20, func(name, value string) {
			if name == "te" {
				got = append(got, value)
			}
		})
		return got
	}
	if got := collectTE(); !slices.Equal(got, []string{"trailers"}) {
		t.Errorf("default te %q, want [trailers]", got)
	}
	req.Header.Set("TE", "custom")
	if got := collectTE(); !slices.Equal(got, []string{"custom"}) {
		t.Errorf("explicit te %q, want [custom]", got)
	}
}

func TestFirefoxRoundTrip(t *testing.T) {
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Write(body)
	}))
	s.EnableHTTP2 = true
	s.StartTLS()
	defer s.Close()
	tr := &Transport{Browser: Firefox, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	defer tr.CloseIdleConnections()
	payload := bytes.Repeat([]byte("firefox-h2-"), 4096)
	req, _ := http.NewRequest("POST", s.URL+"/echo", bytes.NewReader(payload))
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("round trip response: %d bytes, err=%v; want %d matching bytes", len(got), err, len(payload))
	}
}
