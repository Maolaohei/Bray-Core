package encoding

import (
	"bytes"
	"testing"

	"github.com/xtls/xray-core/common/buf"
	"github.com/xtls/xray-core/proxy/vless"
	"google.golang.org/protobuf/proto"
)

func TestVisionAddonsWireCompatibility(t *testing.T) {
	addons := &Addons{Flow: vless.XRV}
	wantPayload, err := proto.Marshal(addons)
	if err != nil {
		t.Fatal(err)
	}

	buffer := buf.New()
	defer buffer.Release()
	if err := EncodeHeaderAddons(buffer, addons); err != nil {
		t.Fatal(err)
	}
	got := buffer.Bytes()
	if len(got) != len(wantPayload)+1 || got[0] != byte(len(wantPayload)) {
		t.Fatalf("encoded length mismatch: got %x, want length %d", got, len(wantPayload))
	}
	if !bytes.Equal(got[1:], wantPayload) {
		t.Fatalf("encoded payload mismatch: got %x, want %x", got[1:], wantPayload)
	}

	decoded, err := DecodeHeaderAddons(buf.New(), bytes.NewReader(got))
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Flow != vless.XRV || len(decoded.Seed) != 0 {
		t.Fatalf("unexpected decoded addons: %+v", decoded)
	}
}

func TestVisionAddonsSeedFallback(t *testing.T) {
	addons := &Addons{Flow: vless.XRV, Seed: []byte{1, 2, 3, 4}}
	buffer := buf.New()
	defer buffer.Release()
	if err := EncodeHeaderAddons(buffer, addons); err != nil {
		t.Fatal(err)
	}

	decoded, err := DecodeHeaderAddons(buf.New(), bytes.NewReader(buffer.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Flow != vless.XRV || !bytes.Equal(decoded.Seed, addons.Seed) {
		t.Fatalf("unexpected decoded addons: %+v", decoded)
	}
}

func TestMultiLengthPacketWriterFraming(t *testing.T) {
	var out bytes.Buffer
	writer := NewMultiLengthPacketWriter(buf.NewWriter(&out))

	first := buf.New()
	first.WriteString("abc")
	second := buf.New()
	second.WriteString("hello")
	if err := writer.WriteMultiBuffer(buf.MultiBuffer{first, second}); err != nil {
		t.Fatal(err)
	}

	want := []byte{0, 3, 'a', 'b', 'c', 0, 5, 'h', 'e', 'l', 'l', 'o'}
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("framing mismatch: got %x, want %x", out.Bytes(), want)
	}
}
