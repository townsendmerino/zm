package zm_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/townsendmerino/zm"
)

// resolveConflictSide extracts either the "ours" (pickOurs=true) or "theirs" (pickOurs=false) resolution
// from standard 2-way Git conflict markers in merged.
func resolveConflictSide(t *testing.T, merged []byte, pickOurs bool) []byte {
	t.Helper()
	lines := bytes.SplitAfter(merged, []byte("\n"))
	if len(lines) > 0 && len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}
	var out []byte
	state := 0 // 0=normal, 1=ours, 2=theirs
	sawConflict := false
	for _, ln := range lines {
		trim := bytes.TrimRight(ln, "\r\n")
		if bytes.HasPrefix(trim, []byte("<<<<<<< ")) {
			if state != 0 {
				t.Fatalf("nested conflict marker in:\n%s", merged)
			}
			state = 1
			sawConflict = true
			continue
		}
		if bytes.Equal(trim, []byte("=======")) && state == 1 {
			state = 2
			continue
		}
		if bytes.HasPrefix(trim, []byte(">>>>>>> ")) && state == 2 {
			state = 0
			continue
		}
		if state == 0 || (state == 1 && pickOurs) || (state == 2 && !pickOurs) {
			out = append(out, ln...)
		}
	}
	if !sawConflict || state != 0 {
		t.Fatalf("malformed or missing conflict markers (saw=%v state=%d):\n%s", sawConflict, state, merged)
	}
	return out
}

func assertSymmetricConflict(t *testing.T, base, ours, theirs []byte, opts ...zm.Option) (*zm.MergeResult, *zm.MergeResult) {
	t.Helper()
	m1 := zm.Merge3(base, ours, theirs, opts...)
	m2 := zm.Merge3(base, theirs, ours, opts...)
	if m1.Err != nil || m2.Err != nil {
		t.Fatalf("unexpected error: fwd=%v rev=%v", m1.Err, m2.Err)
	}
	if !m1.HasConflicts || !m2.HasConflicts {
		t.Fatalf("expected conflict on both orientations, got fwd=%v rev=%v\nfwd merged:\n%s\nrev merged:\n%s",
			m1.HasConflicts, m2.HasConflicts, m1.Merged, m2.Merged)
	}
	return m1, m2
}

func assertSymmetricClean(t *testing.T, base, ours, theirs, want []byte, opts ...zm.Option) *zm.MergeResult {
	t.Helper()
	m1 := zm.Merge3(base, ours, theirs, opts...)
	m2 := zm.Merge3(base, theirs, ours, opts...)
	if m1.Err != nil || m2.Err != nil {
		t.Fatalf("unexpected error: fwd=%v rev=%v", m1.Err, m2.Err)
	}
	if m1.HasConflicts || m2.HasConflicts {
		t.Fatalf("unexpected conflict: fwd=%v rev=%v\nfwd:\n%s\nrev:\n%s",
			m1.HasConflicts, m2.HasConflicts, m1.Merged, m2.Merged)
	}
	if !bytes.Equal(m1.Merged, m2.Merged) {
		t.Fatalf("clean merge asymmetry:\nfwd:\n%s\nrev:\n%s", m1.Merged, m2.Merged)
	}
	if want != nil && !bytes.Equal(m1.Merged, want) {
		t.Fatalf("merged mismatch:\ngot:\n%s\nwant:\n%s", m1.Merged, want)
	}
	return m1
}

// Finding 1: `allNonBlankMovedInDiff` map-len bug (`len(DelMoveByLn) < hi`) & `movesHaveReorderConflict`
// across stationary bystander blocks in non-declaration files (YAML/Markdown/inner blocks).
func TestAuditFinding1MoveReorderConflictsAndDelMoveMapLen(t *testing.T) {
	mkYAMLBlock := func(name string, port int) string {
		return fmt.Sprintf("  - service: %s\n    port_%s: %d\n    retries_%s: 3\n    timeout_%s: 30s\n", name, name, port, name, name)
	}

	// 1A: Place moved blocks past line 200 (hi > 200) while only 4 lines are in DelMoveByLn (`len(DelMoveByLn) == 4 < hi`),
	// using YAML blocks (no top-level declarations, so only `movesHaveReorderConflict` + `allNonBlankMovedInDiff` guards them!).
	var pad strings.Builder
	pad.WriteString("services:\n")
	for i := range 60 {
		fmt.Fprintf(&pad, "  - static_entry_%02d: enabled\n    weight_%02d: %d\n    zone_%02d: us-east\n    active_%02d: true\n", i, i, i*10, i, i)
	}
	prefix240 := pad.String()
	blkA := mkYAMLBlock("alpha", 8081)
	blkB := mkYAMLBlock("beta", 8082)
	blkG := mkYAMLBlock("gamma", 8083)
	blkX := mkYAMLBlock("bystander_stationary", 8084)

	// Verify Diff actually detects whole-block moves on these YAML blocks:
	if dr := zm.Diff([]byte(blkA+"\n"+blkB), []byte(blkB+"\n"+blkA)); len(dr.Moves) == 0 {
		t.Fatalf("expected MovedBlock on YAML block swap, got 0 moves")
	}

	// Adjacent swap at line >240 vs far move to top (`len(DelMoveByLn) == 4`, `hi > 240`):
	baseHighLine := []byte(prefix240 + blkA + blkB + blkG)
	oursHighLine := []byte(prefix240 + blkB + blkA + blkG)
	theirsHighLine := []byte("services:\n" + blkB + strings.TrimPrefix(prefix240, "services:\n") + blkA + blkG)
	assertSymmetricConflict(t, baseHighLine, oursHighLine, theirsHighLine)

	// 1B: Forward cross-bystander reorder on non-decl YAML blocks: `[A, X, B, G]` -> `ours: [X, B, A, G]` vs `theirs: [A, X, G, B]`:
	baseFwd := []byte("services:\n" + blkA + "\n" + blkX + "\n" + blkB + "\n" + blkG)
	oursFwd := []byte("services:\n" + blkX + "\n" + blkB + "\n" + blkA + "\n" + blkG)
	theirsFwd := []byte("services:\n" + blkA + "\n" + blkX + "\n" + blkG + "\n" + blkB)
	assertSymmetricConflict(t, baseFwd, oursFwd, theirsFwd)

	// 1C: Backward cross-bystander reorder on non-decl YAML blocks: `[G, B, X, A]` -> `ours: [G, A, B, X]` vs `theirs: [B, G, X, A]`:
	baseBwd := []byte("services:\n" + blkG + "\n" + blkB + "\n" + blkX + "\n" + blkA)
	oursBwd := []byte("services:\n" + blkG + "\n" + blkA + "\n" + blkB + "\n" + blkX)
	theirsBwd := []byte("services:\n" + blkB + "\n" + blkG + "\n" + blkX + "\n" + blkA)
	assertSymmetricConflict(t, baseBwd, oursBwd, theirsBwd)

	// 1D: Control — swap `[A, B] -> [B, A]` with edit on one branch while other branch edits both in place,
	// AND dual identical swap where Diff picks opposite moved blocks (`[B, A_edited]` vs `[B, A]`):
	blkAOurs := strings.Replace(blkA, "retries_alpha: 3", "retries_alpha: 5", 1)
	blkBTheirs := strings.Replace(blkB, "port_beta: 8082", "port_beta: 9090", 1)
	assertSymmetricClean(t,
		[]byte("services:\n"+blkA+"\n"+blkB),
		[]byte("services:\n"+blkB+"\n"+blkAOurs),
		[]byte("services:\n"+blkA+"\n"+blkBTheirs),
		[]byte("services:\n"+blkBTheirs+"\n"+blkAOurs),
	)
	assertSymmetricClean(t,
		[]byte("services:\n"+blkA+"\n"+blkB),
		[]byte("services:\n"+blkB+"\n"+blkAOurs),
		[]byte("services:\n"+blkB+"\n"+blkA),
		[]byte("services:\n"+blkB+"\n"+blkAOurs),
	)
}

// Finding 2: `enforceDeclarationReorderSafety` uncorrupted conflict payloads (`origEditsO`/`origEditsT`),
// isolated `[cLo, cHi)` preserving unrelated top/bottom edits, missing `!cEqMO && !cEqMT` else branch,
// and `k > 1024` / `k > 4096` large-file coverage.
func TestAuditFinding2ReorderConflictPayloadsElseBranchAndLargeK(t *testing.T) {
	mkFn := func(name string, tag int, extra string) string {
		return fmt.Sprintf("func %s(x int) int {\n\t%s1 := x + %d\n\t%s2 := %s1 * %d\n\t%s\n\treturn %s2\n}\n",
			name, strings.ToLower(name), tag, strings.ToLower(name), strings.ToLower(name), tag+2, extra, strings.ToLower(name))
	}

	// 2A: Dual-moved function `Dual` (edited differently on ours & theirs in non-overlapping lines) + incompatible reorder
	// of 1-line top-level functions (tA, tB, tG < minMoveLines=3, so `transportMovedEdits` transports `Dual` with 0 conflicts
	// and `enforceDeclarationReorderSafety` triggers fallback conflict!):
	// Previously `editsT` had `Dual`'s insertion deleted by `transportMovedEdits`, so `>>>>>>> theirs` LOST `func Dual` completely!
	t.Run("DualMoveNotDeletedFromTheirsConflictPayload", func(t *testing.T) {
		dualBase := "func Dual(x int) int {\n\tl1 := x + 1\n\tl2 := l1 * 2\n\tl3 := l2 + 3\n\treturn l3\n}\n"
		dualOurs := "func Dual(x int) int {\n\tl1 := x + 100\n\tl2 := l1 * 2\n\tl3 := l2 + 3\n\treturn l3\n}\n"
		dualTheirs := "func Dual(x int) int {\n\tl1 := x + 1\n\tl2 := l1 * 2\n\tl3 := l2 + 300\n\treturn l3\n}\n"
		tA := "func TinyA() int { return 1 }\n"
		tB := "func TinyB() int { return 2 }\n"
		tG := "func TinyG() int { return 3 }\n"
		tD := "func TinyD() int { return 4 }\n"
		stay := mkFn("AnchorStay", 77, "s := anchorstay2 + 7")

		// Base: [Dual, AnchorStay, TinyA, TinyB, TinyG, TinyD]
		// Both branches dual-move Dual to EOF (after TinyD), while reordering TinyA..TinyD incompatibly (`TinyB, TinyA` vs `TinyG, TinyB` -> TinyB before TinyA vs TinyB after TinyD):
		base := []byte("package p\n\n" + dualBase + "\n" + stay + "\n" + tA + "\n" + tB + "\n" + tG + "\n" + tD)
		ours := []byte("package p\n\n" + stay + "\n" + tB + "\n" + tA + "\n" + tG + "\n" + tD + "\n" + dualOurs)
		theirs := []byte("package p\n\n" + stay + "\n" + tA + "\n" + tG + "\n" + tD + "\n" + tB + "\n" + dualTheirs)

		m1, m2 := assertSymmetricConflict(t, base, ours, theirs)
		if m1.MovesTransported != 0 || m2.MovesTransported != 0 {
			t.Fatalf("expected MovesTransported reset to 0 on fallback conflict, got %d / %d", m1.MovesTransported, m2.MovesTransported)
		}
		gotOurs := resolveConflictSide(t, m1.Merged, true)
		gotTheirs := resolveConflictSide(t, m1.Merged, false)
		if !bytes.Equal(gotOurs, ours) {
			t.Fatalf("picking ours from conflict did not match ours!\ngot:\n%s\nwant:\n%s", gotOurs, ours)
		}
		if !bytes.Equal(gotTheirs, theirs) {
			t.Fatalf("picking theirs from conflict lost dual-moved function or corrupted theirs!\ngot:\n%s\nwant:\n%s", gotTheirs, theirs)
		}

		// Also exercise the case where Dual is cleanly dual-moved (`allBlankLines == true`, `transported == 1`, `editsT` entry deleted!)
		// and `sweepMergeEdits` finishes with `res.Conflicts == 0` before `enforceDeclarationReorderSafety` catches a non-overlapping reorder:
		s1 := mkFn("StayOne", 81, "s := stayone2 + 1")
		s2 := mkFn("StayTwo", 82, "s := staytwo2 + 2")
		s3 := mkFn("StayThree", 83, "s := staythree2 + 3")
		baseCleanDual := []byte("package p\n\n" + tA + "\n" + s1 + "\n" + tB + "\n" + s2 + "\n" + s3 + "\n" + tG + "\n" + dualBase)
		oursCleanDual := []byte("package p\n\n" + dualOurs + "\n" + s1 + "\n" + tB + "\n" + s2 + "\n" + tA + "\n" + s3 + "\n" + tG)
		theirsCleanDual := []byte("package p\n\n" + dualTheirs + "\n" + tA + "\n" + s1 + "\n" + s2 + "\n" + s3 + "\n" + tG + "\n" + tB)
		mc1, mc2 := assertSymmetricConflict(t, baseCleanDual, oursCleanDual, theirsCleanDual)
		if mc1.MovesTransported != 0 || mc2.MovesTransported != 0 {
			t.Fatalf("expected MovesTransported=0 after reorder fallback, got %d / %d", mc1.MovesTransported, mc2.MovesTransported)
		}
		if !bytes.Equal(resolveConflictSide(t, mc1.Merged, true), oursCleanDual) {
			t.Fatalf("clean-dual reorder fallback corrupted ours:\n%s", resolveConflictSide(t, mc1.Merged, true))
		}
		if !bytes.Equal(resolveConflictSide(t, mc1.Merged, false), theirsCleanDual) {
			t.Fatalf("clean-dual reorder fallback lost dual-moved function from theirs:\n%s", resolveConflictSide(t, mc1.Merged, false))
		}
	})

	// 2B: Unilateral move + inner edit on other branch + reorder conflict + unrelated top & bottom helper edits preserved!
	t.Run("UnilateralMoveNoCrossContaminationAndUnrelatedEditsPreserved", func(t *testing.T) {
		topBase := "func TopHelper() int {\n\tx := 1\n\treturn x\n}\n"
		topOurs := "func TopHelper() int {\n\tx := 111\n\treturn x\n}\n"
		botBase := "func BotHelper() int {\n\ty := 2\n\treturn y\n}\n"
		botTheirs := "func BotHelper() int {\n\ty := 222\n\treturn y\n}\n"

		uBase := mkFn("Uni", 55, "u := uni2 + 1")
		uTheirs := mkFn("Uni", 55, "u := uni2 + 999")
		fnA := mkFn("Alpha", 11, "cA := alpha2 + 10")
		fnB := mkFn("Beta", 22, "cB := beta2 + 20")
		fnG := mkFn("Gamma", 33, "cG := gamma2 + 30")
		fnD := mkFn("Delta", 44, "cD := delta2 + 40")

		base := []byte("package p\n\n" + topBase + "\n" + uBase + "\n" + fnA + "\n" + fnB + "\n" + fnG + "\n" + fnD + "\n" + botBase)
		// Ours edits TopHelper, moves Uni after Alpha, and swaps (Beta, Gamma):
		ours := []byte("package p\n\n" + topOurs + "\n" + fnA + "\n" + uBase + "\n" + fnG + "\n" + fnB + "\n" + fnD + "\n" + botBase)
		// Theirs edits Uni in-place, moves Gamma after Delta, and edits BotHelper:
		theirs := []byte("package p\n\n" + topBase + "\n" + uTheirs + "\n" + fnA + "\n" + fnB + "\n" + fnD + "\n" + fnG + "\n" + botTheirs)

		m1, _ := assertSymmetricConflict(t, base, ours, theirs)
		// Unrelated top & bottom edits must be cleanly merged OUTSIDE the conflict block!
		if !bytes.Contains(m1.Merged, []byte("x := 111")) || !bytes.Contains(m1.Merged, []byte("y := 222")) {
			t.Fatalf("missing top or bottom edit in:\n%s", m1.Merged)
		}
		// Choosing ours side must yield topOurs + ours middle + botTheirs (ZERO `u := uni2 + 999` cross-contamination in ours!):
		pickO := resolveConflictSide(t, m1.Merged, true)
		wantPickO := []byte("package p\n\n" + topOurs + "\n" + fnA + "\n" + uBase + "\n" + fnG + "\n" + fnB + "\n" + fnD + "\n" + botTheirs)
		if !bytes.Equal(pickO, wantPickO) {
			t.Fatalf("ours conflict side cross-contaminated!\ngot:\n%s\nwant:\n%s", pickO, wantPickO)
		}
		// Choosing theirs side must yield topOurs + theirs middle + botTheirs (`uTheirs` intact, never deleted!):
		pickT := resolveConflictSide(t, m1.Merged, false)
		wantPickT := []byte("package p\n\n" + topOurs + "\n" + uTheirs + "\n" + fnA + "\n" + fnB + "\n" + fnD + "\n" + fnG + "\n" + botTheirs)
		if !bytes.Equal(pickT, wantPickT) {
			t.Fatalf("theirs conflict side corrupted!\ngot:\n%s\nwant:\n%s", pickT, wantPickT)
		}
	})

	// 2C: Overlapping single connected component where `!cEqMO && !cEqMT` (previously fell through missing `else` branch!):
	t.Run("OverlappingComponentNeitherOursNorTheirsConflicts", func(t *testing.T) {
		fnA := mkFn("Alpha", 11, "c := 1")
		fnX := mkFn("Xray", 22, "c := 2")
		fnB := mkFn("Beta", 33, "c := 3")
		fnY := mkFn("Yankee", 44, "c := 4")
		fnZ := mkFn("Zulu", 55, "c := 5")
		base := []byte("package p\n\n" + fnA + "\n" + fnX + "\n" + fnB + "\n" + fnY + "\n" + fnZ)
		ours := []byte("package p\n\n" + fnX + "\n" + fnB + "\n" + fnY + "\n" + fnZ + "\n" + fnA)
		theirs := []byte("package p\n\n" + fnA + "\n" + fnX + "\n" + fnY + "\n" + fnB + "\n" + fnZ)
		for _, moves := range []bool{true, false} {
			assertSymmetricConflict(t, base, ours, theirs, zm.WithDetectMoves(moves))
		}
	})

	// 2D: `k = 1500` (1024 < k <= 4096 bitset path) and `k = 4300` (k > 4096 Fenwick/Bruhat path):
	for _, k := range []int{1500, 4300} {
		t.Run(fmt.Sprintf("LargeFileReorderSafety_k%d", k), func(t *testing.T) {
			decls := make([]string, k)
			for i := range k {
				decls[i] = fmt.Sprintf("func Fn%04d(v int) int {\n\treturn v + %d\n}\n", i, i)
			}
			join := func(list []string) []byte {
				return []byte("package large\n\n" + strings.Join(list, "\n"))
			}
			base := join(decls)

			// Incompatible tail reorder (`ABGD` -> `BAGD` vs `AGDB` at indices k-4..k-1):
			dOurs := slices.Clone(decls)
			dOurs[k-4], dOurs[k-3] = dOurs[k-3], dOurs[k-4]
			dTheirs := slices.Clone(decls)
			b := dTheirs[k-3]
			dTheirs = append(append(dTheirs[:k-3], dTheirs[k-2:]...), b)
			assertSymmetricConflict(t, base, join(dOurs), join(dTheirs))

			// Also test a single >4096-element connected component when k == 4300:
			// Ours moves Fn0000 all the way to the end (component size = 4300 > 4096!), while Theirs swaps Fn0000 and Fn0001?
			// Wait: moving Fn0000 to end inverts (0,1..4299), whereas swapping (1, 2) vs moving Fn0000 to end splits (1, 2)? No:
			// If Ours swaps (0, 1) `[1, 0, 2..4299]` and Theirs moves 0 to end `[1, 2..4299, 0]`, (1, 0) was split across 2..4299!
			if k > 4096 {
				cOurs := slices.Clone(decls)
				cOurs[0], cOurs[1] = cOurs[1], cOurs[0]
				cTheirs := append(slices.Clone(decls[1:]), decls[0])
				assertSymmetricConflict(t, base, join(cOurs), join(cTheirs), zm.WithDetectMoves(false))
			}

			// Compatible disjoint swaps (0 <-> 1 on ours, k-2 <-> k-1 on theirs) MUST still merge cleanly!
			cleanO := slices.Clone(decls)
			cleanO[0], cleanO[1] = cleanO[1], cleanO[0]
			cleanT := slices.Clone(decls)
			cleanT[k-2], cleanT[k-1] = cleanT[k-1], cleanT[k-2]
			cleanWant := slices.Clone(cleanO)
			cleanWant[k-2], cleanWant[k-1] = cleanWant[k-1], cleanWant[k-2]
			assertSymmetricClean(t, base, join(cleanO), join(cleanT), join(cleanWant))
		})
	}
}

// Finding 3A/3B/3C: Lexical raw strings, block comments, Python triple-quoted strings, multi-line signatures,
// JS/TS arrow `const handle = (\n...\n) => {`, multi-line `@decorator(\n...\n)`, and pure doc-comment deletion.
func TestAuditFinding3LexicalMultilineSignaturesDecoratorsAndComments(t *testing.T) {
	// 3A: Go raw string & block comment containing column-0 `}` and `func Fake()` inside twin functions!
	t.Run("GoRawStringAndBlockCommentColumnZeroBraces", func(t *testing.T) {
		twinBody := "{\n\ttmpl := `\nfunc FakeInsideRaw() {\n}\n`\n\t/*\n}\nfunc FakeInsideComment() {\n\t*/\n\tx := compute(a)\n\treturn x\n}\n"
		pre := "func Pre(a int) int {\n\treturn a - 1\n}\n"
		h1 := "func RenderA(a int) int " + twinBody
		h2 := "func RenderB(a int) int " + twinBody
		h1Fixed := strings.Replace(h1, "x := compute(a)", "x := compute(a) + 1 // fixed", 1)

		base := []byte("package p\n\n" + pre + "\n" + h1 + "\n" + h2)
		reordered := []byte("package p\n\n" + h2 + "\n" + pre + "\n" + h1)
		edited := []byte("package p\n\n" + pre + "\n" + h1Fixed + "\n" + h2)

		// Without raw-string & block-comment tracking, column-0 `}` inside the raw string closed RenderA/RenderB early,
		// leaving `x := compute(a)` at file scope `{}` and silently placing RenderA's fix into RenderB!
		for _, moves := range []bool{true, false} {
			m := zm.Merge3(base, reordered, edited, zm.WithDetectMoves(moves))
			if !m.HasConflicts {
				// If clean, the fix MUST be inside RenderA, never RenderB!
				idxA := bytes.Index(m.Merged, []byte("func RenderA"))
				idxFix := bytes.Index(m.Merged, []byte("// fixed"))
				if idxA < 0 || idxFix < idxA {
					t.Fatalf("moves=%v: fix escaped RenderA into RenderB!\n%s", moves, m.Merged)
				}
			}
		}

		// Moving RenderA cleanly across Pre while Theirs edits after the raw string MUST transport cleanly!
		baseMove := []byte("package p\n\n" + h1 + "\n" + pre)
		oursMove := []byte("package p\n\n" + pre + "\n" + h1)
		theirsEdit := []byte("package p\n\n" + h1Fixed + "\n" + pre)
		wantMove := []byte("package p\n\n" + pre + "\n" + h1Fixed)
		assertSymmetricClean(t, baseMove, oursMove, theirsEdit, wantMove)
	})

	// 3A (Python): Python triple-quoted `"""..."""` with column-0 `def fake():` inside docstring:
	t.Run("PythonTripleQuotedColumnZeroDef", func(t *testing.T) {
		pyBody := "    \"\"\"\nExample:\ndef fake_in_docstring():\n    pass\n\"\"\"\n    val = calc(x)\n    return val\n"
		fnPre := "def pre(x):\n    return x\n"
		fnA := "def alpha(x):\n" + pyBody
		fnB := "def beta(x):\n" + pyBody
		fnAFixed := strings.Replace(fnA, "val = calc(x)", "val = calc(x) + 1  # fixed", 1)

		base := []byte(fnPre + "\n\n" + fnA + "\n\n" + fnB)
		reordered := []byte(fnB + "\n\n" + fnPre + "\n\n" + fnA)
		edited := []byte(fnPre + "\n\n" + fnAFixed + "\n\n" + fnB)
		m := zm.Merge3(base, reordered, edited, zm.WithDetectMoves(false))
		if !m.HasConflicts {
			t.Fatalf("expected conflict on twin Python reorder with --no-moves, got clean:\n%s", m.Merged)
		}
	})

	// 3B: JS/TS multi-line arrow `const handle = (\n a: number,\n) => {` (must NOT be misclassified as Go `const (`):
	t.Run("TypeScriptMultilineArrowConstNotParenGroup", func(t *testing.T) {
		tsBody := "(\n  a: number, // param comment )\n  b: number,\n): number => {\n  const sum = a + b;\n  return sum * 2;\n};\n"
		preShort := "export function keep(): number {\n  return 0;\n}\n"
		preLong := "export function keep(v: number): number {\n  const a = v + 1;\n  const b = a * 2;\n  const c = b + 3;\n  const d = c * 4;\n  const e = d + 5;\n  const f = e * 6;\n  return f;\n}\n"
		fnA := "const handleA = " + tsBody
		fnB := "const handleB = " + tsBody
		fnAFixed := strings.Replace(fnA, "return sum * 2;", "return sum * 3; // fixed", 1)

		// 1. Twin reorder with --no-moves MUST conflict (previously `const handleA = (` closed at `) => {`, leaving body at file scope!):
		baseTwin := []byte(preShort + "\n" + fnA + "\n" + fnB)
		oursTwin := []byte(fnB + "\n" + preShort + "\n" + fnA)
		theirsTwin := []byte(preShort + "\n" + fnAFixed + "\n" + fnB)
		assertSymmetricConflict(t, baseTwin, oursTwin, theirsTwin, zm.WithDetectMoves(false))

		// 2. Relocating `const handleA = (\n...\n) => { ... };` below `keep()` while editing body transports cleanly!
		baseMove := []byte(fnA + "\n" + preLong)
		oursMove := []byte(preLong + "\n" + fnA)
		theirsMove := []byte(fnAFixed + "\n" + preLong)
		wantMove := []byte(preLong + "\n" + fnAFixed)
		res := assertSymmetricClean(t, baseMove, oursMove, theirsMove, wantMove)
		if res.MovesTransported != 1 {
			t.Fatalf("expected MovesTransported=1 on TS multiline arrow function, got %d", res.MovesTransported)
		}
	})

	// 3B: Multi-line generics, Go channel `<-chan`, Rust lifetimes + `where` clause, Allman `{`:
	t.Run("MultilineGenericsRustWhereLifetimesAndAllman", func(t *testing.T) {
		// Go generic + channel + trailing comment:
		goGen := "func Transform[\n\tT any, // type param {\n](\n\tin <-chan T,\n) []T {\n\tvar out []T\n\tfor v := range in {\n\t\tout = append(out, v)\n\t}\n\treturn out\n}\n"
		goStay := "func Stay() int {\n\treturn 42\n}\n"
		goGenEdit := strings.Replace(goGen, "var out []T", "out := make([]T, 0, 8)", 1)
		assertSymmetricClean(t,
			[]byte("package p\n\n"+goGen+"\n"+goStay),
			[]byte("package p\n\n"+goStay+"\n"+goGen),
			[]byte("package p\n\n"+goGenEdit+"\n"+goStay),
			[]byte("package p\n\n"+goStay+"\n"+goGenEdit),
		)

		// Rust lifetimes `'a`, `'static` + multi-line `<...>` + `where` clause:
		rsFn := "pub async unsafe fn process_slice<\n    'a,\n    T: Send + 'static,\n>(\n    input: &'a [T],\n) -> usize\nwhere\n    T: Sync, /* bound */\n{\n    let count = input.len();\n    count + 1\n}\n"
		rsStay := "pub fn ping() -> usize {\n    0\n}\n"
		rsFnEdit := strings.Replace(rsFn, "count + 1", "count + 2", 1)
		assertSymmetricClean(t,
			[]byte(rsFn+"\n"+rsStay),
			[]byte(rsStay+"\n"+rsFn),
			[]byte(rsFnEdit+"\n"+rsStay),
			[]byte(rsStay+"\n"+rsFnEdit),
		)
	})

	// 3C: Multi-line Python `@decorator(\n...\n)` attachment + multi-function hunk splitting + pure doc-comment deletion:
	t.Run("MultilineDecoratorAttachmentAndPureDocCommentDeletion", func(t *testing.T) {
		pyPing := "def ping() -> str:\n    return \"pong\"\n"
		pyHelper := "def helper(x: int) -> int:\n    y = x + 1\n    z = y * 2\n    return z\n"
		pyDec := "@router.post(\n    \"/v1/refund\",\n    summary=\"Issue refund\",\n)\ndef issue_refund(\n    order_id: str,\n) -> dict:  # trailing comment\n    tx = gateway.refund(order_id)\n    return {\"ok\": True, \"tx\": tx}\n"
		pyDecEdit := strings.Replace(pyDec, "return {\"ok\": True, \"tx\": tx}", "return {\"ok\": True, \"tx\": tx, \"v\": 2}", 1)

		// Move BOTH helper and multiline-decorated issue_refund below ping in a single hunk while Theirs edits issue_refund:
		base := []byte(pyHelper + "\n\n" + pyDec + "\n\n" + pyPing)
		ours := []byte(pyPing + "\n\n" + pyHelper + "\n\n" + pyDec)
		theirs := []byte(pyHelper + "\n\n" + pyDecEdit + "\n\n" + pyPing)
		want := []byte(pyPing + "\n\n" + pyHelper + "\n\n" + pyDecEdit)
		assertSymmetricClean(t, base, ours, theirs, want)

		// Pure deletion of the ONLY doc comment line above `func Handle()` under a twin-function swap MUST conflict!
		docLine := "// Shared doc comment.\n"
		body := "{\n\tx := step(a)\n\ty := step(x)\n\treturn y\n}\n"
		fnPre := "func Pre(a int) int {\n\treturn a\n}\n"
		fnH := docLine + "func Handle(a int) int " + body
		fnHC := docLine + "func HandleCopy(a int) int " + body
		fnHNoDoc := "func Handle(a int) int " + body

		baseDocDel := []byte("package p\n\n" + fnPre + "\n" + fnH + "\n" + fnHC)
		oursSwapped := []byte("package p\n\n" + fnHC + "\n" + fnPre + "\n" + fnH)
		theirsDelDoc := []byte("package p\n\n" + fnPre + "\n" + fnHNoDoc + "\n" + fnHC)
		assertSymmetricConflict(t, baseDocDel, oursSwapped, theirsDelDoc, zm.WithDetectMoves(false))
	})
}

// Finding 3D & 3E: Expanded languages (C/C++, Rust, JS/TS), Go multi-line receiver, Go grouped `var (`,
// Rust `impl` generic/`->`/`&Type` disambiguation, duplicate `func init()`, legitimate in-place function rename,
// and multi-edit / token-merged cluster verification.
func TestAuditFinding3LanguagesImplDuplicateInitAndInPlaceRename(t *testing.T) {
	// 1. C/C++ top-level functions (single-line & Allman multi-line):
	t.Run("CCppTopLevelFunctionsMoveAndTwinSafety", func(t *testing.T) {
		cStay := "static int clamp_zero(int v) {\n    if (v < 0) {\n        return 0;\n    }\n    return v;\n}\n"
		cFunc := "uint64_t\ncompute_digest(\n    const uint8_t *buf,\n    size_t len\n)\n{\n    uint64_t h = 1469598103934665603ULL;\n    for (size_t i = 0; i < len; i++) {\n        h = (h ^ buf[i]) * 1099511628211ULL;\n    }\n    return h;\n}\n"
		cFuncEdit := strings.Replace(cFunc, "return h;", "return h ^ (h >> 32);", 1)

		assertSymmetricClean(t,
			[]byte("#include <stdint.h>\n#include <stddef.h>\n\n"+cFunc+"\n"+cStay),
			[]byte("#include <stdint.h>\n#include <stddef.h>\n\n"+cStay+"\n"+cFunc),
			[]byte("#include <stdint.h>\n#include <stddef.h>\n\n"+cFuncEdit+"\n"+cStay),
			[]byte("#include <stdint.h>\n#include <stddef.h>\n\n"+cStay+"\n"+cFuncEdit),
		)

		// C twin-function swap (`static int alpha` vs `static int beta` — previously BOTH parsed to `"int"` if `static ` wasn't C-aware!):
		cTwinBody := "(int a, int b) {\n    int x = a + b;\n    int y = x * 3;\n    return y;\n}\n"
		cPre := "static int pre_step(int a) {\n    return a + 1;\n}\n"
		cA := "static int alpha" + cTwinBody
		cB := "static int beta" + cTwinBody
		cAFix := strings.Replace(cA, "int y = x * 3;", "int y = x * 5; /* fixed */", 1)
		assertSymmetricConflict(t,
			[]byte(cPre+"\n"+cA+"\n"+cB),
			[]byte(cB+"\n"+cPre+"\n"+cA),
			[]byte(cPre+"\n"+cAFix+"\n"+cB),
			zm.WithDetectMoves(false),
		)
	})

	// 2. Go multi-line receiver + Go grouped `var (` blocks:
	t.Run("GoMultilineReceiverAndGroupedVarBlocks", func(t *testing.T) {
		recvBody := ") Fetch(key string) (string, bool) {\n\tv, ok := s.m[key]\n\tif !ok {\n\t\treturn \"\", false\n\t}\n\treturn v, true\n}\n"
		mStore := "func (\n\ts *Store[K, V]\n" + recvBody
		mCache := "func (\n\ts *Cache[K, V]\n" + recvBody
		mPre := "func Helper() int {\n\treturn 1\n}\n"
		mStoreFix := strings.Replace(mStore, "return \"\", false", "return \"missing\", false", 1)

		// Twin methods with SAME method name `Fetch` on DIFFERENT multi-line receiver types `*Store` vs `*Cache` MUST NOT collide!
		assertSymmetricConflict(t,
			[]byte("package p\n\n"+mPre+"\n"+mStore+"\n"+mCache),
			[]byte("package p\n\n"+mCache+"\n"+mPre+"\n"+mStore),
			[]byte("package p\n\n"+mPre+"\n"+mStoreFix+"\n"+mCache),
			zm.WithDetectMoves(false),
		)

		// Concurrent additions at top and bottom of the SAME `var (...)` block MUST merge cleanly!
		varBase := []byte("package p\n\nvar (\n\tA = 1\n\tB = 2\n\tC = 3\n)\n")
		varOurs := []byte("package p\n\nvar (\n\tA0 = 0\n\tA = 1\n\tB = 2\n\tC = 3\n)\n")
		varTheirs := []byte("package p\n\nvar (\n\tA = 1\n\tB = 2\n\tC = 3\n\tD = 4\n)\n")
		varWant := []byte("package p\n\nvar (\n\tA0 = 0\n\tA = 1\n\tB = 2\n\tC = 3\n\tD = 4\n)\n")
		assertSymmetricClean(t, varBase, varOurs, varTheirs, varWant)
	})

	// 3. Rust `impl`: `Fn(i32) -> i32` arrow inside generics, `impl Foo<A>` vs `impl Foo<B>`, and `impl Trait for &Invoice` vs `&Receipt`:
	t.Run("RustImplGenericsArrowsAndRefTargets", func(t *testing.T) {
		implBody := " {\n    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {\n        let n = self.id;\n        write!(f, \"id={}\", n)\n    }\n}\n"
		pre := "pub fn anchor() -> u64 {\n    1\n}\n"

		// `impl fmt::Display for &Invoice` vs `impl fmt::Display for &Receipt`:
		iInv := "impl fmt::Display for &Invoice" + implBody
		iRec := "impl fmt::Display for &Receipt" + implBody
		iInvFix := strings.Replace(iInv, "write!(f, \"id={}\", n)", "write!(f, \"inv={}\", n)", 1)
		assertSymmetricConflict(t,
			[]byte(pre+"\n"+iInv+"\n"+iRec),
			[]byte(iRec+"\n"+pre+"\n"+iInv),
			[]byte(pre+"\n"+iInvFix+"\n"+iRec),
			zm.WithDetectMoves(false),
		)

		// `impl<F: Fn(i32) -> i32> Runner<F>` vs `impl<F: Fn(i32) -> i32> Worker<F>` + `impl Boxed<A>` vs `impl Boxed<B>`:
		rBody := " {\n    pub fn exec(&self, v: i32) -> i32 {\n        let r = (self.f)(v);\n        r + 1\n    }\n}\n"
		iRun := "impl<F: Fn(i32) -> i32> Runner<F>" + rBody
		iWrk := "impl<F: Fn(i32) -> i32> Worker<F>" + rBody
		iRunFix := strings.Replace(iRun, "r + 1", "r + 10", 1)
		assertSymmetricConflict(t,
			[]byte(pre+"\n"+iRun+"\n"+iWrk),
			[]byte(iWrk+"\n"+pre+"\n"+iRun),
			[]byte(pre+"\n"+iRunFix+"\n"+iWrk),
			zm.WithDetectMoves(false),
		)

		bA := "impl Holder<Alpha>" + rBody
		bB := "impl Holder<Beta>" + rBody
		bAFix := strings.Replace(bA, "r + 1", "r + 20", 1)
		assertSymmetricConflict(t,
			[]byte(pre+"\n"+bA+"\n"+bB),
			[]byte(bB+"\n"+pre+"\n"+bA),
			[]byte(pre+"\n"+bAFix+"\n"+bB),
			zm.WithDetectMoves(false),
		)
	})

	// 4. Duplicate `func init()` in one Go file:
	t.Run("GoMultipleInitFunctionsSafetyAndCleanNonReorderedEdits", func(t *testing.T) {
		init1 := "func init() {\n\tregisterSubsystemA()\n\tsharedStep1()\n\tsharedStep2()\n}\n"
		init2 := "func init() {\n\tregisterSubsystemB()\n\tsharedStep1()\n\tsharedStep2()\n}\n"
		mainFn := "func Main() int {\n\treturn 0\n}\n"

		// A. Swapping init1 and init2 (`registerSubsystemB` first, `registerSubsystemA` second) while Theirs edits `sharedStep2()` in init1 MUST conflict!
		init1Edited := strings.Replace(init1, "sharedStep2()", "sharedStep2FixedForA()", 1)
		assertSymmetricConflict(t,
			[]byte("package p\n\n"+init1+"\n"+mainFn+"\n"+init2),
			[]byte("package p\n\n"+init2+"\n"+mainFn+"\n"+init1),
			[]byte("package p\n\n"+init1Edited+"\n"+mainFn+"\n"+init2),
		)

		// B. Editing init1 on Ours and init2 on Theirs WITHOUT swapping them MUST merge cleanly!
		init2Edited := strings.Replace(init2, "sharedStep2()", "sharedStep2FixedForB()", 1)
		assertSymmetricClean(t,
			[]byte("package p\n\n"+init1+"\n"+mainFn+"\n"+init2),
			[]byte("package p\n\n"+init1Edited+"\n"+mainFn+"\n"+init2),
			[]byte("package p\n\n"+init1+"\n"+mainFn+"\n"+init2Edited),
			[]byte("package p\n\n"+init1Edited+"\n"+mainFn+"\n"+init2Edited),
		)

		// C. Adding a brand-new `func init()` at top on Ours while Theirs edits existing `init1` MUST merge cleanly!
		newInit := "func init() {\n\tearlyBoot()\n}\n"
		assertSymmetricClean(t,
			[]byte("package p\n\n"+init1+"\n"+mainFn),
			[]byte("package p\n\n"+newInit+"\n"+init1+"\n"+mainFn),
			[]byte("package p\n\n"+init1Edited+"\n"+mainFn),
			[]byte("package p\n\n"+newInit+"\n"+init1Edited+"\n"+mainFn),
		)

		// D. Multiple Go `var _ = Describe(...)` blocks (Ginkgo idiom): editing `var _ #2`'s header in place + sharing
		// common boilerplate lines (`ExpectNoError(err)`) on Theirs while Ours edits `var _ #1` MUST merge cleanly!
		ginkgoBase := []byte(`package e2e

var _ = Describe("CPU Manager", func() {
	BeforeAll(func() {
		client, err := getClient()
		ExpectNoError(err)
		_ = client
	})
	It("case 1", func() {
		ExpectNoError(nil)
	})
})

var _ = Describe("CPU Manager Incompatibility", func() {
	It("old subtest", func() {
		ExpectNoError(nil)
		runCheck()
	})
})
`)
		ginkgoOurs := bytes.Replace(ginkgoBase, []byte("client, err := getClient()"), []byte("client, err := getClient(ctx)"), 1)
		ginkgoTheirs := bytes.Replace(ginkgoBase,
			[]byte("\tIt(\"case 1\", func() {\n\t\tExpectNoError(nil)\n\t})"),
			[]byte("\tIt(\"case 1\", func() {\n\t\tExpectNoError(nil)\n\t})\n\tIt(\"case 2\", func() {\n\t\tExpectNoError(nil)\n\t})"),
			1)
		ginkgoTheirs = bytes.Replace(ginkgoTheirs,
			[]byte("var _ = Describe(\"CPU Manager Incompatibility\", func() {\n\tIt(\"old subtest\", func() {\n\t\tExpectNoError(nil)\n\t\trunCheck()\n\t})\n})"),
			[]byte("var _ = Describe(\"CPU Manager Pod Level\", func() {\n\tIt(\"new subtest\", func() {\n\t\trunNewCheck()\n\t})\n})"),
			1)
		ginkgoWant := bytes.Replace(ginkgoTheirs, []byte("client, err := getClient()"), []byte("client, err := getClient(ctx)"), 1)
		assertSymmetricClean(t, ginkgoBase, ginkgoOurs, ginkgoTheirs, ginkgoWant)
	})

	// 5. Legitimate in-place function rename + concurrent body edit MUST merge cleanly!
	t.Run("InPlaceFunctionRenameWithConcurrentBodyEditMergesCleanly", func(t *testing.T) {
		base := []byte(`package billing

func ComputeFee(cents int64) int64 {
	baseFee := int64(30)
	pct := cents * 29 / 1000
	total := baseFee + pct
	return total
}

func Other() int {
	return 1
}
`)
		// Ours renames ComputeFee -> CalculateFee in place:
		ours := bytes.Replace(base, []byte("func ComputeFee(cents int64) int64 {"), []byte("func CalculateFee(cents int64) int64 {"), 1)
		// Theirs fixes total calculation inside ComputeFee's body:
		theirs := bytes.Replace(base, []byte("return total"), []byte("return max(0, total)"), 1)
		want := bytes.Replace(ours, []byte("return total"), []byte("return max(0, total)"), 1)

		assertSymmetricClean(t, base, ours, theirs, want)
	})

	// 6. Coincident multi-edit cluster & `--token-merge` cluster verification under twin-function header swap:
	t.Run("CoincidentMultiEditAndTokenMergeClustersVerifiedAgainstDecls", func(t *testing.T) {
		// Base has twin functions Handle and HandleCopy:
		body := "{\n\tl1 := calc(a, 1)\n\tkeep := 0\n\tl3 := calc(b, 2)\n\treturn l1 + keep + l3\n}\n"
		pre := "func Pre(a, b int) int {\n\treturn a + b\n}\n"
		fnH := "func Handle(a, b int) int " + body
		fnHC := "func HandleCopy(a, b int) int " + body

		// Multi-edit cluster in Handle: Ours edits l1 & l3 as 2 separate edits (leaving `keep := 0` unchanged) AND swaps HandleCopy/Handle headers!
		// Theirs replaces `[l1..l3]` in Handle with the exact same 3 lines `[l1_mod, keep := 0, l3_mod]`:
		fnHMulti := strings.Replace(strings.Replace(fnH, "calc(a, 1)", "calc(a, 10)", 1), "calc(b, 2)", "calc(b, 20)", 1)
		fnHCMulti := strings.Replace(fnHMulti, "func Handle(", "func HandleCopy(", 1)

		base := []byte("package p\n\n" + pre + "\n" + fnH + "\n" + fnHC)
		// Ours swapped headers so HandleCopy sits over Handle's mutated body while Handle sits at bottom:
		ours := []byte("package p\n\n" + pre + "\n" + fnHCMulti + "\n" + fnH)
		// Theirs edited Handle (NOT HandleCopy!) with the same l1/l3 edits (plus touched keep line transiently or as 2 edits):
		theirs := []byte("package p\n\n" + pre + "\n" + fnHMulti + "\n" + fnHC)
		assertSymmetricConflict(t, base, ours, theirs, zm.WithDetectMoves(false))

		// Token-merge on a single line inside Handle when Ours ALSO swapped Handle <-> HandleCopy headers:
		fnHTokO := strings.Replace(fnH, "l1 := calc(a, 1)", "l1 := calc(a+1, 1)", 1)
		fnHCTokO := strings.Replace(fnHTokO, "func Handle(", "func HandleCopy(", 1)
		fnHTokT := strings.Replace(fnH, "l1 := calc(a, 1)", "l1 := calc(a, 99)", 1)
		oursTok := []byte("package p\n\n" + pre + "\n" + fnHCTokO + "\n" + fnH)
		theirsTok := []byte("package p\n\n" + pre + "\n" + fnHTokT + "\n" + fnHC)
		assertSymmetricConflict(t, base, oursTok, theirsTok, zm.WithDetectMoves(false), zm.WithTokenMerge(true))
	})
}

// Finding 4: `DiffDir` cumulative `WithMaxMemory` enforcement across added/deleted single-file `ScanDoc` index budgets.
func TestAuditFinding4DiffDirAddedFilesRespectMaxMemory(t *testing.T) {
	dirOld := t.TempDir()
	dirNew := t.TempDir()

	// Create 8 added files of 5,000 newline bytes each:
	// Raw file bytes = 40,000 B total, but 40,000 lineInfo structs = 640,000 B!
	// With WithMaxMemory(200_000), walkTreeEntries sees 40,000 <= 200,000, so previously unbounded `ScanDoc`
	// allocated 640,000 B without error; now cumulative `scanDocWithLimit` MUST return ErrLimitExceeded!
	manyNewlines := bytes.Repeat([]byte("\n"), 5000)
	for i := range 8 {
		p := filepath.Join(dirNew, fmt.Sprintf("added_%02d.txt", i))
		if err := os.WriteFile(p, manyNewlines, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := zm.DiffDir(dirOld, dirNew, zm.WithMaxMemory(200_000)); !errors.Is(err, zm.ErrLimitExceeded) {
		t.Fatalf("expected DiffDir added-file line index budget to return ErrLimitExceeded, got %v", err)
	}
	// With a generous 2 MiB budget, DiffDir succeeds cleanly:
	dres, err := zm.DiffDir(dirOld, dirNew, zm.WithMaxMemory(2<<20))
	if err != nil || len(dres.Entries) != 8 {
		t.Fatalf("expected 8 added entries under 2 MiB budget, got entries=%d err=%v", len(dres.Entries), err)
	}
}
