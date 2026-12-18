package splithttp_test

import (
	"testing"

	. "github.com/xtls/xray-core/transport/internet/splithttp"
)

func TestNormalizedDefaults(t *testing.T) {
	config := &Config{}
	cases := []struct {
		name     string
		got      *RangeConfig
		wantFrom int32
		wantTo   int32
	}{
		{"ScMaxEachPostBytes", config.GetNormalizedScMaxEachPostBytes(), 1000000, 1000000},
		{"ScMinPostsIntervalMs", config.GetNormalizedScMinPostsIntervalMs(), 30, 30},
		{"ScStreamUpServerSecs", config.GetNormalizedScStreamUpServerSecs(), 20, 80},
		{"XPaddingBytes", config.GetNormalizedXPaddingBytes(), 100, 1000},
		{"UplinkChunkSize", config.GetNormalizedUplinkChunkSize(), 1000000, 1000000},
		{"UplinkChunkSizeCookie", (&Config{UplinkDataPlacement: PlacementCookie}).GetNormalizedUplinkChunkSize(), 2048, 3072},
		{"UplinkChunkSizeHeader", (&Config{UplinkDataPlacement: PlacementHeader}).GetNormalizedUplinkChunkSize(), 3000, 4000},
	}
	for _, tc := range cases {
		if tc.got == nil || tc.got.From != tc.wantFrom || tc.got.To != tc.wantTo {
			t.Fatalf("%s: got %+v, want From=%d To=%d", tc.name, tc.got, tc.wantFrom, tc.wantTo)
		}
	}
}

func TestGetRequestHeaderReturnsIndependentCopy(t *testing.T) {
	config := &Config{
		Path:    "/x",
		Headers: map[string]string{"User-Agent": "bench"},
	}
	first := config.GetRequestHeader()
	first.Set("X-Bench", "mutated")
	second := config.GetRequestHeader()
	if second.Get("X-Bench") != "" {
		t.Fatalf("header mutation leaked between requests: %q", second.Get("X-Bench"))
	}
}
