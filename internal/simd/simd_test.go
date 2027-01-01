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
			want := classifySWAR64(&blk)
			if got := ClassifyBlock64(&blk); got != want {
				t.Fatalf("lane=%d ch=%x: SIMD=%+v != SWAR=%+v", lane, ch, got, want)
			}
			if nl := NewlineMask64(&blk); nl != want.Newlines {
				t.Fatalf("lane=%d ch=%x: NewlineMask64=%016x != %016x", lane, ch, nl, want.Newlines)
			}
		}
	}

	for iter := range 2000 {
		var blk [64]byte
		for i := range blk {
			blk[i] = chars[rng.IntN(len(chars))]
		}
		want := classifySWAR64(&blk)
		if got := ClassifyBlock64(&blk); got != want {
			t.Fatalf("iter=%d: SIMD=%+v != SWAR=%+v", iter, got, want)
		}
		if nl := NewlineMask64(&blk); nl != want.Newlines {
			t.Fatalf("iter=%d: NewlineMask64=%016x != %016x", iter, nl, want.Newlines)
		}
		tailLen := iter % 64
		if gotTail, wantTail := NewlineMaskTail(blk[:tailLen]), ClassifyTail(blk[:tailLen]).Newlines; gotTail != wantTail {
			t.Fatalf("tailLen=%d: NewlineMaskTail=%016x != %016x", tailLen, gotTail, wantTail)
		}
	}

	// Exhaustive CommonPrefixBytes & CommonSuffixBytes across all byte positions 0..240:
	a := bytes.Repeat([]byte("0123456789abcdef"), 15) // 240 bytes
	if p := CommonPrefixBytes(a, a); p != len(a) {
		t.Fatalf("identical CommonPrefixBytes = %d, want %d", p, len(a))
	}
	if s := CommonSuffixBytes(a, a); s != len(a) {
		t.Fatalf("identical CommonSuffixBytes = %d, want %d", s, len(a))
	}
	for pos := range len(a) {
		b := bytes.Clone(a)
		b[pos] ^= 0x01
		if p := CommonPrefixBytes(a, b); p != pos {
			t.Fatalf("pos=%d: CommonPrefixBytes = %d, want %d", pos, p, pos)
		}
		if p := commonPrefixSWAR(a, b); p != pos {
			t.Fatalf("pos=%d: commonPrefixSWAR = %d, want %d", pos, p, pos)
		}
		wantSuff := len(a) - 1 - pos
		if s := CommonSuffixBytes(a, b); s != wantSuff {
			t.Fatalf("pos=%d: CommonSuffixBytes = %d, want %d", pos, s, wantSuff)
		}
		if s := commonSuffixSWAR(a, b); s != wantSuff {
			t.Fatalf("pos=%d: commonSuffixSWAR = %d, want %d", pos, s, wantSuff)
		}
	}

	// HashBytes64 avalanche / single-bit sensitivity across all lengths 0..160:
	seen := make(map[uint64]int, 161)
	buf := make([]byte, 160)
	for i := range buf {
		buf[i] = byte(i*31 + 7)
	}
	for n := 0; n <= len(buf); n++ {
		h := HashBytes64(buf[:n])
		if prev, dup := seen[h]; dup {
			t.Fatalf("HashBytes64 collision between len %d and %d", prev, n)
		}
		seen[h] = n
		for pos := range n {
			mut := bytes.Clone(buf[:n])
			mut[pos] ^= 0x01
			if HashBytes64(mut) == h {
				t.Fatalf("HashBytes64 insensitive to bit flip at len=%d pos=%d", n, pos)
			}
		}
	}
}

func FuzzSIMDLineClassifier(f *testing.F) {
	f.Add(make([]byte, 64))
	f.Add([]byte("func foo() {\n\tif x {\n\t\treturn 1\n\t}\n}\n0123456789abcdef0123456789abcdef"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) < 64 {
			if NewlineMaskTail(data) != ClassifyTail(data).Newlines {
				t.Fatal("NewlineMaskTail != ClassifyTail")
			}
			return
		}
		blk := (*[64]byte)(data[:64])
		swar := classifySWAR64(blk)
		if ClassifyBlock64(blk) != swar {
			t.Fatal("ClassifyBlock64 != classifySWAR64")
		}
		if NewlineMask64(blk) != swar.Newlines {
			t.Fatal("NewlineMask64 != swar.Newlines")
		}
	})
}

func TestHasMultilineLexemes(t *testing.T) {
	clean := bytes.Repeat([]byte("// comment\nfunc Foo(s string) bool { return s == \"\" && 1 << 2 == 4 }\n"), 8)
	if HasMultilineLexemes(clean) {
		t.Fatal("expected false on clean source with //, \"\", and <<")
	}
	for _, tok := range []string{"`", "/*", `"""`, `'''`, "<<<<<<< "} {
		for pos := 0; pos <= len(clean)-len(tok); pos++ {
			buf := bytes.Clone(clean)
			copy(buf[pos:], tok)
			if !HasMultilineLexemes(buf) {
				t.Fatalf("missed token %q at offset %d (len=%d)", tok, pos, len(buf))
			}
		}
	}
}
