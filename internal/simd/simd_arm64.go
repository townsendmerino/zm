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

// NewlineMask64 extracts a 64-bit '\n' lane bitmask across 64 bytes using pairwise NEON UZP1/UZP2 reduction and a single UMOV.
func NewlineMask64(p *[64]byte) uint64 {
	weights := archsimd.LoadUint8x16Array(&bitWeights16)
	vNL := archsimd.BroadcastUint8x16('\n')

	v0 := archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&p[0])))
	v1 := archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&p[16])))
	v2 := archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&p[32])))
	v3 := archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&p[48])))

	b0 := weights.Masked(v0.Equal(vNL))
	b1 := weights.Masked(v1.Equal(vNL))
	b2 := weights.Masked(v2.Equal(vNL))
	b3 := weights.Masked(v3.Equal(vNL))

	p01 := b0.ConcatEven(b1).Add(b0.ConcatOdd(b1))
	p23 := b2.ConcatEven(b3).Add(b2.ConcatOdd(b3))
	q := p01.ConcatEven(p23).Add(p01.ConcatOdd(p23))
	r := q.ConcatEven(q).Add(q.ConcatOdd(q))
	return r.ReshapeToUint64s().GetElem(0)
}

// ClassifyBlock64 extracts newline and brace lane bitmasks across 64 bytes using pairwise ARM64 NEON reduction.
func ClassifyBlock64(p *[64]byte) LineBlockMasks {
	weights := archsimd.LoadUint8x16Array(&bitWeights16)
	vNL := archsimd.BroadcastUint8x16('\n')
	vLB := archsimd.BroadcastUint8x16('{')
	vRB := archsimd.BroadcastUint8x16('}')

	v0 := archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&p[0])))
	v1 := archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&p[16])))
	v2 := archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&p[32])))
	v3 := archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&p[48])))

	n0 := weights.Masked(v0.Equal(vNL))
	n1 := weights.Masked(v1.Equal(vNL))
	n2 := weights.Masked(v2.Equal(vNL))
	n3 := weights.Masked(v3.Equal(vNL))
	np01 := n0.ConcatEven(n1).Add(n0.ConcatOdd(n1))
	np23 := n2.ConcatEven(n3).Add(n2.ConcatOdd(n3))
	nq := np01.ConcatEven(np23).Add(np01.ConcatOdd(np23))

	b0 := weights.Masked(v0.Equal(vLB).Or(v0.Equal(vRB)))
	b1 := weights.Masked(v1.Equal(vLB).Or(v1.Equal(vRB)))
	b2 := weights.Masked(v2.Equal(vLB).Or(v2.Equal(vRB)))
	b3 := weights.Masked(v3.Equal(vLB).Or(v3.Equal(vRB)))
	bp01 := b0.ConcatEven(b1).Add(b0.ConcatOdd(b1))
	bp23 := b2.ConcatEven(b3).Add(b2.ConcatOdd(b3))
	bq := bp01.ConcatEven(bp23).Add(bp01.ConcatOdd(bp23))

	packed := nq.ConcatEven(bq).Add(nq.ConcatOdd(bq)).ReshapeToUint64s()
	return LineBlockMasks{
		Newlines: packed.GetElem(0),
		Braces:   packed.GetElem(1),
	}
}

// CommonPrefixBytes returns the number of leading identical bytes between a and b using register-only ARM64 NEON.
func CommonPrefixBytes(a, b []byte) int {
	n := min(len(a), len(b))
	i := 0
	for i+64 <= n {
		x0 := archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&a[i]))).Xor(
			archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&b[i]))))
		x1 := archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&a[i+16]))).Xor(
			archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&b[i+16]))))
		x2 := archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&a[i+32]))).Xor(
			archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&b[i+32]))))
		x3 := archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&a[i+48]))).Xor(
			archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&b[i+48]))))
		u := x0.Or(x1).Or(x2.Or(x3)).ReshapeToUint64s()
		if (u.GetElem(0) | u.GetElem(1)) != 0 {
			break
		}
		i += 64
	}
	return commonPrefixTail(a, b, i, n)
}

// CommonSuffixBytes returns the number of trailing identical bytes between a and b using register-only ARM64 NEON.
func CommonSuffixBytes(a, b []byte) int {
	n := min(len(a), len(b))
	i := 0
	for i+64 <= n {
		ea := len(a) - i
		eb := len(b) - i
		x0 := archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&a[ea-64]))).Xor(
			archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&b[eb-64]))))
		x1 := archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&a[ea-48]))).Xor(
			archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&b[eb-48]))))
		x2 := archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&a[ea-32]))).Xor(
			archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&b[eb-32]))))
		x3 := archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&a[ea-16]))).Xor(
			archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&b[eb-16]))))
		u := x0.Or(x1).Or(x2.Or(x3)).ReshapeToUint64s()
		if (u.GetElem(0) | u.GetElem(1)) != 0 {
			break
		}
		i += 64
	}
	return commonSuffixTail(a, b, i, n)
}

// HasMultilineLexemes reports in a single vectorized pass whether b contains any multiline
// string, block-comment, or conflict-marker opener ('`', "/*", `"""`, `”'`, or "<<<<<<< ").
func HasMultilineLexemes(b []byte) bool {
	n := len(b)
	if n == 0 {
		return false
	}
	vOnes := archsimd.BroadcastUint8x16(0xFF)
	vBT := archsimd.BroadcastUint8x16('`')
	vSlash := archsimd.BroadcastUint8x16('/')
	vStar := archsimd.BroadcastUint8x16('*')
	vDQ := archsimd.BroadcastUint8x16('"')
	vSQ := archsimd.BroadcastUint8x16('\'')
	vLT := archsimd.BroadcastUint8x16('<')

	check16 := func(off int) archsimd.Mask8x16 {
		v0 := archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&b[off])))
		v1 := archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&b[off+1])))
		v2 := archsimd.LoadUint8x16Array((*[16]uint8)(unsafe.Pointer(&b[off+2])))
		return v0.Equal(vBT).
			Or(v0.Equal(vSlash).And(v1.Equal(vStar))).
			Or(v0.Equal(vDQ).And(v1.Equal(vDQ)).And(v2.Equal(vDQ))).
			Or(v0.Equal(vSQ).And(v1.Equal(vSQ)).And(v2.Equal(vSQ))).
			Or(v0.Equal(vLT).And(v1.Equal(vLT)).And(v2.Equal(vLT)))
	}

	i := 0
	for i+66 <= n {
		m01 := check16(i).Or(check16(i + 16))
		m23 := check16(i + 32).Or(check16(i + 48))
		u := vOnes.Masked(m01.Or(m23)).ReshapeToUint64s()
		if (u.GetElem(0) | u.GetElem(1)) != 0 {
			if hasMultilineLexemesGeneric(b[i:min(n, i+71)]) {
				return true
			}
		}
		i += 64
	}
	return hasMultilineLexemesGeneric(b[i:])
}
