//go:build go1.27 && goexperiment.simd && amd64

package simd

import (
	"simd/archsimd"
	"unsafe"
)

var hasAVX2 = archsimd.X86.AVX2()

func SIMDEnabled() bool { return hasAVX2 }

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
