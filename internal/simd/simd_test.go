package simd

import (
	"bytes"
	"math/rand/v2"
	"testing"
)

func TestSIMDMatchesSWARAndAffix(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 99))
	chars := []byte{'\n', '{', '}', 'a', ' ', '\t', 0, 0x7C, 0x7E, 0x09, 0x0B, 0xFF}

	for lane := range 64 {
		for _, ch := range chars {
			var blk [64]byte
			for i := range blk {
				blk[i] = 'x'
			}
			blk[lane] = ch
			if got, want := ClassifyBlock64(&blk), classifySWAR64(&blk); got != want {
				t.Fatalf("lane=%d ch=%x: SIMD=%+v != SWAR=%+v", lane, ch, got, want)
			}
		}
	}

	for iter := range 2000 {
		var blk [64]byte
		for i := range blk {
			blk[i] = chars[rng.IntN(len(chars))]
		}
		if got, want := ClassifyBlock64(&blk), classifySWAR64(&blk); got != want {
			t.Fatalf("iter=%d: SIMD=%+v != SWAR=%+v", iter, got, want)
		}
	}

	// CommonPrefixBytes & CommonSuffixBytes across 64-byte boundaries:
	a := bytes.Repeat([]byte("0123456789abcdef"), 15) // 240 bytes
	b := bytes.Clone(a)
	b[133] = 'X'
	if p := CommonPrefixBytes(a, b); p != 133 {
		t.Fatalf("CommonPrefixBytes = %d, want 133", p)
	}
	if s := CommonSuffixBytes(a, b); s != 240-134 {
		t.Fatalf("CommonSuffixBytes = %d, want %d", s, 240-134)
	}
}

func FuzzSIMDLineClassifier(f *testing.F) {
	f.Add(make([]byte, 64))
	f.Add([]byte("func foo() {\n\tif x {\n\t\treturn 1\n\t}\n}\n0123456789abcdef0123456789abcdef"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) < 64 {
			return
		}
		blk := (*[64]byte)(data[:64])
		if ClassifyBlock64(blk) != classifySWAR64(blk) {
			t.Fatal("SIMD != SWAR")
		}
	})
}
