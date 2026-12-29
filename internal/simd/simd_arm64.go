//go:build go1.27 && goexperiment.simd && arm64

package simd

import (
	"simd/archsimd"
	"unsafe"
)

func SIMDEnabled() bool { return true }

var bitWeights16 = [16]uint8{
	1 << 0, 1 << 1, 1 << 2, 1 << 3, 1 << 4, 1 << 5, 1 << 6, 1 << 7,
	1 << 0, 1 << 1, 1 << 2, 1 << 3, 1 << 4, 1 << 5, 1 << 6, 1 << 7,
}

func movemask16NEON(m archsimd.Mask8x16, weights archsimd.Uint8x16) uint16 {
	w := weights.Masked(m)
	zipped := w.InterleaveLo(w.HiToLo())
	return zipped.ReshapeToUint16s().ReduceSum()
}

// ClassifyBlock64 extracts newline and brace lane bitmasks across 64 bytes using ARM64 NEON.
func ClassifyBlock64(p *[64]byte) LineBlockMasks {
	weights := archsimd.LoadUint8x16Array(&bitWeights16)
	vNL := archsimd.BroadcastUint8x16('\n')
	vLB := archsimd.BroadcastUint8x16('{')
	vRB := archsimd.BroadcastUint8x16('}')

	var m LineBlockMasks
	for k := range 4 {
		arr := (*[16]uint8)(unsafe.Pointer(&p[k*16]))
		v := archsimd.LoadUint8x16Array(arr)
		sh := uint(k * 16)
		m.Newlines |= uint64(movemask16NEON(v.Equal(vNL), weights)) << sh
		m.Braces |= uint64(movemask16NEON(v.Equal(vLB).Or(v.Equal(vRB)), weights)) << sh
	}
	return m
}
