package splithttp

import (
	"bytes"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestStreamSourceChunkReaderPreservesWriteBoundaries(t *testing.T) {
	cases := []struct {
		name   string
		writes []int
		want   []int
	}{
		{"sixty-four KiB becomes four full slices and its natural tail", []int{65536}, []int{16375, 16375, 16375, 16375, 36}},
		{"eighty-two byte writes stay separate", []int{8192, 8192, 8192}, []int{8192, 8192, 8192}},
		{"a large write is split only at the frame cap", []int{20000}, []int{16375, 3625}},
		{"tiny write boundaries are not glued by a timer", []int{1000, 2000}, []int{1000, 2000}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, b := net.Pipe()
			reader := newStreamSourceChunkReader(a, chromiumStreamChunkSize)
			defer reader.Close()
			all := make([]byte, 0)
			for i, n := range tc.writes {
				all = append(all, bytes.Repeat([]byte{byte(i + 1)}, n)...)
			}
			errc := make(chan error, 1)
			go func() {
				for i, n := range tc.writes {
					p := bytes.Repeat([]byte{byte(i + 1)}, n)
					for len(p) > 0 {
						nn, err := b.Write(p)
						if err != nil {
							errc <- err
							return
						}
						p = p[nn:]
					}
				}
				_ = b.Close()
				errc <- nil
			}()

			got := make([]int, 0, len(tc.want))
			combined := make([]byte, 0)
			for {
				_ = reader.pipe.SetReadDeadline(time.Now().Add(5 * time.Second))
				p := make([]byte, chromiumStreamChunkSize)
				n, err := reader.Read(p)
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatalf("Read: %v", err)
				}
				got = append(got, n)
				combined = append(combined, p[:n]...)
			}
			if err := <-errc; err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("chunk lengths = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("chunk %d = %d, want %d (all %v)", i, got[i], tc.want[i], got)
				}
			}
			if !bytes.Equal(combined, all) {
				t.Fatal("payload changed while shaping")
			}
		})
	}
}

func TestStreamChunkPolicyDecode(t *testing.T) {
	_, options, err := DecodeH2Params([]byte(`{"h2Browser":"chromium","streamChunkPolicy":"source"}`))
	if err != nil {
		t.Fatal(err)
	}
	if options.StreamChunkPolicy != "source" {
		t.Fatalf("StreamChunkPolicy = %q, want source", options.StreamChunkPolicy)
	}
	if _, _, err := DecodeH2Params([]byte(`{"streamChunkPolicy":"random"}`)); err == nil || !strings.Contains(err.Error(), "expected full or source") {
		t.Fatalf("invalid policy error = %v", err)
	}
}

func TestStreamChunkPolicySelection(t *testing.T) {
	cases := []struct {
		browser, policy string
		want            bool
	}{
		{H2BrowserChromium, "", true},
		{H2BrowserChromium, "full", true},
		{H2BrowserChromium, "source", false},
		{H2BrowserFirefox, "source", false},
	}
	for _, tc := range cases {
		if got := chromiumResponseCoalescing(tc.browser, tc.policy); got != tc.want {
			t.Fatalf("chromiumResponseCoalescing(%q, %q) = %v, want %v", tc.browser, tc.policy, got, tc.want)
		}
	}
}
