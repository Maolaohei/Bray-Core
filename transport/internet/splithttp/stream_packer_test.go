package splithttp

import (
	"math/rand"
	"testing"
)

// framePacker is the deterministic, allocation-free reference part of the
// Chromium upload shape. It keeps the maximum DATA payload that has not yet
// been emitted by the writer and reports payload sizes only when a complete
// frame is ready, or when the caller explicitly gives the writer a chance to
// make progress. The production pipe bounds its queue with the same limit;
// this model lets the sizing rules be checked independently of scheduling.
type framePacker struct {
	limit    int
	buffered int
}

func newFramePacker(limit int) *framePacker {
	if limit <= 0 || limit > chromiumStreamChunkSize {
		limit = chromiumStreamChunkSize
	}
	return &framePacker{limit: limit}
}

// offer makes n bytes available. Callers consume every reported complete
// frame before offering more bytes.
func (p *framePacker) offer(n int) (frames, payload int) {
	if n < 0 {
		panic("splithttp: negative framePacker offer")
	}
	p.buffered += n
	return p.buffered / p.limit, p.limit
}

func (p *framePacker) consume() {
	if p.buffered < p.limit {
		panic("splithttp: framePacker consume without a complete frame")
	}
	p.buffered -= p.limit
}

// flush returns the currently buffered partial payload and resets the frame.
// The caller invokes it at a read opportunity when no more bytes are already
// available. A zero return means there is nothing to send, not end-of-stream.
func (p *framePacker) flush() int {
	n := p.buffered
	p.buffered = 0
	return n
}

func (p *framePacker) pending() int {
	return p.buffered
}

func drainPacker(t *testing.T, p *framePacker, offered ...int) (full []int, partial int) {
	t.Helper()
	total := 0
	for _, n := range offered {
		total += n
		frames, size := p.offer(n)
		for i := 0; i < frames; i++ {
			full = append(full, size)
			p.consume()
			total -= size
		}
	}
	partial = p.flush()
	total -= partial
	if total != 0 || p.pending() != 0 {
		t.Fatalf("byte accounting lost %d bytes (pending=%d)", total, p.pending())
	}
	return full, partial
}

func TestFramePackerChromeShapeFromOfferedBytes(t *testing.T) {
	cases := []struct {
		name   string
		offers []int
		want   []int
	}{
		{
			name:   "one natural write is flushed without waiting",
			offers: []int{8192},
			want:   []int{8192},
		},
		{
			name:   "a full Chrome read buffer",
			offers: []int{16375},
			want:   []int{16375},
		},
		{
			name:   "four ready eight KiB writes fill two frames and carry 18 bytes",
			offers: []int{8192, 8192, 8192, 8192},
			want:   []int{16375, 16375, 18},
		},
		{
			name:   "a sixty-four KiB write has the observed four full frames and 36-byte tail",
			offers: []int{65536},
			want:   []int{16375, 16375, 16375, 16375, 36},
		},
		{
			name:   "a carried residual joins the next available write",
			offers: []int{16375, 9, 8192},
			want:   []int{16375, 8201},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newFramePacker(0)
			full, partial := drainPacker(t, p, tc.offers...)
			got := full
			if partial > 0 {
				got = append(got, partial)
			}
			if !equalInts(got, tc.want) {
				t.Fatalf("frame payloads = %v, want %v", got, tc.want)
			}
			for _, n := range got {
				if n <= 0 || n > chromiumStreamChunkSize {
					t.Fatalf("invalid DATA payload %d", n)
				}
			}
		})
	}
}

func TestFramePackerOffersAreIndependentOfBoundaries(t *testing.T) {
	rng := rand.New(rand.NewSource(0x159))
	const total = 4 << 20
	for round := 0; round < 64; round++ {
		p := newFramePacker(0)
		left := total
		sent := 0
		for left > 0 {
			n := 1 + rng.Intn(70000)
			if rng.Intn(8) == 0 {
				n = 1 + rng.Intn(37)
			}
			n = min(n, left)
			left -= n
			frames, size := p.offer(n)
			sent += frames * size
			for i := 0; i < frames; i++ {
				p.consume()
			}
			if p.pending() >= p.limit {
				t.Fatalf("pending %d not reduced below limit %d", p.pending(), p.limit)
			}
			// Simulate a scheduling boundary: whatever is currently held can be
			// flushed and must recombine with subsequent bytes without loss.
			if rng.Intn(6) == 0 {
				n := p.flush()
				if n < 0 || n >= p.limit {
					t.Fatalf("partial flush %d outside [0,%d)", n, p.limit)
				}
				sent += n
			}
		}
		sent += p.flush()
		if sent != total || p.pending() != 0 {
			t.Fatalf("round %d: emitted %d bytes, want %d", round, sent, total)
		}
	}
}

func TestFramePackerExplicitLimit(t *testing.T) {
	p := newFramePacker(4096)
	frames, size := p.offer(10000)
	if frames != 2 || size != 4096 {
		t.Fatalf("offer = (%d,%d), want (2,4096)", frames, size)
	}
	for i := 0; i < frames; i++ {
		p.consume()
	}
	if got := p.flush(); got != 1808 {
		t.Fatalf("flush = %d, want 1808", got)
	}
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
