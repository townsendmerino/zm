// Package simd provides 64-byte vectorized line/delimiter scanning, common-affix stripping,
// and fast 64-bit hashing for source diffing and 3-way merging.
package simd

import "encoding/binary"

// LineBlockMasks holds 64-bit lane bitmasks for newline and structural brace characters in a 64-byte block.
type LineBlockMasks struct {
	Newlines uint64 // '\n' (0x0A)
	Braces   uint64 // '{' (0x7B) or '}' (0x7D)
}

// ClassifyTail classifies a tail slice shorter than 64 bytes.
func ClassifyTail(b []byte) LineBlockMasks {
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

// CommonPrefixBytes returns the number of leading identical bytes between a and b using 64-byte blocks.
func CommonPrefixBytes(a, b []byte) int {
	n := min(len(a), len(b))
	i := 0
	for i+64 <= n {
		if *(*[64]byte)(a[i : i+64]) == *(*[64]byte)(b[i : i+64]) {
			i += 64
			continue
		}
		break
	}
	for i+8 <= n {
		if binary.LittleEndian.Uint64(a[i:]) != binary.LittleEndian.Uint64(b[i:]) {
			break
		}
		i += 8
	}
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

// CommonSuffixBytes returns the number of trailing identical bytes between a and b using 64-byte blocks.
func CommonSuffixBytes(a, b []byte) int {
	n := min(len(a), len(b))
	i := 0
	for i+64 <= n {
		if *(*[64]byte)(a[len(a)-i-64 : len(a)-i]) == *(*[64]byte)(b[len(b)-i-64 : len(b)-i]) {
			i += 64
			continue
		}
		break
	}
	for i+8 <= n {
		if binary.LittleEndian.Uint64(a[len(a)-i-8:]) != binary.LittleEndian.Uint64(b[len(b)-i-8:]) {
			break
		}
		i += 8
	}
	for i < n && a[len(a)-1-i] == b[len(b)-1-i] {
		i++
	}
	return i
}

// HashBytes64 computes a fast deterministic 64-bit hash over b using 8-byte word mixing.
func HashBytes64(b []byte) uint64 {
	const (
		prime1 = 0x9E3779B185EBCA87
		prime2 = 0xC2B2AE3D27D4EB4F
		prime3 = 0x165667B19E3779F9
	)
	h := uint64(len(b)) * prime1
	i := 0
	for i+8 <= len(b) {
		w := binary.LittleEndian.Uint64(b[i:])
		h ^= w * prime2
		h = ((h << 31) | (h >> 33)) * prime1
		i += 8
	}
	if i+4 <= len(b) {
		w := uint64(binary.LittleEndian.Uint32(b[i:]))
		h ^= w * prime3
		h = ((h << 27) | (h >> 37)) * prime2
		i += 4
	}
	for ; i < len(b); i++ {
		h ^= uint64(b[i]) * prime3
		h = ((h << 11) | (h >> 53)) * prime1
	}
	h ^= h >> 33
	h *= prime2
	h ^= h >> 29
	return h
}
