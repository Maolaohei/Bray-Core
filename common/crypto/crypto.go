// Package crypto provides common crypto libraries for Xray.
package crypto // import "github.com/xtls/xray-core/common/crypto"

import (
	"crypto/rand"
	"encoding/binary"

	"github.com/xtls/xray-core/common"
)

// [,)
func RandBetween(from int64, to int64) int64 {
	if from > to {
		from, to = to, from
	}
	if d := to - from; d == 0 || d == 1 {
		return from
	}
	n := uint64(to - from)
	// Reject the 2^64 mod n values that would otherwise bias the modulo
	// reduction, so every value in [from, to) is equally likely.
	threshold := -n % n
	var b [8]byte
	for {
		common.Must2(rand.Read(b[:]))
		v := binary.LittleEndian.Uint64(b[:])
		if v >= threshold {
			return from + int64(v%n)
		}
	}
}

// [,]
func RandBytesBetween(b []byte, from, to byte) {
	common.Must2(rand.Read(b))

	if from > to {
		from, to = to, from
	}

	if to-from == 255 {
		return
	}

	for i := range b {
		b[i] = from + b[i]%(to-from+1)
	}
}
