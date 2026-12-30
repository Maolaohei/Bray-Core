package splithttp

import (
	"context"
	stdnet "net"
	"net/http"
	"runtime"
	"testing"
	"time"
	"weak"
)

// A long-running process creates fresh Config clones whenever createHTTPClient
// attaches a browser User-Agent. Global template caches must not pin those
// short-lived Configs (or their templates) forever.
func TestStabilityGlobalTemplateCachesAreWeak(t *testing.T) {
	var keys []weak.Pointer[Config]
	for i := 0; i < 60; i++ {
		cfg := (&Config{Path: "/tcp", Mode: "stream-one"}).withUserAgent("StabilityTestUA")
		keys = append(keys, weak.Make(cfg))
		_ = cfg.GetRequestHeader()
		_ = cfg.getPacketUpH1Template()
	}
	for i := 0; i < 3; i++ {
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}
	alive := 0
	for _, k := range keys {
		if k.Value() != nil {
			alive++
		}
	}
	if alive != 0 {
		t.Fatalf("global caches retain %d/60 short-lived Configs", alive)
	}
	headerEntries, packetEntries := 0, 0
	requestHeaderTemplates.Range(func(_, _ any) bool { headerEntries++; return true })
	packetUpH1Templates.Range(func(_, _ any) bool { packetEntries++; return true })
	if headerEntries > 4 || packetEntries > 4 {
		t.Fatalf("global caches leaked entries: header=%d packet=%d", headerEntries, packetEntries)
	}
}

func TestStabilityStreamHeaderCacheBounded(t *testing.T) {
	client := &DefaultDialerClient{transportConfig: &Config{Path: "/tcp"}, client: &http.Client{}}
	const rawURL = "http://127.0.0.1:8080/tcp"
	for padLen := int32(defaultXPaddingBytes.From); padLen < int32(defaultXPaddingBytes.To); padLen++ {
		if hdr := client.getStreamHeader(rawURL, true, padLen); hdr == nil {
			t.Fatalf("nil header for padLen %d", padLen)
		}
		if hdr := client.getStreamHeader(rawURL, false, padLen); hdr == nil {
			t.Fatalf("nil download header for padLen %d", padLen)
		}
	}
	cache := client.streamHeaders.Load()
	if cache == nil {
		t.Fatal("missing cache")
	}
	entries := 0
	for profile := 0; profile < 2; profile++ {
		for i := range cache.entries[profile] {
			if cache.entries[profile][i].Load() != nil {
				entries++
			}
		}
	}
	if entries > 2*streamHeaderCacheSlots {
		t.Fatalf("stream header cache exceeded bound: %d > %d", entries, 2*streamHeaderCacheSlots)
	}
}

func TestStabilityCloseReleasesUploadConns(t *testing.T) {
	server, clientPipe := stdnet.Pipe()
	defer server.Close()
	dialerClient := &DefaultDialerClient{
		ctx:             context.Background(),
		client:          &http.Client{},
		transportConfig: &Config{Path: "/tcp"},
	}
	dialerClient.putUploadConn(NewH1Conn(clientPipe))
	if got := len(dialerClient.uploadConns); got != 1 {
		t.Fatalf("expected 1 pooled upload conn, got %d", got)
	}
	if err := dialerClient.Close(); err != nil {
		t.Fatal(err)
	}
	if got := len(dialerClient.uploadConns); got != 0 {
		t.Fatalf("Close left %d pooled upload conns", got)
	}
	_ = server.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 1)
	if _, err := server.Read(buf); err == nil {
		t.Fatal("pooled upload connection was not closed")
	}
}
