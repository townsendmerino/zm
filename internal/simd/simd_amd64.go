//go:build go1.27 && goexperiment.simd && amd64

package simd

import (
	"math/bits"
	"simd/archsimd"
	"unsafe"
)

var hasAVX2 = archsimd.X86.AVX2()

func SIMDEnabled() bool { return hasAVX2 }

// NewlineMask64 extracts a 64-bit '\n' lane bitmask across 64 bytes using pure-VEX AVX2.
func NewlineMask64(p *[64]byte) uint64 {
	if !hasAVX2 {
		return newlineMaskSWAR64(p)
	}
	vNL := archsimd.BroadcastUint8x32('\n')
	lo := archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Pointer(&p[0])))
	hi := archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Pointer(&p[32])))
	return uint64(lo.Equal(vNL).ToBits()) | (uint64(hi.Equal(vNL).ToBits()) << 32)
}

// ClassifyBlock64 extracts newline and brace lane bitmasks across 64 bytes using pure-VEX AVX2.
func ClassifyBlock64(p *[64]byte) LineBlockMasks {
	if !hasAVX2 {
		return classifySWAR64(p)
	}
	vNL := archsimd.BroadcastUint8x32('\n')
	vLB := archsimd.BroadcastUint8x32('{')
	vRB := archsimd.BroadcastUint8x32('}')

	lo := archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Pointer(&p[0])))
	hi := archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Pointer(&p[32])))

	return LineBlockMasks{
		Newlines: uint64(lo.Equal(vNL).ToBits()) | (uint64(hi.Equal(vNL).ToBits()) << 32),
		Braces: uint64(lo.Equal(vLB).Or(lo.Equal(vRB)).ToBits()) |
			(uint64(hi.Equal(vLB).Or(hi.Equal(vRB)).ToBits()) << 32),
	}
}

// CommonPrefixBytes returns the number of leading identical bytes between a and b using pure-VEX AVX2.
func CommonPrefixBytes(a, b []byte) int {
	if !hasAVX2 {
		return commonPrefixSWAR(a, b)
	}
	n := min(len(a), len(b))
	i := 0
	for i+64 <= n {
		a0 := archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Pointer(&a[i])))
		b0 := archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Pointer(&b[i])))
		m0 := a0.Equal(b0).ToBits()
		if m0 != 0xFFFFFFFF {
			return i + bits.TrailingZeros32(^m0)
		}
		a1 := archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Pointer(&a[i+32])))
		b1 := archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Pointer(&b[i+32])))
		m1 := a1.Equal(b1).ToBits()
		if m1 != 0xFFFFFFFF {
			return i + 32 + bits.TrailingZeros32(^m1)
		}
		i += 64
	}
	return commonPrefixTail(a, b, i, n)
}

// CommonSuffixBytes returns the number of trailing identical bytes between a and b using pure-VEX AVX2.
func CommonSuffixBytes(a, b []byte) int {
	if !hasAVX2 {
		return commonSuffixSWAR(a, b)
	}
	n := min(len(a), len(b))
	i := 0
	for i+64 <= n {
		ea := len(a) - i
		eb := len(b) - i
		aHi := archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Pointer(&a[ea-32])))
		bHi := archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Pointer(&b[eb-32])))
		mHi := aHi.Equal(bHi).ToBits()
		if mHi != 0xFFFFFFFF {
			return i + bits.LeadingZeros32(^mHi)
		}
		aLo := archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Pointer(&a[ea-64])))
		bLo := archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Pointer(&b[eb-64])))
		mLo := aLo.Equal(bLo).ToBits()
		if mLo != 0xFFFFFFFF {
			return i + 32 + bits.LeadingZeros32(^mLo)
		}
		i += 64
	}
	return commonSuffixTail(a, b, i, n)
}

// HasMultilineLexemes reports in a single vectorized pass whether b contains any multiline
// string, block-comment, or conflict-marker opener ('`', "/*", `"""`, `”'`, or "<<<<<<< ").
func HasMultilineLexemes(b []byte) bool {
	if !hasAVX2 || len(b) < 66 {
		return hasMultilineLexemesGeneric(b)
	}
	n := len(b)
	vBT := archsimd.BroadcastUint8x32('`')
	vSlash := archsimd.BroadcastUint8x32('/')
	vStar := archsimd.BroadcastUint8x32('*')
	vDQ := archsimd.BroadcastUint8x32('"')
	vSQ := archsimd.BroadcastUint8x32('\'')
	vLT := archsimd.BroadcastUint8x32('<')

	check32 := func(off int) uint32 {
		v0 := archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Pointer(&b[off])))
		v1 := archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Pointer(&b[off+1])))
		v2 := archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Pointer(&b[off+2])))
		m := v0.Equal(vBT).
			Or(v0.Equal(vSlash).And(v1.Equal(vStar))).
			Or(v0.Equal(vDQ).And(v1.Equal(vDQ)).And(v2.Equal(vDQ))).
			Or(v0.Equal(vSQ).And(v1.Equal(vSQ)).And(v2.Equal(vSQ))).
			Or(v0.Equal(vLT).And(v1.Equal(vLT)).And(v2.Equal(vLT)))
		return m.ToBits()
	}

	i := 0
	for i+66 <= n {
		if (check32(i) | check32(i+32)) != 0 {
			if hasMultilineLexemesGeneric(b[i:min(n, i+71)]) {
				return true
			}
		}
		i += 64
	}
	return hasMultilineLexemesGeneric(b[i:])
}
