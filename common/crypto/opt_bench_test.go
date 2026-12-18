package crypto

import "testing"

func BenchmarkRandBetween(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = RandBetween(0, 1<<30)
	}
}
