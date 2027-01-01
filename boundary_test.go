package zm

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func makeSizedTextBuffer(sz int) []byte {
	b := make([]byte, sz)
	for i := range b {
		if i%64 == 63 {
			b[i] = '\n'
		} else {
			b[i] = byte('a' + (i % 26))
		}
	}
	return b
}

func TestCompareOrLoadLargePairBoundaries(t *testing.T) {
	tmp := t.TempDir()
	chunks := new([2][dirStreamChunkSize]byte)

	sizes := []int{
		(64 << 10) - 1, // 65535
		64 << 10,       // 65536
		(64 << 10) + 1, // 65537
		128 << 10,      // 131072
	}

	for _, sz := range sizes {
		base := makeSizedTextBuffer(sz)
		pA := filepath.Join(tmp, fmt.Sprintf("a_%d.txt", sz))
		pB := filepath.Join(tmp, fmt.Sprintf("b_%d.txt", sz))
		if err := os.WriteFile(pA, base, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(pB, base, 0o644); err != nil {
			t.Fatal(err)
		}

		// 1. Identical pair must return equal=true with nil buffers:
		ob, nb, eq, err := compareOrLoadLargePair(pA, pB, int64(sz), chunks)
		if err != nil || !eq || ob != nil || nb != nil {
			t.Fatalf("sz=%d identical: eq=%v err=%v", sz, eq, err)
		}

		// 2. Single-byte mismatch at byte 0, 65535, 65536 (when < sz), and sz-1:
		offsets := []int{0, 65534, sz - 1}
		if sz > 65535 {
			offsets = append(offsets, 65535)
		}
		if sz > 65536 {
			offsets = append(offsets, 65536)
		}
		for _, off := range offsets {
			mod := bytes.Clone(base)
			if mod[off] == 'z' {
				mod[off] = 'y'
			} else {
				mod[off] = 'z'
			}
			if err := os.WriteFile(pB, mod, 0o644); err != nil {
				t.Fatal(err)
			}
			ob, nb, eq, err := compareOrLoadLargePair(pA, pB, int64(sz), chunks)
			if err != nil || eq {
				t.Fatalf("sz=%d off=%d: expected mismatch, got eq=%v err=%v", sz, off, eq, err)
			}
			if !bytes.Equal(ob, base) || !bytes.Equal(nb, mod) {
				t.Fatalf("sz=%d off=%d: materialized buffers did not match disk files (len=%d/%d)", sz, off, len(ob), len(nb))
			}
		}
	}

	// 3. End-to-end DiffDir across 64 KiB + 1 and 128 KiB files with late mismatch at 65536 and sz-1:
	dirA := filepath.Join(tmp, "dirA")
	dirB := filepath.Join(tmp, "dirB")
	_ = os.MkdirAll(dirA, 0o755)
	_ = os.MkdirAll(dirB, 0o755)
	for _, tc := range []struct {
		name string
		sz   int
		off  int
	}{
		{"straddle_64k_plus_1.txt", (64 << 10) + 1, 65536},
		{"tail_128k.txt", 128 << 10, (128 << 10) - 2},
	} {
		orig := makeSizedTextBuffer(tc.sz)
		changed := bytes.Clone(orig)
		changed[tc.off] = 'Z'
		_ = os.WriteFile(filepath.Join(dirA, tc.name), orig, 0o644)
		_ = os.WriteFile(filepath.Join(dirB, tc.name), changed, 0o644)
	}
	dres, err := DiffDir(dirA, dirB)
	if err != nil {
		t.Fatal(err)
	}
	if len(dres.Entries) != 2 {
		t.Fatalf("expected 2 modified entries in DiffDir >64KiB check, got %d", len(dres.Entries))
	}

	// 4. Concurrent file growth past WalkDir sizeHint `sz` where matched > sz (e.g. sz=70 KiB, actual=180 KiB, mismatch at 150 KiB):
	// Previously panicked on `ob[:int(matched)]` when int(matched) > int(sz)!
	staleSz := int64(70 << 10)
	grownA := makeSizedTextBuffer(180 << 10)
	grownB := bytes.Clone(grownA)
	grownB[150<<10] = 'Q'
	pGrowA := filepath.Join(tmp, "grown_a.txt")
	pGrowB := filepath.Join(tmp, "grown_b.txt")
	if err := os.WriteFile(pGrowA, grownA, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pGrowB, grownB, 0o644); err != nil {
		t.Fatal(err)
	}
	obG, nbG, eqG, errG := compareOrLoadLargePair(pGrowA, pGrowB, staleSz, chunks)
	if errG != nil || eqG {
		t.Fatalf("concurrent growth compareOrLoadLargePair failed: eq=%v err=%v", eqG, errG)
	}
	if !bytes.Equal(obG, grownA) || !bytes.Equal(nbG, grownB) {
		t.Fatalf("concurrent growth buffers mismatch: got %d/%d, want %d/%d", len(obG), len(nbG), len(grownA), len(grownB))
	}
	if _, _, _, errLim := compareOrLoadLargePairBounded(pGrowA, pGrowB, staleSz, 200<<10, chunks); !errors.Is(errLim, ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded when grown pair (360 KiB) exceeds 200 KiB limit, got %v", errLim)
	}
}

func TestSIMD64ByteNewlineAndCRLFStraddles(t *testing.T) {
	// Place '\n' and '\r\n' across every 64-byte SIMD block boundary: 62, 63, 64, 65, 126, 127, 128, 129.
	boundaries := []int{62, 63, 64, 65, 126, 127, 128, 129}
	for _, pos := range boundaries {
		for _, crlf := range []bool{false, true} {
			total := 200
			raw := bytes.Repeat([]byte("x"), total)
			if crlf {
				raw[pos] = '\r'
				raw[pos+1] = '\n'
			} else {
				raw[pos] = '\n'
			}
			// Second newline near tail:
			if crlf {
				raw[190] = '\r'
				raw[191] = '\n'
			} else {
				raw[190] = '\n'
			}

			doc := ScanDoc(raw)
			if doc.NumLines() != 3 {
				t.Fatalf("pos=%d crlf=%v: NumLines=%d, want 3", pos, crlf, doc.NumLines())
			}
			rebuilt := append(append([]byte{}, doc.LineBytes(0)...), doc.LineBytes(1)...)
			rebuilt = append(rebuilt, doc.LineBytes(2)...)
			if !bytes.Equal(rebuilt, raw) {
				t.Fatalf("pos=%d crlf=%v: LineBytes concatenation mismatch", pos, crlf)
			}
			for li := range doc.NumLines() {
				tr := doc.LineTrimmed(li)
				if bytes.ContainsAny(tr, "\r\n") {
					t.Fatalf("pos=%d crlf=%v line=%d: LineTrimmed retained CR/LF: %q", pos, crlf, li, tr)
				}
			}

			// Verify scanDocsAffix & scanDocFromBase when edit occurs right after the straddling newline:
			modified := bytes.Clone(raw)
			modified[pos+2] = 'Y'
			od, nd, pref, suff, ok := scanDocsAffix(raw, modified, 0)
			if !ok || pref != 1 || suff != 1 {
				t.Fatalf("pos=%d crlf=%v: scanDocsAffix pref=%d suff=%d ok=%v, want pref=1 suff=1", pos, crlf, pref, suff, ok)
			}
			dr := diffAffixScannedDocs(od, nd, pref, suff, &diffConfig{contextLn: 3}, nil)
			if !dr.HasChanges() {
				t.Fatalf("pos=%d crlf=%v: expected changes", pos, crlf)
			}

			fromBase, pB, sB, binB, okB := scanDocFromBase(doc, modified, 0)
			if binB || !okB || pB != 1 || sB != 1 || !bytes.Equal(fromBase.RangeBytes(0, fromBase.NumLines()), modified) {
				t.Fatalf("pos=%d crlf=%v: scanDocFromBase mismatch", pos, crlf)
			}
		}
	}
}

func TestHistogramGenWraparoundAndCountSaturation(t *testing.T) {
	// 1. st.gen = 65534 wraparound across shrinking and regrowing st.slots slice within existing capacity:
	var st histogramState

	var bigA, bigB strings.Builder
	for i := range 120 {
		fmt.Fprintf(&bigA, "unique_line_A_%03d\n", i)
		if i == 0 || i == 119 {
			fmt.Fprintf(&bigB, "edited_line_%03d\n", i)
		} else {
			fmt.Fprintf(&bigB, "unique_line_A_%03d\n", i)
		}
	}
	docBigA := ScanDoc([]byte(bigA.String()))
	docBigB := ScanDoc([]byte(bigB.String()))

	// Populate st.slots to cap >= 121:
	_ = diffDocsHistogramAffix(docBigA, docBigB, 0, 0, &st)
	if cap(st.slots) < 120 {
		t.Fatalf("expected cap(st.slots) >= 120, got %d", cap(st.slots))
	}
	// Plant gen = 1 in upper slots [30..115] that will be outside len(st.slots) during a smaller diff:
	for i := 30; i < 115; i++ {
		st.slots[i].gen = 1
		st.slots[i].firstIdx = 999999 // toxic out-of-bounds index if stale gen ever survived wraparound!
		st.slots[i].count = 1
	}

	// Shrink len(st.slots) to ~10 while keeping cap(st.slots) >= 121, and step st.gen across 65534 -> 65535 -> 0 -> 1:
	docSmallA := ScanDoc([]byte("s1\ns2\ns3\ns4\ns5\n"))
	docSmallB := ScanDoc([]byte("s1_mod\ns2\ns3\ns4\ns5_mod\n"))
	st.gen = 65534
	for step := range 4 {
		sp := diffDocsHistogramAffix(docSmallA, docSmallB, 0, 0, &st)
		if len(sp) == 0 {
			t.Fatalf("step %d: empty spans", step)
		}
	}

	// Regrow len(st.slots) back into [30..115] without reallocating cap(st.slots):
	// If wraparound had only cleared len(st.slots) instead of cap(st.slots), toxic firstIdx=999999 would panic!
	var medA, medB strings.Builder
	for i := range 95 {
		fmt.Fprintf(&medA, "med_line_%03d\n", i)
		if i == 0 || i == 94 {
			fmt.Fprintf(&medB, "med_changed_%03d\n", i)
		} else {
			fmt.Fprintf(&medB, "med_line_%03d\n", i)
		}
	}
	spMed := diffDocsHistogramAffix(ScanDoc([]byte(medA.String())), ScanDoc([]byte(medB.String())), 0, 0, &st)
	eqLines := 0
	for _, s := range spMed {
		if s.Kind == OpEqual {
			eqLines += s.OldEnd - s.OldStart
		}
	}
	if eqLines != 93 {
		t.Fatalf("expected 93 equal lines after st.gen wraparound + regrow, got %d", eqLines)
	}

	// 2. uint16 sl.count > 65536 saturation check (70,000 identical lines must saturate at 65535, NEVER wrap to 4464!):
	const n70k = 70000
	a70k := make([]byte, 0, n70k*2+32)
	b70k := make([]byte, 0, n70k*2+32)
	a70k = append(a70k, "top_old\n"...)
	b70k = append(b70k, "top_new\n"...)
	rep := bytes.Repeat([]byte("x\n"), n70k)
	a70k = append(a70k, rep...)
	b70k = append(b70k, rep...)
	a70k = append(a70k, "bot_old\n"...)
	b70k = append(b70k, "bot_new\n"...)

	doc70A := ScanDoc(a70k)
	doc70B := ScanDoc(b70k)
	var st70 histogramState
	st70.internMiddle(doc70A, 0, doc70A.NumLines(), doc70B, 0, doc70B.NumLines())

	// In Pass 1 (freqCap = 64), "x\n" occurring 70,000 times MUST NOT wrap uint16 to (70000 % 65536 = 4464) or 0!
	// Wait: if someone had 65,537 occurrences, 65537 % 65536 == 1 <= 64 would falsely pass freqCap=64!
	// Test exact 65,537 occurrences directly:
	const nWrap = 65537
	rawWrapA := append([]byte("hA\n"), bytes.Repeat([]byte("x\n"), nWrap)...)
	rawWrapA = append(rawWrapA, "tA\n"...)
	rawWrapB := append([]byte("hB\n"), bytes.Repeat([]byte("x\n"), nWrap)...)
	rawWrapB = append(rawWrapB, "tB\n"...)
	dWA := ScanDoc(rawWrapA)
	dWB := ScanDoc(rawWrapB)
	st70.internMiddle(dWA, 1, dWA.NumLines()-1, dWB, 1, dWB.NumLines()-1)
	_, _, _, foundPass1 := st70.findHistogramAnchor(0, nWrap, 0, nWrap, maxHistogramFreq, true)
	if foundPass1 {
		t.Fatal("65,537-occurrence line wrapped uint16 count and falsely matched freqCap=64!")
	}
	idX := st70.eqA[0]
	if st70.slots[idX].count != 65535 {
		t.Fatalf("expected sl.count saturated at 65535, got %d", st70.slots[idX].count)
	}
	// Pass 2 (freqCap = 65535, requireSubstantive = false) MUST find the 65,537-line match in O(N):
	_, _, mLenPass2, foundPass2 := st70.findHistogramAnchor(0, nWrap, 0, nWrap, 65535, false)
	if !foundPass2 || mLenPass2 != nWrap {
		t.Fatalf("expected Pass 2 to anchor full %d-line repeated span, got found=%v len=%d", nWrap, foundPass2, mLenPass2)
	}

	// Full Diff on 70k repeated lines with top & bottom edits must preserve all 70,000 middle lines as OpEqual:
	res70 := Diff(a70k, b70k, WithDetectMoves(false))
	stStats := res70.Stats()
	if stStats.LinesAdded != 2 || stStats.LinesDeleted != 2 {
		t.Fatalf("70k repeated lines expected +2 -2, got +%d -%d", stStats.LinesAdded, stStats.LinesDeleted)
	}
}

func TestRenameLSHGlobalSimilarityOrdering(t *testing.T) {
	// 10 deleted files x 10 added files = 100 >= 64 pairs -> triggers renameLSH in DiffDir!
	// 00_alpha_old.go (alphabetically FIRST!) shares ~60% of lines with target_new.go,
	// while 09_zeta_old.go (alphabetically LAST!) shares ~96% of lines with target_new.go!
	// Global similarity sorting MUST pair 09_zeta_old.go -> target_new.go instead of letting 00_alpha_old.go steal it!
	for _, numPairs := range []int{2, 10} {
		t.Run(fmt.Sprintf("matrix_%dx%d", numPairs, numPairs), func(t *testing.T) {
			dirOld := t.TempDir()
			dirNew := t.TempDir()

			var shared20, tail10Zeta, tail10Alpha, tail10Target strings.Builder
			shared20.WriteString("package engine\n\nfunc CorePipeline(v int) int {\n")
			for i := range 16 {
				fmt.Fprintf(&shared20, "\tv = (v * %d) ^ %d\n", i*3+7, i*101+13)
			}
			for i := range 10 {
				fmt.Fprintf(&tail10Zeta, "\tv += zetaStep%02d(v, %d)\n", i, i*17+5)
				if i == 9 {
					fmt.Fprintf(&tail10Target, "\tv += zetaStep%02d(v, %d) // tweaked\n", i, i*17+999)
				} else {
					fmt.Fprintf(&tail10Target, "\tv += zetaStep%02d(v, %d)\n", i, i*17+5)
				}
				fmt.Fprintf(&tail10Alpha, "\tv -= alphaCompletelyDifferent%02d(v * %d)\n", i, i*53+9)
			}
			shared20Str := shared20.String()
			alphaContent := shared20Str + tail10Alpha.String() + "\treturn v\n}\n"
			zetaContent := shared20Str + tail10Zeta.String() + "\treturn v\n}\n"
			targetContent := shared20Str + tail10Target.String() + "\treturn v\n}\n"

			_ = os.WriteFile(filepath.Join(dirOld, "00_alpha_old.go"), []byte(alphaContent), 0o644)
			_ = os.WriteFile(filepath.Join(dirOld, "09_zeta_old.go"), []byte(zetaContent), 0o644)
			_ = os.WriteFile(filepath.Join(dirNew, "target_new.go"), []byte(targetContent), 0o644)

			// Populate remaining unrelated deleted & added files to reach 10x10 = 100 >= 64 pairs:
			for k := 1; k <= numPairs-2; k++ {
				var uOld, uNew strings.Builder
				fmt.Fprintf(&uOld, "package oldpkg%d\n\nfunc UnrelatedOld%d(a int) int {\n", k, k)
				fmt.Fprintf(&uNew, "package newpkg%d\n\nfunc DistinctNew%d(s string) string {\n", k, k)
				for ln := range 8 {
					fmt.Fprintf(&uOld, "\ta = a*%d + %d\n", k*19+ln+1, k*1009+ln)
					fmt.Fprintf(&uNew, "\ts = s + %q\n", fmt.Sprintf("tok_%d_%d", k*97, ln*41))
				}
				uOld.WriteString("\treturn a\n}\n")
				uNew.WriteString("\treturn s\n}\n")
				_ = os.WriteFile(filepath.Join(dirOld, fmt.Sprintf("%02d_filler_old.go", k)), []byte(uOld.String()), 0o644)
				_ = os.WriteFile(filepath.Join(dirNew, fmt.Sprintf("filler_%02d_new.go", k)), []byte(uNew.String()), 0o644)
			}
			// Extra distinct added file to bring added count to numPairs:
			_ = os.WriteFile(filepath.Join(dirNew, "zzz_unrelated_new.go"),
				[]byte("package z\n\nfunc Standalone() string {\n\tx := \"unique_standalone_1\"\n\ty := \"unique_standalone_2\"\n\treturn x + y\n}\n"), 0o644)

			dres, err := DiffDir(dirOld, dirNew)
			if err != nil {
				t.Fatal(err)
			}

			foundZeta := false
			for _, ent := range dres.Entries {
				if ent.Kind == FileRenamed && ent.NewPath == "target_new.go" {
					if ent.OldPath != "09_zeta_old.go" {
						t.Fatalf("alphabetical %s (%.2f) stole target_new.go from 09_zeta_old.go!", ent.OldPath, ent.Similarity)
					}
					if ent.Similarity < 0.90 {
						t.Fatalf("expected >= 0.90 similarity on 09_zeta_old.go, got %.2f", ent.Similarity)
					}
					foundZeta = true
				}
			}
			if !foundZeta {
				t.Fatalf("expected 09_zeta_old.go -> target_new.go rename, entries=%+v", dres.Entries)
			}
		})
	}
}

func TestPromoteToBigOffsets(t *testing.T) {
	// White-box test exercising bigOffsets promotion (>256 MiB line / >4 GiB doc path) without 4 GiB RAM allocation!
	raw := []byte("package p\n\nfunc First() int {\n\treturn 1\n}\nfunc Second() int {\n\treturn 2\n}\n")
	lines := bytes.SplitAfter(raw, []byte("\n"))
	if len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}

	b := newDocBuilder(raw, len(lines))
	pos := 0
	// Append first 2 lines using compact 32-bit start offsets:
	for i := range 2 {
		end := pos + len(lines[i])
		b.appendFull(pos, end)
		pos = end
	}
	if b.bigOffsets != nil {
		t.Fatal("expected nil bigOffsets before promotion")
	}

	// Promote to bigOffsets mid-scan, then append both computed and uncomputed lines:
	b.promoteToBig(pos)
	for i := 2; i < len(lines); i++ {
		end := pos + len(lines[i])
		if i%2 == 0 {
			b.appendFull(pos, end)
		} else {
			b.appendUncomputed(pos, end)
		}
		pos = end
	}
	doc := b.finish()

	if doc.bigOffsets == nil || doc.NumLines() != len(lines) {
		t.Fatalf("expected bigOffsets doc with %d lines, got %d", len(lines), doc.NumLines())
	}
	for i := range doc.NumLines() {
		s, e := doc.lineBounds(i)
		if doc.lineStart(i) != s || doc.lineLen(i) != e-s {
			t.Fatalf("line %d bounds mismatch", i)
		}
		if !bytes.Equal(doc.LineBytes(i), lines[i]) {
			t.Fatalf("line %d LineBytes=%q, want %q", i, doc.LineBytes(i), lines[i])
		}
	}
	if !bytes.Equal(doc.RangeBytes(0, doc.NumLines()), raw) {
		t.Fatal("RangeBytes full doc mismatch on bigOffsets")
	}

	// Populate uncomputed metadata on bigOffsets doc and verify subDoc + Histogram diff + scanDocFromBase fallback:
	doc.ensureRangeMeta(0, doc.NumLines())
	sub := doc.subDoc(2, 5)
	if sub.bigOffsets == nil || sub.NumLines() != 3 || !bytes.Equal(sub.RangeBytes(0, 3), doc.RangeBytes(2, 5)) {
		t.Fatal("subDoc on bigOffsets failed")
	}

	modRaw := bytes.Replace(raw, []byte("return 2"), []byte("return 200"), 1)
	modDoc, p, s, binMod, ok := scanDocFromBase(doc, modRaw, 0)
	if binMod || !ok || p != 0 || s != 0 || !bytes.Equal(modDoc.RangeBytes(0, modDoc.NumLines()), modRaw) {
		t.Fatal("scanDocFromBase fallback on bigOffsets baseDoc failed")
	}
	spans := diffDocsHistogram(doc, modDoc)
	if !slices.ContainsFunc(spans, func(sp LineSpan) bool { return sp.Kind == OpInsert }) {
		t.Fatalf("diffDocsHistogram on bigOffsets doc missed edit: %+v", spans)
	}
}

type failAfterWriter struct {
	limit   int
	written int
}

func (w *failAfterWriter) Write(p []byte) (int, error) {
	if w.written+len(p) > w.limit {
		return 0, errors.New("simulated EPIPE write failure")
	}
	w.written += len(p)
	return len(p), nil
}

func TestStreamWriterFlushBoundaries(t *testing.T) {
	// Exercise 32 KiB - 1, 32 KiB, 32 KiB + 1, and 130 KiB single-line writes in streamWriter & FormatUnified:
	for _, sz := range []int{(24 << 10) - 1, (32 << 10) - 1, 32 << 10, (32 << 10) + 1, 130 << 10} {
		lineOld := append(bytes.Repeat([]byte("A"), sz), '\n')
		lineNew := append(bytes.Repeat([]byte("B"), sz), '\n')
		dr := Diff(lineOld, lineNew)

		var uBuf, sBuf bytes.Buffer
		if err := dr.FormatUnified(&uBuf, "a/big.txt", "b/big.txt"); err != nil {
			t.Fatalf("sz=%d FormatUnified: %v", sz, err)
		}
		if !bytes.Contains(uBuf.Bytes(), lineOld) || !bytes.Contains(uBuf.Bytes(), lineNew) {
			t.Fatalf("sz=%d FormatUnified truncated large line (len=%d)", sz, uBuf.Len())
		}

		if err := dr.FormatStructural(&sBuf, "a/big.txt", "b/big.txt"); err != nil {
			t.Fatalf("sz=%d FormatStructural: %v", sz, err)
		}
		if sBuf.Len() < sz*2 {
			t.Fatalf("sz=%d FormatStructural output unexpectedly short (%d)", sz, sBuf.Len())
		}

		// Verify mid-stream EPIPE error propagation across flush threshold:
		fw := &failAfterWriter{limit: 1024}
		if err := dr.FormatUnified(fw, "a/big.txt", "b/big.txt"); err == nil {
			t.Fatalf("sz=%d expected FormatUnified to propagate writer error", sz)
		}
	}
}

func TestDeclTableFastForwardEquivalence(t *testing.T) {
	base, _, ref40, theirsInPlace := build40kCorpus()
	baseDoc, ok := scanDocWithLimit(base, 0)
	if !ok {
		t.Fatal("scan base")
	}
	oursDoc, prefO, suffO, _, ok := scanDocFromBase(baseDoc, ref40, 0)
	if !ok {
		t.Fatal("scan ours")
	}
	var st histogramState
	cfg := defaultDiffConfig(nil)
	dOurs := diffAffixScannedDocs(baseDoc, oursDoc, prefO, suffO, &cfg, &st)
	origEditsO := extractBaseEdits(oursDoc, dOurs.Spans)

	gotOursTbl := oursDoc.getDeclTableFromBase(baseDoc, origEditsO)
	wantOursTbl := buildDeclTable(oursDoc.raw, oursDoc, true)
	if !slices.Equal(gotOursTbl.decls, wantOursTbl.decls) {
		t.Fatalf("fast-forwarded oursTbl mismatch: got %d decls, want %d decls", len(gotOursTbl.decls), len(wantOursTbl.decls))
	}

	res := Merge3(base, ref40, theirsInPlace)
	if res.HasConflicts || res.MovesTransported != 40 {
		t.Fatalf("unexpected Merge3 result: conflicts=%d transported=%d", res.Conflicts, res.MovesTransported)
	}

	// Also verify Python indentation-delimited fast-forward equivalence:
	var pyBase, pyOurs bytes.Buffer
	for i := range 200 {
		fmt.Fprintf(&pyBase, "# doc %d\ndef py_func_%d(x):\n    y = x + %d\n    return y\n\n", i, i, i)
		if i != 50 && i != 120 {
			fmt.Fprintf(&pyOurs, "# doc %d\ndef py_func_%d(x):\n    y = x + %d\n    return y\n\n", i, i, i)
		}
	}
	fmt.Fprintf(&pyOurs, "# doc 50\ndef py_func_50(x):\n    y = x + 5000\n    return y\n\n")
	fmt.Fprintf(&pyOurs, "# doc 120\ndef py_func_120(x):\n    y = x + 12000\n    return y\n\n")

	pyBaseDoc := ScanDoc(pyBase.Bytes())
	pyOursDoc, pyPref, pySuff, _, ok := scanDocFromBase(pyBaseDoc, pyOurs.Bytes(), 0)
	if !ok {
		t.Fatal("scan pyOurs")
	}
	dPy := diffAffixScannedDocs(pyBaseDoc, pyOursDoc, pyPref, pySuff, &cfg, &st)
	pyEdits := extractBaseEdits(pyOursDoc, dPy.Spans)
	gotPyTbl := pyOursDoc.getDeclTableFromBase(pyBaseDoc, pyEdits)
	wantPyTbl := buildDeclTable(pyOursDoc.raw, pyOursDoc, true)
	if !slices.Equal(gotPyTbl.decls, wantPyTbl.decls) {
		t.Fatalf("fast-forwarded Python declTable mismatch: got %d, want %d", len(gotPyTbl.decls), len(wantPyTbl.decls))
	}
}
