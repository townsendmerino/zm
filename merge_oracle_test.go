package zm_test

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/townsendmerino/zm"
)

func buildRepeatedBoilerplateCase(numLines int, line string, editsOurs, editsTheirs map[int]string) (base, ours, theirs []byte) {
	var bBase, bOurs, bTheirs strings.Builder
	for i := range numLines {
		bBase.WriteString(line)
		if rep, ok := editsOurs[i]; ok {
			bOurs.WriteString(rep)
		} else {
			bOurs.WriteString(line)
		}
		if rep, ok := editsTheirs[i]; ok {
			bTheirs.WriteString(rep)
		} else {
			bTheirs.WriteString(line)
		}
	}
	return []byte(bBase.String()), []byte(bOurs.String()), []byte(bTheirs.String())
}

func TestMerge3ZeroMoveDifferentialVsGitMergeFile(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not available in PATH")
	}

	type mergeCase struct {
		name               string
		base, ours, theirs []byte
		mustBeClean        bool
	}

	var cases []mergeCase

	// 1. High-frequency (> 512 lines) repeated substantive ("    0,\n") & boilerplate ("    },\n") files!
	// Previously hit freqCap = 512 -> emitFallbackChange and produced 598-line false conflicts!
	b1, o1, t1 := buildRepeatedBoilerplateCase(600, "    0,\n",
		map[int]string{1: "    111,\n", 300: "    999,\n"},
		map[int]string{598: "    222,\n"},
	)
	cases = append(cases, mergeCase{name: "600_repeated_zero_lines_1_300_vs_598", base: b1, ours: o1, theirs: t1, mustBeClean: true})

	b2, o2, t2 := buildRepeatedBoilerplateCase(650, "    },\n",
		map[int]string{1: "    }, // ours top\n", 325: "    }, // ours mid\n"},
		map[int]string{648: "    }, // theirs bottom\n"},
	)
	cases = append(cases, mergeCase{name: "650_repeated_closing_brace_boilerplate", base: b2, ours: o2, theirs: t2, mustBeClean: true})

	// 1,200-line alternating "    0,\n" / "    },\n" (600 occurrences of each > 512!) with ours at {1, 1198} and theirs at {600}:
	var altBase, altOurs, altTheirs strings.Builder
	for i := range 1200 {
		ln := "    0,\n"
		if i%2 == 1 {
			ln = "    },\n"
		}
		altBase.WriteString(ln)
		switch i {
		case 1:
			altOurs.WriteString("    }, // ours 1\n")
		case 1198:
			altOurs.WriteString("    222,\n")
		default:
			altOurs.WriteString(ln)
		}
		if i == 600 {
			altTheirs.WriteString("    999,\n")
		} else {
			altTheirs.WriteString(ln)
		}
	}
	cases = append(cases, mergeCase{
		name:        "1200_alternating_600x_zero_and_brace_1_1198_vs_600",
		base:        []byte(altBase.String()),
		ours:        []byte(altOurs.String()),
		theirs:      []byte(altTheirs.String()),
		mustBeClean: true,
	})

	// Direct check on 600 identical "    0,\n" lines with ours at {1, 598} and theirs at {300} (exact diagonal indices preserved):
	b1Diag, o1Diag, t1Diag := buildRepeatedBoilerplateCase(600, "    0,\n",
		map[int]string{1: "    111,\n", 598: "    222,\n"},
		map[int]string{300: "    999,\n"},
	)
	_, _, want1Diag := buildRepeatedBoilerplateCase(600, "    0,\n", nil,
		map[int]string{1: "    111,\n", 300: "    999,\n", 598: "    222,\n"},
	)
	m1Diag := zm.Merge3(b1Diag, o1Diag, t1Diag, zm.WithDetectMoves(false))
	if m1Diag.HasConflicts || !bytes.Equal(m1Diag.Merged, want1Diag) {
		t.Fatalf("600_repeated_zero_lines_1_598_vs_300: conflicts=%d exactMatch=%v", m1Diag.Conflicts, bytes.Equal(m1Diag.Merged, want1Diag))
	}

	// 800-line repeated table with 20 scattered edits in ours (i % 40 == 10) and 20 disjoint scattered edits in theirs (i % 40 == 30):
	oScat := make(map[int]string)
	tScat := make(map[int]string)
	for i := 10; i < 800; i += 40 {
		oScat[i] = fmt.Sprintf("    %d, // ours\n", i)
	}
	for i := 30; i < 800; i += 40 {
		tScat[i] = fmt.Sprintf("    %d, // theirs\n", i*10)
	}
	b3, o3, t3 := buildRepeatedBoilerplateCase(800, "\tif err != nil {\n", oScat, tScat)
	// Verify zm.Merge3 resolves all 40 disjoint edits across 800 repeated boilerplate lines with 0 false conflicts
	// (even where git merge-file's Myers mxcost heuristic gives up with false conflicts!):
	m800 := zm.Merge3(b3, o3, t3, zm.WithDetectMoves(false))
	if m800.HasConflicts {
		t.Fatalf("800_repeated_if_err_scattered_edits: unexpected conflicts=%d", m800.Conflicts)
	}
	if gotNL := bytes.Count(m800.Merged, []byte("\n")); gotNL != 800 {
		t.Fatalf("800_repeated_if_err_scattered_edits: got %d lines, want 800", gotNL)
	}
	wantBoiler := 800 - len(oScat) - len(tScat)
	if gotBoiler := bytes.Count(m800.Merged, []byte("\tif err != nil {\n")); gotBoiler != wantBoiler {
		t.Fatalf("800_repeated_if_err_scattered_edits: got %d boilerplate lines, want %d", gotBoiler, wantBoiler)
	}
	lastOff := -1
	for i := 10; i < 800; i += 20 {
		wantLine := oScat[i]
		if wantLine == "" {
			wantLine = tScat[i]
		}
		off := bytes.Index(m800.Merged, []byte(wantLine))
		if off <= lastOff {
			t.Fatalf("800_repeated_if_err_scattered_edits: missing or out-of-order edit %q (off=%d last=%d)", wantLine, off, lastOff)
		}
		lastOff = off
	}
	cases = append(cases, mergeCase{name: "800_repeated_if_err_scattered_edits", base: b3, ours: o3, theirs: t3})

	// 2. Curated Git t6403 / diff3 corner cases:
	curated := []mergeCase{
		{
			name:        "identical_single_line_deletion",
			base:        []byte("a\nb\nc\nd\ne\n"),
			ours:        []byte("a\nb\nd\ne\n"),
			theirs:      []byte("a\nb\nd\ne\n"),
			mustBeClean: true,
		},
		{
			name:        "identical_insertion_at_top",
			base:        []byte("a\nb\nc\n"),
			ours:        []byte("hdr\na\nb\nc\n"),
			theirs:      []byte("hdr\na\nb\nc\n"),
			mustBeClean: true,
		},
		{
			name:   "delete_vs_modify_conflict",
			base:   []byte("a\nb\nc\nd\ne\n"),
			ours:   []byte("a\ne\n"),
			theirs: []byte("a\nb\nC_MOD\nd\ne\n"),
		},
		{
			name:   "adjacent_line_edits",
			base:   []byte("l1\nl2\nl3\nl4\n"),
			ours:   []byte("l1\nL2_OURS\nl3\nl4\n"),
			theirs: []byte("l1\nl2\nL3_THEIRS\nl4\n"),
		},
		{
			name:        "separated_by_one_unchanged_line",
			base:        []byte("l1\nl2\nl3\nl4\nl5\n"),
			ours:        []byte("l1\nL2_OURS\nl3\nl4\nl5\n"),
			theirs:      []byte("l1\nl2\nl3\nL4_THEIRS\nl5\n"),
			mustBeClean: true,
		},
		{
			name:        "duplicate_slider_braces_disjoint",
			base:        []byte("func a() {\n\tx := 1\n}\n\nfunc b() {\n\ty := 2\n}\n\nfunc c() {\n\tz := 3\n}\n"),
			ours:        []byte("func a() {\n\tx := 1\n}\n\nfunc a2() {\n\tx := 10\n}\n\nfunc b() {\n\ty := 2\n}\n\nfunc c() {\n\tz := 3\n}\n"),
			theirs:      []byte("func a() {\n\tx := 1\n}\n\nfunc b() {\n\ty := 2\n}\n\nfunc c() {\n\tz := 30\n}\n"),
			mustBeClean: true,
		},
		{
			name:        "missing_eof_newline_preserved_when_top_edited",
			base:        []byte("top\nmid1\nmid2\ntail_no_nl"),
			ours:        []byte("TOP_OURS\nmid1\nmid2\ntail_no_nl"),
			theirs:      []byte("top\nmid1\nMID2_THEIRS\ntail_no_nl"),
			mustBeClean: true,
		},
		{
			name:        "added_eof_newline_on_one_side_top_edit_on_other",
			base:        []byte("top\nmid1\nmid2\ntail"),
			ours:        []byte("TOP_OURS\nmid1\nmid2\ntail"),
			theirs:      []byte("top\nmid1\nmid2\ntail\n"),
			mustBeClean: true,
		},
		{
			name:        "crlf_disjoint_edits",
			base:        []byte("a\r\nb\r\nc\r\nd\r\ne\r\n"),
			ours:        []byte("A_OURS\r\nb\r\nc\r\nd\r\ne\r\n"),
			theirs:      []byte("a\r\nb\r\nc\r\nd\r\nE_THEIRS\r\n"),
			mustBeClean: true,
		},
		{
			name:        "empty_base_identical_insertions",
			base:        []byte(""),
			ours:        []byte("same1\nsame2\n"),
			theirs:      []byte("same1\nsame2\n"),
			mustBeClean: true,
		},
	}
	cases = append(cases, curated...)

	// 3. Deterministic PRNG generator producing 100 tricky non-binary 3-way scenarios:
	rng := rand.New(rand.NewPCG(20261230, 42))
	vocab := []string{
		"alpha\n", "beta\n", "gamma\n", "delta\n",
		"\treturn nil\n", "}\n", "\n", "\tif err != nil {\n",
		"    0,\n", "    },\n",
	}
	mutateLines := func(src []string, r *rand.Rand, tag string) []string {
		out := make([]string, 0, len(src)+8)
		numOps := 1 + r.IntN(4)
		opAt := make(map[int]int, numOps)
		for range numOps {
			if len(src) > 0 {
				opAt[r.IntN(len(src))] = 1 + r.IntN(3) // 1=replace, 2=delete, 3=insert-before
			}
		}
		for i, ln := range src {
			switch opAt[i] {
			case 1:
				if r.IntN(4) == 0 {
					// Occasional identical edit across both branches
					out = append(out, "SHARED_EDIT_"+vocab[i%len(vocab)])
				} else {
					out = append(out, fmt.Sprintf("%s_line_%d\n", tag, i))
				}
			case 2:
				// Delete line
			case 3:
				out = append(out, fmt.Sprintf("%s_ins_%d\n", tag, i), ln)
			default:
				out = append(out, ln)
			}
		}
		return out
	}

	for iter := range 100 {
		nLines := 12 + rng.IntN(90)
		if iter%10 == 0 {
			// Every 10th random case is a 550..700 line high-frequency boilerplate stress test!
			nLines = 550 + rng.IntN(150)
		}
		baseLines := make([]string, nLines)
		for i := range nLines {
			if iter%10 == 0 {
				baseLines[i] = vocab[8+(i%2)] // "    0,\n" and "    },\n"
			} else if rng.IntN(3) == 0 {
				baseLines[i] = fmt.Sprintf("unique_anchor_%d\n", i)
			} else {
				baseLines[i] = vocab[rng.IntN(len(vocab))]
			}
		}
		oursLines := mutateLines(baseLines, rng, "OURS")
		theirsLines := mutateLines(baseLines, rng, "THEIRS")
		if iter%7 == 0 && len(baseLines) > 0 && len(oursLines) > 0 && len(theirsLines) > 0 {
			// Strip trailing '\n' on all three to exercise missing-EOF-newline paths
			baseLines[len(baseLines)-1] = strings.TrimSuffix(baseLines[len(baseLines)-1], "\n")
			oursLines[len(oursLines)-1] = strings.TrimSuffix(oursLines[len(oursLines)-1], "\n")
			theirsLines[len(theirsLines)-1] = strings.TrimSuffix(theirsLines[len(theirsLines)-1], "\n")
		}
		cases = append(cases, mergeCase{
			name:   fmt.Sprintf("rand_%03d_lines_%d", iter, nLines),
			base:   []byte(strings.Join(baseLines, "")),
			ours:   []byte(strings.Join(oursLines, "")),
			theirs: []byte(strings.Join(theirsLines, "")),
		})
	}

	tmp := t.TempDir()
	fBase := filepath.Join(tmp, "base.txt")
	fOurs := filepath.Join(tmp, "ours.txt")
	fTheirs := filepath.Join(tmp, "theirs.txt")

	cleanMatches := 0
	for _, tc := range cases {
		if err := os.WriteFile(fBase, tc.base, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fOurs, tc.ours, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fTheirs, tc.theirs, 0o644); err != nil {
			t.Fatal(err)
		}

		cmd := exec.Command(gitBin, "merge-file", "-p", fOurs, fBase, fTheirs)
		gitOut, gitErr := cmd.Output()

		zmRes := zm.Merge3(tc.base, tc.ours, tc.theirs, zm.WithDetectMoves(false))
		if zmRes.Err != nil {
			t.Fatalf("%s: unexpected zm.Merge3 error: %v", tc.name, zmRes.Err)
		}

		if tc.mustBeClean && gitErr != nil {
			t.Fatalf("%s: expected git merge-file to exit 0, got %v", tc.name, gitErr)
		}

		if gitErr == nil {
			cleanMatches++
			if zmRes.HasConflicts {
				t.Fatalf("%s: git merge-file merged cleanly (0 conflicts), but zm.Merge3(--no-moves) had %d conflicts!\nzm:\n%s\ngit:\n%s",
					tc.name, zmRes.Conflicts, zmRes.Merged, gitOut)
			}
			if !bytes.Equal(zmRes.Merged, gitOut) {
				t.Fatalf("%s: clean merge output differed from git merge-file!\nzm:\n%q\ngit:\n%q",
					tc.name, zmRes.Merged, gitOut)
			}
			// Symmetry check on every clean zero-move merge:
			zmRev := zm.Merge3(tc.base, tc.theirs, tc.ours, zm.WithDetectMoves(false))
			if zmRev.HasConflicts || !bytes.Equal(zmRes.Merged, zmRev.Merged) {
				t.Fatalf("%s: reverse zero-move merge symmetry failed!", tc.name)
			}
		} else {
			var exitErr *exec.ExitError
			if !errors.As(gitErr, &exitErr) || exitErr.ExitCode() < 1 || exitErr.ExitCode() > 127 {
				t.Fatalf("%s: unexpected git merge-file failure: %v", tc.name, gitErr)
			}
		}
	}
	if cleanMatches < 35 {
		t.Fatalf("expected at least 35 clean merges across differential corpus, got %d", cleanMatches)
	}
}

func TestMultiLanguageMoveMergeCorpus(t *testing.T) {
	assertCleanSymmetric := func(t *testing.T, base, ours, theirs, want string, opts ...zm.Option) {
		t.Helper()
		m1 := zm.Merge3([]byte(base), []byte(ours), []byte(theirs), opts...)
		if m1.HasConflicts {
			t.Fatalf("forward merge had unexpected conflicts (%d):\n%s", m1.Conflicts, m1.Merged)
		}
		m2 := zm.Merge3([]byte(base), []byte(theirs), []byte(ours), opts...)
		if m2.HasConflicts {
			t.Fatalf("reverse merge had unexpected conflicts (%d):\n%s", m2.Conflicts, m2.Merged)
		}
		if !bytes.Equal(m1.Merged, m2.Merged) {
			t.Fatalf("clean merge asymmetry!\nforward:\n%s\nreverse:\n%s", m1.Merged, m2.Merged)
		}
		if string(m1.Merged) != want {
			t.Fatalf("merged output mismatch!\ngot:\n%s\nwant:\n%s", m1.Merged, want)
		}
	}

	// 1. Dual move to same anchor WITH blank separator lines + non-overlapping inner edits on both branches:
	t.Run("Go_dual_move_same_anchor_with_blank_separators_and_inner_edits", func(t *testing.T) {
		base := `package calc

func ComputeFee(cents int64) int64 {
	baseFee := int64(30)
	pct := cents * 29 / 1000
	total := baseFee + pct
	return total
}

func KeepFirst() int {
	return 1
}

func KeepSecond() int {
	return 2
}
`
		ours := `package calc

func KeepFirst() int {
	return 1
}

func KeepSecond() int {
	return 2
}

func ComputeFee(cents int64) int64 {
	baseFee := int64(35)
	pct := cents * 29 / 1000
	total := baseFee + pct
	return total
}
`
		theirs := `package calc

func KeepFirst() int {
	return 1
}

func KeepSecond() int {
	return 2
}

func ComputeFee(cents int64) int64 {
	baseFee := int64(30)
	pct := cents * 29 / 1000
	total := baseFee + pct
	return max(0, total)
}
`
		want := `package calc

func KeepFirst() int {
	return 1
}

func KeepSecond() int {
	return 2
}

func ComputeFee(cents int64) int64 {
	baseFee := int64(35)
	pct := cents * 29 / 1000
	total := baseFee + pct
	return max(0, total)
}
`
		assertCleanSymmetric(t, base, ours, theirs, want)
	})

	// 2. Move `func Foo` unchanged on ours vs delete `Foo` + add 60%-similar `func Bar` on theirs:
	// Must honor wholesale deletion of unedited `Foo` AND keep `Bar` with 0 false conflicts!
	t.Run("Go_move_Foo_unchanged_vs_delete_Foo_and_add_similar_Bar", func(t *testing.T) {
		foo := "func Foo(x int) int {\n\ta := x + 1\n\tb := a * 2\n\tc := b - 3\n\treturn c\n}\n"
		bar := "func Bar(x int) int {\n\ta := x + 1\n\tb := a * 2\n\td := b + 999\n\treturn d\n}\n"
		keep := "package p\n\nfunc Anchor1() int {\n\treturn 10\n}\n\nfunc Anchor2() int {\n\treturn 20\n}\n"

		base := "package p\n\n" + foo + "\nfunc Anchor1() int {\n\treturn 10\n}\n\nfunc Anchor2() int {\n\treturn 20\n}\n"
		ours := keep + "\n" + foo
		theirs := keep + "\n" + bar
		want := keep + "\n" + bar

		assertCleanSymmetric(t, base, ours, theirs, want)
	})

	// 3. Swapped function order `A, B -> B, A` where A and B are both edited across branches:
	t.Run("Go_swapped_function_order_both_edited", func(t *testing.T) {
		base := `package svc

func Alpha(x int) int {
	a := x + 1
	b := a * 2
	c := b - 3
	return c
}

func Beta(y int) int {
	p := y + 10
	q := p * 20
	r := q - 30
	return r
}
`
		// Ours swaps Alpha below Beta and updates Alpha's first line:
		ours := `package svc

func Beta(y int) int {
	p := y + 10
	q := p * 20
	r := q - 30
	return r
}

func Alpha(x int) int {
	a := x + 100
	b := a * 2
	c := b - 3
	return c
}
`
		// Theirs keeps Alpha, Beta order and updates Alpha's return line AND Beta's return line:
		theirs := `package svc

func Alpha(x int) int {
	a := x + 1
	b := a * 2
	c := b - 3
	return c + 1
}

func Beta(y int) int {
	p := y + 10
	q := p * 20
	r := q - 30
	return r + 2
}
`
		want := `package svc

func Beta(y int) int {
	p := y + 10
	q := p * 20
	r := q - 30
	return r + 2
}

func Alpha(x int) int {
	a := x + 100
	b := a * 2
	c := b - 3
	return c + 1
}
`
		assertCleanSymmetric(t, base, ours, theirs, want)
	})

	// 4. Go receiver methods (`func (s *Ledger) Reconcile(...)`):
	t.Run("Go_receiver_method_relocated_and_edited", func(t *testing.T) {
		base := `package ledger

type Ledger struct{ seq int64 }

func (l *Ledger) Reconcile(delta int64) (int64, error) {
	next := l.seq + delta
	if next < 0 {
		return 0, errUnderflow
	}
	l.seq = next
	return next, nil
}

func (l *Ledger) Current() int64 {
	return l.seq
}
`
		ours := `package ledger

type Ledger struct{ seq int64 }

func (l *Ledger) Current() int64 {
	return l.seq
}

func (l *Ledger) Reconcile(delta int64) (int64, error) {
	next := l.seq + delta
	if next < 0 || next > maxSeq {
		return 0, errUnderflow
	}
	l.seq = next
	return next, nil
}
`
		theirs := `package ledger

type Ledger struct{ seq int64 }

func (l *Ledger) Reconcile(delta int64) (int64, error) {
	next := l.seq + delta
	if next < 0 {
		return 0, errUnderflow
	}
	l.seq = next
	return l.seq, nil
}

func (l *Ledger) Current() int64 {
	return l.seq
}
`
		want := `package ledger

type Ledger struct{ seq int64 }

func (l *Ledger) Current() int64 {
	return l.seq
}

func (l *Ledger) Reconcile(delta int64) (int64, error) {
	next := l.seq + delta
	if next < 0 || next > maxSeq {
		return 0, errUnderflow
	}
	l.seq = next
	return l.seq, nil
}
`
		assertCleanSymmetric(t, base, ours, theirs, want)
	})

	// 5. Rust (`pub(crate) fn` and `impl Trait for A`):
	t.Run("Rust_pub_crate_fn_and_impl_Trait_for_Type", func(t *testing.T) {
		base := `use std::fmt;

pub struct Invoice {
    pub id: u64,
    pub cents: i64,
}

pub(crate) fn normalize_cents(raw: i64) -> i64 {
    let clamped = raw.max(0);
    let rounded = (clamped / 5) * 5;
    rounded
}

impl fmt::Display for Invoice {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let dollars = self.cents / 100;
        let rem = self.cents.abs() % 100;
        write!(f, "INV-{}: ${}.{:02}", self.id, dollars, rem)
    }
}

pub fn health_check() -> bool {
    true
}
`
		// Ours moves both `normalize_cents` and `impl fmt::Display for Invoice` below `health_check`,
		// and updates `raw.max(0)` -> `raw.clamp(0, 10_000_000)`:
		ours := `use std::fmt;

pub struct Invoice {
    pub id: u64,
    pub cents: i64,
}

pub fn health_check() -> bool {
    true
}

pub(crate) fn normalize_cents(raw: i64) -> i64 {
    let clamped = raw.clamp(0, 10_000_000);
    let rounded = (clamped / 5) * 5;
    rounded
}

impl fmt::Display for Invoice {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let dollars = self.cents / 100;
        let rem = self.cents.abs() % 100;
        write!(f, "INV-{}: ${}.{:02}", self.id, dollars, rem)
    }
}
`
		// Theirs edits `write!` inside `impl fmt::Display for Invoice` in its original place:
		theirs := `use std::fmt;

pub struct Invoice {
    pub id: u64,
    pub cents: i64,
}

pub(crate) fn normalize_cents(raw: i64) -> i64 {
    let clamped = raw.max(0);
    let rounded = (clamped / 5) * 5;
    rounded
}

impl fmt::Display for Invoice {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let dollars = self.cents / 100;
        let rem = self.cents.abs() % 100;
        write!(f, "INVOICE #{}: ${}.{:02}", self.id, dollars, rem)
    }
}

pub fn health_check() -> bool {
    true
}
`
		want := `use std::fmt;

pub struct Invoice {
    pub id: u64,
    pub cents: i64,
}

pub fn health_check() -> bool {
    true
}

pub(crate) fn normalize_cents(raw: i64) -> i64 {
    let clamped = raw.clamp(0, 10_000_000);
    let rounded = (clamped / 5) * 5;
    rounded
}

impl fmt::Display for Invoice {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let dollars = self.cents / 100;
        let rem = self.cents.abs() % 100;
        write!(f, "INVOICE #{}: ${}.{:02}", self.id, dollars, rem)
    }
}
`
		assertCleanSymmetric(t, base, ours, theirs, want)
	})

	// 6. Python (`@decorator` + `def`):
	t.Run("Python_decorator_and_def_relocated_and_edited", func(t *testing.T) {
		base := `@router.post("/v1/refund")
@require_scope("payments:write")
def issue_refund(order_id: str, amount: int) -> dict:
    if amount <= 0:
        raise ValueError("amount must be positive")
    tx = gateway.refund(order_id, amount)
    return {"ok": True, "tx": tx}


def ping() -> str:
    return "pong"
`
		ours := `def ping() -> str:
    return "pong"


@router.post("/v1/refund")
@require_scope("payments:write")
def issue_refund(order_id: str, amount: int) -> dict:
    if amount <= 0 or amount > 500_000:
        raise ValueError("amount must be positive")
    tx = gateway.refund(order_id, amount)
    return {"ok": True, "tx": tx}
`
		theirs := `@router.post("/v1/refund")
@require_scope("payments:write")
def issue_refund(order_id: str, amount: int) -> dict:
    if amount <= 0:
        raise ValueError("amount must be positive")
    tx = gateway.refund(order_id, amount)
    return {"ok": True, "tx": tx, "order_id": order_id}


def ping() -> str:
    return "pong"
`
		want := `def ping() -> str:
    return "pong"


@router.post("/v1/refund")
@require_scope("payments:write")
def issue_refund(order_id: str, amount: int) -> dict:
    if amount <= 0 or amount > 500_000:
        raise ValueError("amount must be positive")
    tx = gateway.refund(order_id, amount)
    return {"ok": True, "tx": tx, "order_id": order_id}
`
		assertCleanSymmetric(t, base, ours, theirs, want)
	})

	// 7. TypeScript (`export async function`):
	t.Run("TypeScript_export_async_function_relocated_and_edited", func(t *testing.T) {
		base := `export interface Profile {
  id: string;
  tier: string;
}

export async function fetchCustomerProfile(id: string): Promise<Profile> {
  if (!id) {
    throw new Error("missing customer id");
  }
  const res = await fetch("/api/customers/" + id);
  return (await res.json()) as Profile;
}

export function isEnterprise(p: Profile): boolean {
  return p.tier === "enterprise";
}
`
		ours := `export interface Profile {
  id: string;
  tier: string;
}

export function isEnterprise(p: Profile): boolean {
  return p.tier === "enterprise";
}

export async function fetchCustomerProfile(id: string): Promise<Profile> {
  if (!id.trim()) {
    throw new Error("missing customer id");
  }
  const res = await fetch("/api/customers/" + id);
  return (await res.json()) as Profile;
}
`
		theirs := `export interface Profile {
  id: string;
  tier: string;
}

export async function fetchCustomerProfile(id: string): Promise<Profile> {
  if (!id) {
    throw new Error("missing customer id");
  }
  const res = await fetch("/api/v2/customers/" + encodeURIComponent(id));
  return (await res.json()) as Profile;
}

export function isEnterprise(p: Profile): boolean {
  return p.tier === "enterprise";
}
`
		want := `export interface Profile {
  id: string;
  tier: string;
}

export function isEnterprise(p: Profile): boolean {
  return p.tier === "enterprise";
}

export async function fetchCustomerProfile(id: string): Promise<Profile> {
  if (!id.trim()) {
    throw new Error("missing customer id");
  }
  const res = await fetch("/api/v2/customers/" + encodeURIComponent(id));
  return (await res.json()) as Profile;
}
`
		assertCleanSymmetric(t, base, ours, theirs, want)
	})

	// 8. Dependent nested move symmetry (`Guest` moved inside `Host` + edited on A, `Host` moved to top + `Guest` edited in-place on B):
	t.Run("Dependent_nested_Host_Guest_move_symmetry", func(t *testing.T) {
		var fillerSb strings.Builder
		for i := range 15 {
			fillerSb.WriteString("var pad")
			fillerSb.WriteByte(byte('A' + i))
			fillerSb.WriteString(" = 1\n")
		}
		filler := fillerSb.String()
		hostBase := "func Host(a int) int {\n\tr := a * 2\n\ts := r + 1\n\treturn s\n}\n"
		guestBase := "func Guest(b int) int {\n\tv := b + 10\n\tw := v * 3\n\treturn w\n}\n"
		base := filler + hostBase + filler + guestBase

		guestEditA := "func Guest(b int) int {\n\tv := b + 20\n\tw := v * 3\n\treturn w\n}\n"
		branchA := filler + "func Host(a int) int {\n\tr := a * 2\n" + guestEditA + "\ts := r + 1\n\treturn s\n}\n" + filler

		guestEditB := "func Guest(b int) int {\n\tv := b + 10\n\tw := v * 3\n\treturn w + 1\n}\n"
		branchB := hostBase + filler + filler + guestEditB

		guestMerged := "func Guest(b int) int {\n\tv := b + 20\n\tw := v * 3\n\treturn w + 1\n}\n"
		want := "func Host(a int) int {\n\tr := a * 2\n" + guestMerged + "\ts := r + 1\n\treturn s\n}\n" + filler + filler
		assertCleanSymmetric(t, base, branchA, branchB, want)
	})

	// 9. Qualified Rust trait impl (`impl fmt::Display for Invoice` vs `impl fmt::Debug for Receipt`) must NOT cross-graft:
	t.Run("Rust_qualified_trait_impl_mismatch_conflicts", func(t *testing.T) {
		filler := "const K0: i32 = 0;\nconst K1: i32 = 1;\nconst K2: i32 = 2;\nconst K3: i32 = 3;\nconst K4: i32 = 4;\n"
		dispV1 := "impl fmt::Display for Invoice {\n    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {\n        let cents = self.total;\n        write!(f, \"inv:{}\", cents)\n    }\n}\n"
		dispV2 := "impl fmt::Display for Invoice {\n    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {\n        let cents = self.total + 1;\n        write!(f, \"inv:{}\", cents)\n    }\n}\n"
		dbgOther := "impl fmt::Debug for Receipt {\n    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {\n        let cents = self.total;\n        write!(f, \"rcpt:{}\", cents)\n    }\n}\n"
		base := []byte(filler + dispV1 + filler)
		ours := []byte(filler + filler + dbgOther)
		theirs := []byte(filler + dispV2 + filler)

		m1 := zm.Merge3(base, ours, theirs)
		m2 := zm.Merge3(base, theirs, ours)
		if !m1.HasConflicts || !m2.HasConflicts {
			t.Fatalf("expected modify/delete conflict on mismatched qualified Rust trait impls, got m1=%v m2=%v", m1.HasConflicts, m2.HasConflicts)
		}
	})
}
