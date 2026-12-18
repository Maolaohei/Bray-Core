package crypto

import "testing"

func TestRandBetweenBounds(t *testing.T) {
	cases := []struct {
		from, to int64
	}{
		{0, 1},
		{5, 5},
		{0, 2},
		{-100, 100},
		{100, -100},
		{-1 << 40, 1 << 40},
	}
	for _, tc := range cases {
		lo, hi := tc.from, tc.to
		if lo > hi {
			lo, hi = hi, lo
		}
		if lo == hi {
			if got := RandBetween(tc.from, tc.to); got != lo {
				t.Fatalf("RandBetween(%d, %d) = %d, want %d", tc.from, tc.to, got, lo)
			}
			continue
		}
		for i := 0; i < 1000; i++ {
			got := RandBetween(tc.from, tc.to)
			if got < lo || got >= hi {
				t.Fatalf("RandBetween(%d, %d) = %d, want [%d, %d)", tc.from, tc.to, got, lo, hi)
			}
		}
	}
}
