package buf_test

import (
	"bytes"
	"testing"

	"github.com/xtls/xray-core/common/buf"
)

type countingTimer struct {
	updates int
}

func (t *countingTimer) Update() { t.updates++ }

type countingStatCounter struct {
	value int64
}

func (c *countingStatCounter) Value() int64 { return c.value }
func (c *countingStatCounter) Set(v int64) int64 {
	old := c.value
	c.value = v
	return old
}

func (c *countingStatCounter) Add(delta int64) int64 {
	old := c.value
	c.value += delta
	return old
}

func TestCopyOptionsApplied(t *testing.T) {
	payload := bytes.Repeat([]byte("copy-option"), 1000)
	var size buf.SizeCounter
	var stat countingStatCounter
	var timer countingTimer

	reader := buf.NewReader(bytes.NewReader(payload))
	if err := buf.Copy(reader, buf.Discard,
		buf.UpdateActivity(&timer),
		buf.CountSize(&size),
		buf.AddToStatCounter(&stat),
	); err != nil {
		t.Fatal(err)
	}

	if size.Size != int64(len(payload)) {
		t.Fatalf("SizeCounter=%d, want %d", size.Size, len(payload))
	}
	if stat.Value() != int64(len(payload)) {
		t.Fatalf("stat counter=%d, want %d", stat.Value(), len(payload))
	}
	if timer.updates == 0 {
		t.Fatal("activity timer was not updated")
	}
}
