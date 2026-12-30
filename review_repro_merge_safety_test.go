package zm_test

// Reproductions of two open findings from the December 2026 correctness review (zm at
// v0.2.1) that bear on the "Semantic Merge Safety" section of SECURITY.md. Each test asserts
// the behavior the review recommends, so it fails until its finding is fixed. They are
// skipped by default so the suite stays green; run them with
//
//	ZM_REVIEW_REPRO=1 go test -run TestRepro ./...
//
// When a finding is fixed, delete the reviewRepro call at the top of its test and
// the test becomes an ordinary regression test.

import (
	"bytes"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/townsendmerino/zm"
)

func reviewRepro(t *testing.T, finding string) {
	t.Helper()
	if os.Getenv("ZM_REVIEW_REPRO") == "" {
		t.Skipf("reproduces open review finding %s; set ZM_REVIEW_REPRO=1 to run it", finding)
	}
}

// reproFuncsContaining returns the names of the top-level functions whose lines contain marker.
func reproFuncsContaining(src []byte, marker string) []string {
	var names []string
	current := "(before the first function)"
	for _, line := range strings.Split(string(src), "\n") {
		if rest, ok := strings.CutPrefix(line, "func "); ok {
			current, _, _ = strings.Cut(rest, "(")
		}
		if strings.Contains(line, marker) {
			names = append(names, current)
		}
	}
	return names
}

// zm-1. When two functions have identical bodies and one side's reorder changes which of
// them comes first, the line diff can keep the two bodies matched where they are and treat
// the lines around them as the ones that moved. The other side's edit to one body is then
// merged at that body's old position, which is now under the other function's header. The
// merge is reported clean: the fix is in the look-alike, and the function that was meant to
// change is as it was. Nothing checks which declaration an edited line ends up in.
//
// With LF line endings `git merge-file` reports a conflict for each of the first four cases,
// and `zm merge --no-moves` gives the same wrong result as the default, so move transport is
// not what does it. A clean merge must leave each side's edit in the function it was made
// in; a conflict is also an acceptable answer. The two control cases, where the twins keep
// their order, pass today.
func TestReproEditStaysInTheFunctionItWasMadeIn(t *testing.T) {
	reviewRepro(t, "zm-1")

	const (
		header = "package demo\n\nimport \"fmt\"\n\n"
		pre0   = "// Pre0 handles a case.\nfunc Pre0(a, b int) int {\n\tp0 := other0(a)\n\treturn 0\n}\n"
		body   = "\tx0 := step0(a, b)\n\tif a > 1 {\n\t\ta += 1\n\t}\n\n\treturn 0\n}\n"
		handle = "// Handle handles a case.\nfunc Handle(a, b int) int {\n" + body
		twin   = "// HandleCopy is a copy.\nfunc HandleCopy(a, b int) int {\n" + body
	)
	file := func(funcs ...string) string { return header + strings.Join(funcs, "\n") }
	fix := func(fn string) string {
		return strings.Replace(fn, "x0 := step0(a, b)", "x0 := step0(a, b) // fixed", 1)
	}
	base := file(pre0, handle, twin)

	cases := []struct {
		name      string
		reordered string // one side only reorders the functions
		edited    string // the other side only edits one line
		fixedIn   string // the function that line is in
	}{
		{"HandleCopy moved to the top, fix made in Handle", file(twin, pre0, handle), file(pre0, fix(handle), twin), "Handle"},
		{"HandleCopy moved to the top, fix made in HandleCopy", file(twin, pre0, handle), file(pre0, handle, fix(twin)), "HandleCopy"},
		{"Handle moved to the end, fix made in Handle", file(pre0, twin, handle), file(pre0, fix(handle), twin), "Handle"},
		{"Handle moved to the end, fix made in HandleCopy", file(pre0, twin, handle), file(pre0, handle, fix(twin)), "HandleCopy"},
		{"Handle moved to the top, fix made in Handle (control)", file(handle, pre0, twin), file(pre0, fix(handle), twin), "Handle"},
		{"Pre0 moved to the end, fix made in Handle (control)", file(handle, twin, pre0), file(pre0, fix(handle), twin), "Handle"},
	}
	lineEndings := []struct {
		name    string
		convert func(string) []byte
	}{
		{"LF", func(s string) []byte { return []byte(s) }},
		{"CRLF", func(s string) []byte { return []byte(strings.ReplaceAll(s, "\n", "\r\n")) }},
		{"no final newline", func(s string) []byte { return []byte(strings.TrimSuffix(s, "\n")) }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, le := range lineEndings {
				b, reordered, edited := le.convert(base), le.convert(tc.reordered), le.convert(tc.edited)
				for _, sides := range []struct {
					name         string
					ours, theirs []byte
				}{
					{"reorder is ours", reordered, edited},
					{"reorder is theirs", edited, reordered},
				} {
					res := zm.Merge3(b, sides.ours, sides.theirs)
					if res.Err != nil {
						t.Fatalf("%s, %s: %v", le.name, sides.name, res.Err)
					}
					if res.HasConflicts {
						continue
					}
					if got := reproFuncsContaining(res.Merged, "// fixed"); !slices.Equal(got, []string{tc.fixedIn}) {
						t.Errorf("%s, %s: clean merge with the fix in %v; it was made in %s", le.name, sides.name, got, tc.fixedIn)
					}
				}
			}
		})
	}
}

// zm-2. SECURITY.md says a block that the two sides move to different places raises a
// conflict, and it does when both moves are far. When one side's move is a swap with a
// neighbor, the diff can record it as the neighbor moving, so the two sides appear to move
// different blocks. The merge is then clean and is byte for byte one side's file: the other
// side's reorder is dropped without a word. No function is lost or duplicated.
//
// Below, each letter is one function (Alpha, Beta, Gamma, Delta, Epsilon, Zeta) and each
// side only reorders them. When both sides changed the file and the changes differ, a clean
// result that equals one side's file has thrown the other side's change away; the answer
// should be a conflict, or an order that honors both. The three control cases conflict today.
func TestReproTwoDifferentReordersAreNotMergedByDroppingOne(t *testing.T) {
	reviewRepro(t, "zm-2")

	names := map[byte]string{'A': "Alpha", 'B': "Beta", 'G': "Gamma", 'D': "Delta", 'E': "Epsilon", 'Z': "Zeta"}
	fn := func(name string) string {
		var b strings.Builder
		fmt.Fprintf(&b, "// %s does one thing.\nfunc %s(a, b int) int {\n", name, name)
		for i := range 3 {
			fmt.Fprintf(&b, "\tv%d := %sStep%d(a, b)\n", i, strings.ToLower(name), i)
		}
		b.WriteString("\treturn 0\n}\n")
		return b.String()
	}
	file := func(order string) []byte {
		parts := []string{"package demo\n"}
		for i := range len(order) {
			parts = append(parts, fn(names[order[i]]))
		}
		return []byte(strings.Join(parts, "\n"))
	}

	cases := []struct{ base, ours, theirs string }{
		{"ABGD", "BAGD", "AGDB"},       // Beta before Alpha; Beta to the end
		{"ABGD", "BAGD", "AGBD"},       // Beta before Alpha; Beta after Gamma
		{"ABGDEZ", "BAGDEZ", "AGDEZB"}, // the same as the first, in a longer file
		{"ABGDEZ", "AGDEBZ", "BAGDEZ"}, // Beta after Epsilon; Beta before Alpha
		{"AGBDEZ", "ABGDEZ", "AGDBEZ"}, // Beta up one place; Beta down one place
		// Controls: both moves are far enough to be seen as Beta moving.
		{"ABGD", "AGBD", "AGDB"},
		{"ABGDEZ", "AGDBEZ", "AGDEZB"},
		{"AGDBEZ", "BAGDEZ", "AGDEZB"},
	}
	for _, tc := range cases {
		base := file(tc.base)
		for _, sides := range [][2]string{{tc.ours, tc.theirs}, {tc.theirs, tc.ours}} {
			ours, theirs := file(sides[0]), file(sides[1])
			res := zm.Merge3(base, ours, theirs)
			if res.Err != nil {
				t.Fatalf("base %s, ours %s, theirs %s: %v", tc.base, sides[0], sides[1], res.Err)
			}
			if res.HasConflicts {
				continue
			}
			switch {
			case bytes.Equal(res.Merged, ours):
				t.Errorf("base %s, ours %s, theirs %s: clean merge is ours' file unchanged; theirs' reorder was dropped", tc.base, sides[0], sides[1])
			case bytes.Equal(res.Merged, theirs):
				t.Errorf("base %s, ours %s, theirs %s: clean merge is theirs' file unchanged; ours' reorder was dropped", tc.base, sides[0], sides[1])
			}
		}
	}
}
