// Package simd provides 64-byte vectorized line/delimiter scanning, common-affix stripping,
// and fast 64-bit hashing for source diffing and 3-way merging.
package simd

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"math/bits"
)

var processSeed = func() uint64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		return binary.LittleEndian.Uint64(b[:]) | 1
	}
	return 0xa0761d6478bd642f
}()

// LineBlockMasks holds 64-bit lane bitmasks for newline and structural brace characters in a 64-byte block.
type LineBlockMasks struct {
	Newlines uint64 // '\n' (0x0A)
	Braces   uint64 // '{' (0x7B) or '}' (0x7D)
}

// ClassifyTail classifies a tail slice shorter than 64 bytes.
func ClassifyTail(b []byte) LineBlockMasks {
	if len(b) > 64 {
		b = b[:64]
	}
	var m LineBlockMasks
	for i, c := range b {
		bit := uint64(1) << uint(i)
		if c == '\n' {
			m.Newlines |= bit
		} else if c == '{' || c == '}' {
			m.Braces |= bit
		}
	}
	return m
}

// NewlineMaskTail returns a 64-bit lane bitmask of '\n' bytes in b (len(b) <= 64).
func NewlineMaskTail(b []byte) uint64 {
	if len(b) > 64 {
		b = b[:64]
	}
	const nl = 0x0A0A0A0A0A0A0A0A
	var mask uint64
	i := 0
	for i+8 <= len(b) {
		w := binary.LittleEndian.Uint64(b[i:])
		mask |= uint64(swarEqMask8(w, nl)) << uint(i)
		i += 8
	}
	for ; i < len(b); i++ {
		if b[i] == '\n' {
			mask |= uint64(1) << uint(i)
		}
	}
	return mask
}

func newlineMaskSWAR64(p *[64]byte) uint64 {
	const nl = 0x0A0A0A0A0A0A0A0A
	w0 := binary.LittleEndian.Uint64(p[0:8])
	w1 := binary.LittleEndian.Uint64(p[8:16])
	w2 := binary.LittleEndian.Uint64(p[16:24])
	w3 := binary.LittleEndian.Uint64(p[24:32])
	w4 := binary.LittleEndian.Uint64(p[32:40])
	w5 := binary.LittleEndian.Uint64(p[40:48])
	w6 := binary.LittleEndian.Uint64(p[48:56])
	w7 := binary.LittleEndian.Uint64(p[56:64])
	return uint64(swarEqMask8(w0, nl)) |
		(uint64(swarEqMask8(w1, nl)) << 8) |
		(uint64(swarEqMask8(w2, nl)) << 16) |
		(uint64(swarEqMask8(w3, nl)) << 24) |
		(uint64(swarEqMask8(w4, nl)) << 32) |
		(uint64(swarEqMask8(w5, nl)) << 40) |
		(uint64(swarEqMask8(w6, nl)) << 48) |
		(uint64(swarEqMask8(w7, nl)) << 56)
}

func classifySWAR64(p *[64]byte) LineBlockMasks {
	var m LineBlockMasks
	for blk := range 8 {
		w := binary.LittleEndian.Uint64(p[blk*8:])
		sh := uint(blk * 8)
		m.Newlines |= uint64(swarEqMask8(w, 0x0A0A0A0A0A0A0A0A)) << sh
		m.Braces |= uint64(swarEqMask8(w, 0x7B7B7B7B7B7B7B7B)|swarEqMask8(w, 0x7D7D7D7D7D7D7D7D)) << sh
	}
	return m
}

func swarEqMask8(w, broadcast uint64) uint8 {
	x := w ^ broadcast
	nz7 := ((x & 0x7F7F7F7F7F7F7F7F) + 0x7F7F7F7F7F7F7F7F) | x
	hi := ^nz7 & 0x8080808080808080
	return uint8((hi * 0x0002040810204081) >> 56)
}

func commonPrefixSWAR(a, b []byte) int {
	n := min(len(a), len(b))
	i := 0
	for i+64 <= n {
		d0 := binary.LittleEndian.Uint64(a[i:]) ^ binary.LittleEndian.Uint64(b[i:])
		d1 := binary.LittleEndian.Uint64(a[i+8:]) ^ binary.LittleEndian.Uint64(b[i+8:])
		d2 := binary.LittleEndian.Uint64(a[i+16:]) ^ binary.LittleEndian.Uint64(b[i+16:])
		d3 := binary.LittleEndian.Uint64(a[i+24:]) ^ binary.LittleEndian.Uint64(b[i+24:])
		d4 := binary.LittleEndian.Uint64(a[i+32:]) ^ binary.LittleEndian.Uint64(b[i+32:])
		d5 := binary.LittleEndian.Uint64(a[i+40:]) ^ binary.LittleEndian.Uint64(b[i+40:])
		d6 := binary.LittleEndian.Uint64(a[i+48:]) ^ binary.LittleEndian.Uint64(b[i+48:])
		d7 := binary.LittleEndian.Uint64(a[i+56:]) ^ binary.LittleEndian.Uint64(b[i+56:])
		if (d0 | d1 | d2 | d3 | d4 | d5 | d6 | d7) == 0 {
			i += 64
			continue
		}
		if d0 != 0 {
			return i + (bits.TrailingZeros64(d0) >> 3)
		}
		if d1 != 0 {
			return i + 8 + (bits.TrailingZeros64(d1) >> 3)
		}
		if d2 != 0 {
			return i + 16 + (bits.TrailingZeros64(d2) >> 3)
		}
		if d3 != 0 {
			return i + 24 + (bits.TrailingZeros64(d3) >> 3)
		}
		if d4 != 0 {
			return i + 32 + (bits.TrailingZeros64(d4) >> 3)
		}
		if d5 != 0 {
			return i + 40 + (bits.TrailingZeros64(d5) >> 3)
		}
		if d6 != 0 {
			return i + 48 + (bits.TrailingZeros64(d6) >> 3)
		}
		return i + 56 + (bits.TrailingZeros64(d7) >> 3)
	}
	return commonPrefixTail(a, b, i, n)
}

func commonPrefixTail(a, b []byte, i, n int) int {
	for i+8 <= n {
		d := binary.LittleEndian.Uint64(a[i:]) ^ binary.LittleEndian.Uint64(b[i:])
		if d != 0 {
			return i + (bits.TrailingZeros64(d) >> 3)
		}
		i += 8
	}
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

func commonSuffixSWAR(a, b []byte) int {
	n := min(len(a), len(b))
	i := 0
	for i+64 <= n {
		ea := len(a) - i
		eb := len(b) - i
		d7 := binary.LittleEndian.Uint64(a[ea-8:]) ^ binary.LittleEndian.Uint64(b[eb-8:])
		d6 := binary.LittleEndian.Uint64(a[ea-16:]) ^ binary.LittleEndian.Uint64(b[eb-16:])
		d5 := binary.LittleEndian.Uint64(a[ea-24:]) ^ binary.LittleEndian.Uint64(b[eb-24:])
		d4 := binary.LittleEndian.Uint64(a[ea-32:]) ^ binary.LittleEndian.Uint64(b[eb-32:])
		d3 := binary.LittleEndian.Uint64(a[ea-40:]) ^ binary.LittleEndian.Uint64(b[eb-40:])
		d2 := binary.LittleEndian.Uint64(a[ea-48:]) ^ binary.LittleEndian.Uint64(b[eb-48:])
		d1 := binary.LittleEndian.Uint64(a[ea-56:]) ^ binary.LittleEndian.Uint64(b[eb-56:])
		d0 := binary.LittleEndian.Uint64(a[ea-64:]) ^ binary.LittleEndian.Uint64(b[eb-64:])
		if (d0 | d1 | d2 | d3 | d4 | d5 | d6 | d7) == 0 {
			i += 64
			continue
		}
		if d7 != 0 {
			return i + (bits.LeadingZeros64(d7) >> 3)
		}
		if d6 != 0 {
			return i + 8 + (bits.LeadingZeros64(d6) >> 3)
		}
		if d5 != 0 {
			return i + 16 + (bits.LeadingZeros64(d5) >> 3)
		}
		if d4 != 0 {
			return i + 24 + (bits.LeadingZeros64(d4) >> 3)
		}
		if d3 != 0 {
			return i + 32 + (bits.LeadingZeros64(d3) >> 3)
		}
		if d2 != 0 {
			return i + 40 + (bits.LeadingZeros64(d2) >> 3)
		}
		if d1 != 0 {
			return i + 48 + (bits.LeadingZeros64(d1) >> 3)
		}
		return i + 56 + (bits.LeadingZeros64(d0) >> 3)
	}
	return commonSuffixTail(a, b, i, n)
}

func commonSuffixTail(a, b []byte, i, n int) int {
	for i+8 <= n {
		d := binary.LittleEndian.Uint64(a[len(a)-i-8:]) ^ binary.LittleEndian.Uint64(b[len(b)-i-8:])
		if d != 0 {
			return i + (bits.LeadingZeros64(d) >> 3)
		}
		i += 8
	}
	for i < n && a[len(a)-1-i] == b[len(b)-1-i] {
		i++
	}
	return i
}

func wymix(a, b uint64) uint64 {
	hi, lo := bits.Mul64(a, b)
	return hi ^ lo
}

// HashBytes64 computes a fast per-process seeded 64-bit hash over b using overlapping 64-bit reads and 128-bit wymix multiplication.
func HashBytes64(b []byte) uint64 {
	return hashBytes64Seed(b, processSeed)
}

// HashBytes64Fixed computes a deterministic 64-bit hash over b (process-independent, for reproducible MinHash signatures).
func HashBytes64Fixed(b []byte) uint64 {
	return hashBytes64Seed(b, 0xa0761d6478bd642f)
}

func hashBytes64Seed(b []byte, seed uint64) uint64 {
	const (
		wy1 = 0xe7037ed1a0b428db
		wy2 = 0x8ebc6af09c88c6e3
		wy3 = 0x589965cc75374cc3
	)
	n := len(b)
	var a, c uint64
	if n <= 16 {
		if n >= 4 {
			if n >= 8 {
				a = binary.LittleEndian.Uint64(b)
				c = binary.LittleEndian.Uint64(b[n-8:])
			} else {
				a = (uint64(binary.LittleEndian.Uint32(b)) << 32) | uint64(binary.LittleEndian.Uint32(b[n-4:]))
			}
		} else if n > 0 {
			a = (uint64(b[0]) << 16) | (uint64(b[n>>1]) << 8) | uint64(b[n-1])
		}
		return wymix(wy1^uint64(n), wymix(a^wy1, c^seed))
	}

	p := b
	rem := n
	if rem > 48 {
		s1, s2 := seed, seed
		for rem > 48 {
			seed = wymix(binary.LittleEndian.Uint64(p)^wy1, binary.LittleEndian.Uint64(p[8:])^seed)
			s1 = wymix(binary.LittleEndian.Uint64(p[16:])^wy2, binary.LittleEndian.Uint64(p[24:])^s1)
			s2 = wymix(binary.LittleEndian.Uint64(p[32:])^wy3, binary.LittleEndian.Uint64(p[40:])^s2)
			p = p[48:]
			rem -= 48
		}
		seed ^= s1 ^ s2
	}
	for rem > 16 {
		seed = wymix(binary.LittleEndian.Uint64(p)^wy1, binary.LittleEndian.Uint64(p[8:])^seed)
		p = p[16:]
		rem -= 16
	}
	a = binary.LittleEndian.Uint64(b[n-16:])
	c = binary.LittleEndian.Uint64(b[n-8:])
	return wymix(wy1^uint64(n), wymix(a^wy1, c^seed))
}

func hasMultilineLexemesGeneric(b []byte) bool {
	return bytes.IndexByte(b, '`') >= 0 ||
		bytes.Contains(b, []byte("/*")) ||
		bytes.Contains(b, []byte(`"""`)) ||
		bytes.Contains(b, []byte(`'''`)) ||
		bytes.Contains(b, []byte("<<<<<<< "))
}
