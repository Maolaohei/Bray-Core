package buf_test

import (
	"bytes"
	"io"
	"testing"

	"github.com/xtls/xray-core/common/buf"
)

type benchTimer struct{}

func (benchTimer) Update() {}

type benchCounter struct {
	value int64
}

func (c *benchCounter) Value() int64          { return c.value }
func (c *benchCounter) Set(v int64) int64     { old := c.value; c.value = v; return old }
func (c *benchCounter) Add(delta int64) int64 { old := c.value; c.value += delta; return old }

func BenchmarkCopyWithOptions(b *testing.B) {
	payload := bytes.Repeat([]byte("x"), 1<<20)
	var size buf.SizeCounter
	var counter benchCounter
	var timer benchTimer

	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		reader := buf.NewReader(bytes.NewReader(payload))
		if err := buf.Copy(reader, buf.Discard,
			buf.UpdateActivity(timer),
			buf.CountSize(&size),
			buf.AddToStatCounter(&counter),
		); err != nil {
			b.Fatal(err)
		}
	}
}

type staticMultiBufferReader struct {
	mb        buf.MultiBuffer
	remaining int
}

func (r *staticMultiBufferReader) ReadMultiBuffer() (buf.MultiBuffer, error) {
	if r.remaining == 0 {
		return nil, io.EOF
	}
	r.remaining--
	return r.mb, nil
}

type noopMultiBufferWriter struct{}

func (noopMultiBufferWriter) WriteMultiBuffer(buf.MultiBuffer) error { return nil }

func BenchmarkCopyOptionsOverhead(b *testing.B) {
	payload := buf.New()
	payload.Write(bytes.Repeat([]byte("x"), 4096))
	defer payload.Release()
	mb := buf.MultiBuffer{payload}

	var size buf.SizeCounter
	var counter benchCounter
	var timer benchTimer

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		reader := staticMultiBufferReader{mb: mb, remaining: 64}
		if err := buf.Copy(&reader, noopMultiBufferWriter{},
			buf.UpdateActivity(timer),
			buf.CountSize(&size),
			buf.AddToStatCounter(&counter),
		); err != nil {
			b.Fatal(err)
		}
	}
}
