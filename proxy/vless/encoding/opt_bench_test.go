package encoding

import (
	"bytes"
	"testing"

	"github.com/xtls/xray-core/common/buf"
	"github.com/xtls/xray-core/proxy/vless"
)

func BenchmarkEncodeHeaderAddonsVision(b *testing.B) {
	buffer := buf.New()
	defer buffer.Release()
	addons := &Addons{Flow: vless.XRV}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		buffer.Clear()
		if err := EncodeHeaderAddons(buffer, addons); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeHeaderAddonsVision(b *testing.B) {
	buffer := buf.New()
	defer buffer.Release()
	if err := EncodeHeaderAddons(buffer, &Addons{Flow: vless.XRV}); err != nil {
		b.Fatal(err)
	}
	raw := append([]byte(nil), buffer.Bytes()...)
	reader := bytes.NewReader(nil)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		reader.Reset(raw)
		buffer.Clear()
		if _, err := DecodeHeaderAddons(buffer, reader); err != nil {
			b.Fatal(err)
		}
	}
}

type releaseWriter struct{}

func (releaseWriter) WriteMultiBuffer(mb buf.MultiBuffer) error {
	buf.ReleaseMulti(mb)
	return nil
}

func BenchmarkMultiLengthPacketWriter(b *testing.B) {
	writer := NewMultiLengthPacketWriter(releaseWriter{})
	payload := bytes.Repeat([]byte("x"), 1200)

	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		mb := buf.MergeBytes(nil, payload)
		if err := writer.WriteMultiBuffer(mb); err != nil {
			b.Fatal(err)
		}
	}
}
