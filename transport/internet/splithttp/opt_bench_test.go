package splithttp_test

import (
	"testing"

	. "github.com/xtls/xray-core/transport/internet/splithttp"
)

var normalizedDefaultsSink [5]interface{}

func BenchmarkGetRequestHeader(b *testing.B) {
	config := &Config{
		Path:    "/x",
		Headers: map[string]string{"User-Agent": "bench"},
	}
	_ = config.GetRequestHeader()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = config.GetRequestHeader()
	}
}

func BenchmarkConfigDefaults(b *testing.B) {
	config := &Config{}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		normalizedDefaultsSink[0] = config.GetNormalizedScMaxEachPostBytes()
		normalizedDefaultsSink[1] = config.GetNormalizedScMinPostsIntervalMs()
		normalizedDefaultsSink[2] = config.GetNormalizedScStreamUpServerSecs()
		normalizedDefaultsSink[3] = config.GetNormalizedUplinkChunkSize()
		normalizedDefaultsSink[4] = config.GetNormalizedXPaddingBytes()
	}
}

func BenchmarkUploadQueueSequential(b *testing.B) {
	payloads := make([][]byte, 32)
	for i := range payloads {
		payloads[i] = make([]byte, 512)
	}
	dst := make([]byte, 4096)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		q := NewUploadQueue(64)
		for j := range payloads {
			if err := q.Push(Packet{Payload: payloads[j], Seq: uint64(j)}); err != nil {
				b.Fatal(err)
			}
		}
		b.StartTimer()
		for range payloads {
			if _, err := q.Read(dst); err != nil {
				b.Fatal(err)
			}
		}
	}
}
