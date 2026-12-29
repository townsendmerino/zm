package zm

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"testing"
	"unsafe"

	"github.com/townsendmerino/zm/internal/simd"
)

func build40kCorpus() (base, localizedEdit, refactored40Moves, theirsInPlace []byte) {
	const numFuncs = 4000 // 4000 * 10 lines = 40,000 lines (~1.45 MiB)
	funcs := make([][]byte, numFuncs)
	totalLen := 0
	for i := range numFuncs {
		var b []byte
		b = append(b, "// HandleEndpoint"...)
		b = strconv.AppendInt(b, int64(i), 10)
		b = append(b, " processes request batch for shard "...)
		b = strconv.AppendInt(b, int64(i), 10)
		b = append(b, ".\nfunc HandleEndpoint"...)
		b = strconv.AppendInt(b, int64(i), 10)
		b = append(b, "(reqID string, limit int, offset int) (int, error) {\n\tif limit <= 0 {\n\t\tlimit = "...)
		b = strconv.AppendInt(b, int64(10+(i%97)), 10)
		b = append(b, "\n\t}\n\tacc := offset + "...)
		b = strconv.AppendInt(b, int64(i*17+3), 10)
		b = append(b, "\n\tif reqID == \"\" {\n\t\treturn 0, errEmptyReq"...)
		b = strconv.AppendInt(b, int64(i%31), 10)
		b = append(b, "\n\t}\n\treturn acc * limit, nil\n}\n\n"...)
		funcs[i] = b
		totalLen += len(b)
	}

	base = make([]byte, 0, totalLen)
	for _, fn := range funcs {
		base = append(base, fn...)
	}

	// 1. Localized 10-line edit near the middle (function #2000):
	locFuncs := slices.Clone(funcs)
	locFuncs[2000] = bytes.Replace(bytes.Clone(funcs[2000]), []byte("acc * limit"), []byte("(acc + 42) * limit"), 1)
	localizedEdit = make([]byte, 0, totalLen+16)
	for _, fn := range locFuncs {
		localizedEdit = append(localizedEdit, fn...)
	}

	// 2. 40 moved + lightly edited functions relocated from slots 100,190,...,3610 to the end:
	movedSet := make(map[int]bool, 40)
	for m := range 40 {
		movedSet[100+m*90] = true
	}
	refactored40Moves = make([]byte, 0, totalLen+1024)
	for i, fn := range funcs {
		if !movedSet[i] {
			refactored40Moves = append(refactored40Moves, fn...)
		}
	}
	for m := range 40 {
		idx := 100 + m*90
		edited := bytes.Replace(bytes.Clone(funcs[idx]), []byte("if limit <= 0 {"), []byte("if limit <= 0 || limit > 10000 {"), 1)
		refactored40Moves = append(refactored40Moves, edited...)
	}

	// 3. In-place edit on 10 of those moved functions in `theirs` (for move-aware Merge3 benchmark):
	theirsFuncs := slices.Clone(funcs)
	for m := range 10 {
		idx := 100 + m*90
		theirsFuncs[idx] = bytes.Replace(bytes.Clone(funcs[idx]), []byte("acc * limit, nil"), []byte("(acc + 1) * limit, nil"), 1)
	}
	theirsFuncs[3000] = bytes.Replace(bytes.Clone(funcs[3000]), []byte("acc * limit, nil"), []byte("(acc + 7) * limit, nil"), 1)
	theirsInPlace = make([]byte, 0, totalLen+256)
	for _, fn := range theirsFuncs {
		theirsInPlace = append(theirsInPlace, fn...)
	}

	return base, localizedEdit, refactored40Moves, theirsInPlace
}

func TestOptimizationInvariants(t *testing.T) {
	// 1. Verify 16-byte pointer-free lineInfo layout:
	if sz := unsafe.Sizeof(lineInfo{}); sz != 16 {
		t.Fatalf("sizeof(lineInfo) = %d, want 16", sz)
	}

	// 2. Verify isTopLevelDecl first-byte dispatch matches topDeclPrefixes reference loop:
	for _, p := range topDeclPrefixes {
		sample := append(bytes.Clone(p), "MySymbol() {"...)
		if !isTopLevelDecl(sample) {
			t.Fatalf("isTopLevelDecl(%q) = false, want true", sample)
		}
	}
	for _, neg := range []string{"", "x", "return nil", "for i := range n {", "if x == 1 {", "export default foo", "public void f()"} {
		want := false
		for _, p := range topDeclPrefixes {
			if bytes.HasPrefix([]byte(neg), p) {
				want = true
				break
			}
		}
		if got := isTopLevelDecl([]byte(neg)); got != want {
			t.Fatalf("isTopLevelDecl(%q) = %v, want %v", neg, got, want)
		}
	}

	// 3. Verify appendLineNonWSTokenHashes matches TokenizeLine non-WS hashes identically:
	sampleLines := []string{
		`if a == b && c != d || e <= f && g >= h { x := 1; x += 2; x -= 3; x *= 4; x /= 5 }`,
		"ptr->field => fn() << 2 >> 1 :: comment // tail /* blk */ `raw\\str` \"esc\\\"str\" 'c'",
		"func (s *Server) Handle_UTF8_αβγ(ctx context.Context) error {\n",
	}
	for _, ln := range sampleLines {
		toks := TokenizeLine([]byte(ln), nil)
		var want []uint64
		for _, tk := range toks {
			if tk.Kind != TokenWS {
				want = append(want, tk.Hash)
			}
		}
		got := appendLineNonWSTokenHashes([]byte(ln), nil)
		if !slices.Equal(got, want) {
			t.Fatalf("appendLineNonWSTokenHashes mismatch on %q:\ngot  %v\nwant %v", ln, got, want)
		}
	}

	// 4. Verify 3-zone lazy affix Diff matches full ScanDoc diff across slider & trailing-newline boundaries:
	cases := [][2]string{
		{"", ""},
		{"same\nfile\n", "same\nfile\n"},
		{"a\nb\n", "a\nb"},
		{"a\nb", "a\nb\n"},
		{"x\nb\nc\n", "yxb\nc\n"},
		{
			"package p\n\nfunc A() {\n\tx := 1\n}\n\nfunc B() {\n\ty := 2\n}\n",
			"package p\n\nfunc A() {\n\tx := 1\n}\n\n// NewDoc comment\nfunc Inserted() {\n\tz := 3\n}\n\nfunc B() {\n\ty := 2\n}\n",
		},
	}
	cfg := defaultDiffConfig(nil)
	for idx, tc := range cases {
		ob, nb := []byte(tc[0]), []byte(tc[1])
		got := Diff(ob, nb)
		want := diffScannedDocs(ScanDoc(ob), ScanDoc(nb), &cfg)
		if !slices.Equal(got.Spans, want.Spans) {
			t.Fatalf("case %d spans mismatch:\ngot  %+v\nwant %+v", idx, got.Spans, want.Spans)
		}
		if got.HasChanges() != (!bytes.Equal(ob, nb)) {
			t.Fatalf("case %d HasChanges = %v, want %v", idx, got.HasChanges(), !bytes.Equal(ob, nb))
		}
	}

	// 5. Verify large >= 8 MiB CLI mmap path for diff, create-patch, apply, and merge --git-driver:
	tmp := t.TempDir()
	zmBin := filepath.Join(tmp, "zm")
	if runtime.GOOS == "windows" {
		zmBin += ".exe"
	}
	buildCmd := exec.Command("go", "build", "-o", zmBin, "./cmd/zm")
	buildCmd.Env = append(os.Environ(), "GOWORK=off")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build cmd/zm: %v\n%s", err, out)
	}

	chunk := bytes.Repeat([]byte("func LargeBlockLine(x int) int { return x * 3 + 1 }\n"), 170_000) // ~8.84 MiB (> 8 MiB mmap threshold)
	baseBig := filepath.Join(tmp, "base.go")
	oursBig := filepath.Join(tmp, "ours.go")
	theirsBig := filepath.Join(tmp, "theirs.go")
	patchBig := filepath.Join(tmp, "big.zmp")
	appliedBig := filepath.Join(tmp, "applied.go")

	oursBytes := append([]byte("// header added by ours\n"), chunk...)
	theirsBytes := append(bytes.Clone(chunk), "// footer added by theirs\n"...)
	if err := os.WriteFile(baseBig, chunk, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oursBig, oursBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(theirsBig, theirsBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	if out, err := exec.Command(zmBin, "create-patch", baseBig, oursBig, "-o", patchBig).CombinedOutput(); err != nil {
		t.Fatalf("mmap create-patch: %v\n%s", err, out)
	}
	if out, err := exec.Command(zmBin, "apply", baseBig, patchBig, "-o", appliedBig).CombinedOutput(); err != nil {
		t.Fatalf("mmap apply: %v\n%s", err, out)
	}
	gotApplied, err := os.ReadFile(appliedBig)
	if err != nil || !bytes.Equal(gotApplied, oursBytes) {
		t.Fatalf("mmap apply output mismatch")
	}

	if out, err := exec.Command(zmBin, "merge", "--git-driver", baseBig, oursBig, theirsBig).CombinedOutput(); err != nil {
		t.Fatalf("mmap merge --git-driver: %v\n%s", err, out)
	}
	gotMerged, err := os.ReadFile(oursBig)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(gotMerged, []byte("// header added by ours\n")) || !bytes.HasSuffix(gotMerged, []byte("// footer added by theirs\n")) {
		t.Fatalf("mmap merge --git-driver missing expected header/footer")
	}
}

func BenchmarkNewlineMask64(b *testing.B) {
	src := bytes.Repeat([]byte("func sampleLine(x, y int) int {\n\treturn x*31 + y\n}\n             "), 1024) // 64 KiB
	blocks := len(src) / 64
	b.SetBytes(int64(blocks * 64))
	b.ReportAllocs()
	b.ResetTimer()
	var sink uint64
	for b.Loop() {
		for i := range blocks {
			sink += simd.NewlineMask64((*[64]byte)(src[i*64 : i*64+64]))
		}
	}
	if sink == 0 {
		b.Fatal("unexpected zero sink")
	}
}

func BenchmarkHashBytes64(b *testing.B) {
	b.Run("Line36B", func(b *testing.B) {
		line := []byte("\treturn fmt.Errorf(\"err: %w\", err)\n ")
		b.SetBytes(int64(len(line)))
		b.ReportAllocs()
		var sink uint64
		for b.Loop() {
			sink += simd.HashBytes64(line)
		}
		if sink == 0 {
			b.Fatal("zero")
		}
	})
	b.Run("Block1KiB", func(b *testing.B) {
		blk := bytes.Repeat([]byte("0123456789abcdef"), 64)
		b.SetBytes(int64(len(blk)))
		b.ReportAllocs()
		var sink uint64
		for b.Loop() {
			sink += simd.HashBytes64(blk)
		}
		if sink == 0 {
			b.Fatal("zero")
		}
	})
}

func BenchmarkDiff(b *testing.B) {
	base, locEdit, ref40, _ := build40kCorpus()

	b.Run("LocalizedEdit_40kLines", func(b *testing.B) {
		b.SetBytes(int64(len(base) + len(locEdit)))
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			res := Diff(base, locEdit)
			if !res.HasChanges() {
				b.Fatal("expected changes")
			}
		}
	})

	b.Run("Refactor40Moves_40kLines", func(b *testing.B) {
		b.SetBytes(int64(len(base) + len(ref40)))
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			res := Diff(base, ref40)
			if len(res.Moves) != 40 {
				b.Fatalf("got %d moves, want 40", len(res.Moves))
			}
		}
	})
}

func BenchmarkMerge3(b *testing.B) {
	base, locEdit, ref40, theirsInPlace := build40kCorpus()

	b.Run("ZeroMove_40kLines", func(b *testing.B) {
		b.SetBytes(int64(len(base) + len(locEdit) + len(theirsInPlace)))
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			m := Merge3(base, locEdit, theirsInPlace)
			if m.HasConflicts {
				b.Fatal("unexpected conflict")
			}
		}
	})

	b.Run("MovedAndEdited_40kLines", func(b *testing.B) {
		b.SetBytes(int64(len(base) + len(ref40) + len(theirsInPlace)))
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			m := Merge3(base, ref40, theirsInPlace)
			if m.HasConflicts || m.MovesTransported < 10 {
				b.Fatalf("conflicts=%v transported=%d", m.HasConflicts, m.MovesTransported)
			}
		}
	})
}

func BenchmarkDiffDir(b *testing.B) {
	dirA := b.TempDir()
	dirB := b.TempDir()

	var totalBytes int64
	// 48 unchanged files (~80 KiB each > 64 KiB streaming threshold):
	unchangedBody := bytes.Repeat([]byte("func UnchangedHelper(a, b int) int {\n\treturn (a + b) * 3\n}\n\n"), 1400)
	for i := range 48 {
		name := fmt.Sprintf("pkg/unchanged_%02d.go", i)
		pA := filepath.Join(dirA, name)
		pB := filepath.Join(dirB, name)
		_ = os.MkdirAll(filepath.Dir(pA), 0o755)
		_ = os.MkdirAll(filepath.Dir(pB), 0o755)
		if err := os.WriteFile(pA, unchangedBody, 0o644); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(pB, unchangedBody, 0o644); err != nil {
			b.Fatal(err)
		}
		totalBytes += int64(len(unchangedBody) * 2)
	}

	// 16 refactored files with intra-file and cross-file moved functions:
	for i := range 16 {
		var bufA, bufB bytes.Buffer
		bufA.WriteString("package pkg\n\n")
		bufB.WriteString("package pkg\n\n")
		for fn := range 12 {
			fmt.Fprintf(&bufA, "func Service%02d_Op%02d(v int) int {\n\tx := v + %d\n\ty := x * %d\n\tz := y ^ %d\n\treturn z - %d\n}\n\n",
				i, fn, i*100+fn, i*13+fn+3, i*31+fn+7, i+1)
		}
		// Move Op00 to next file (cross-file move) and reorder remaining ops:
		srcPrev := (i + 15) % 16
		fmt.Fprintf(&bufB, "func Service%02d_Op00(v int) int {\n\tx := v + %d\n\ty := x * %d\n\tz := y ^ %d\n\treturn z - %d\n}\n\n",
			srcPrev, srcPrev*100, srcPrev*13+3, srcPrev*31+7, srcPrev+1)
		for fn := 11; fn >= 1; fn-- {
			fmt.Fprintf(&bufB, "func Service%02d_Op%02d(v int) int {\n\tx := v + %d\n\ty := x * %d\n\tz := y ^ %d\n\treturn z - %d\n}\n\n",
				i, fn, i*100+fn, i*13+fn+3, i*31+fn+7, i+1)
		}
		name := fmt.Sprintf("pkg/service_%02d.go", i)
		if err := os.WriteFile(filepath.Join(dirA, name), bufA.Bytes(), 0o644); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dirB, name), bufB.Bytes(), 0o644); err != nil {
			b.Fatal(err)
		}
		totalBytes += int64(bufA.Len() + bufB.Len())
	}

	b.SetBytes(totalBytes)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		dres, err := DiffDir(dirA, dirB)
		if err != nil || len(dres.Entries) != 16 || len(dres.CrossFileMoves) < 16 {
			b.Fatalf("err=%v entries=%d xmoves=%d", err, len(dres.Entries), len(dres.CrossFileMoves))
		}
	}
}

func BenchmarkZMP1Patch(b *testing.B) {
	base, _, ref40, _ := build40kCorpus()
	patch, err := CreatePatch(base, ref40)
	if err != nil {
		b.Fatal(err)
	}

	b.Run("CreatePatch_40kLines", func(b *testing.B) {
		b.SetBytes(int64(len(base) + len(ref40)))
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			p, err := CreatePatch(base, ref40)
			if err != nil || len(p) == 0 {
				b.Fatal(err)
			}
		}
	})

	b.Run("ApplyPatch_40kLines", func(b *testing.B) {
		b.SetBytes(int64(len(ref40)))
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			out, err := ApplyPatch(base, patch)
			if err != nil || len(out) != len(ref40) {
				b.Fatal(err)
			}
		}
	})
}
