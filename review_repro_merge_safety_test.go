package zm_test

// Regression tests for the findings from the December 2026 correctness review (zm at
// v0.2.1) that bear on the "Semantic Merge Safety" section of SECURITY.md.

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/townsendmerino/zm"
)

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

func TestRandomTwinFunctionReorderPreservesEditDecl(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261230, 0x7a6d31))

	type declSpec struct {
		name string
		text string
		body []string
	}

	makeBody := func(seedID, nLines int) []string {
		lines := make([]string, nLines)
		for i := range nLines {
			lines[i] = fmt.Sprintf("\tv%d := computeStep(%d, %d, a, b)\n", i, seedID, i)
		}
		lines = append(lines, "\treturn 0\n")
		return lines
	}

	renderDecl := func(name string, withComment bool, body []string) string {
		var sb strings.Builder
		if withComment {
			fmt.Fprintf(&sb, "// %s processes input.\n", name)
		}
		fmt.Fprintf(&sb, "func %s(a, b int) int {\n", name)
		for _, ln := range body {
			sb.WriteString(ln)
		}
		sb.WriteString("}\n")
		return sb.String()
	}

	for trial := range 200 {
		numDecls := 3 + rng.IntN(4) // 3..6 top-level functions
		numTwins := 2 + rng.IntN(min(2, numDecls-1))
		twinBody := makeBody(1000+trial, 3+rng.IntN(8))

		specs := make([]declSpec, numDecls)
		for i := range numDecls {
			name := fmt.Sprintf("Func%02d_%d", i, trial)
			var body []string
			if i < numTwins {
				body = slices.Clone(twinBody)
			} else {
				body = makeBody(i*17+trial, 2+rng.IntN(6))
			}
			specs[i] = declSpec{
				name: name,
				text: renderDecl(name, rng.IntN(2) == 0, body),
				body: body,
			}
		}

		permBase := rng.Perm(numDecls)
		permReorder := slices.Clone(permBase)
		for slices.Equal(permReorder, permBase) {
			rng.Shuffle(len(permReorder), func(i, j int) { permReorder[i], permReorder[j] = permReorder[j], permReorder[i] })
		}

		buildFile := func(perm []int, overrideIdx int, overrideText string) string {
			parts := []string{"package randdemo\n"}
			for _, idx := range perm {
				if idx == overrideIdx {
					parts = append(parts, overrideText)
				} else {
					parts = append(parts, specs[idx].text)
				}
			}
			return strings.Join(parts, "\n")
		}

		targetIdx := rng.IntN(numDecls)
		targetSpec := specs[targetIdx]
		editLine := rng.IntN(len(targetSpec.body) - 1) // keep final `return 0` so deletion leaves valid body
		editedBody := slices.Clone(targetSpec.body)
		isPureDeletion := false
		deletedLineTrim := strings.TrimSpace(targetSpec.body[editLine])
		switch rng.IntN(4) {
		case 0: // modify line
			editedBody[editLine] = strings.TrimSuffix(editedBody[editLine], "\n") + " // edited_marker\n"
		case 1: // insert line
			editedBody = slices.Insert(editedBody, editLine, "\t_ = 42 // edited_marker\n")
		case 2: // replace line with marker
			editedBody[editLine] = "\tif a < 0 { return -1 } // edited_marker\n"
		case 3: // pure line deletion inside body
			editedBody = slices.Delete(editedBody, editLine, editLine+1)
			isPureDeletion = true
		}
		editedDeclText := renderDecl(targetSpec.name, strings.HasPrefix(targetSpec.text, "//"), editedBody)

		baseStr := buildFile(permBase, -1, "")
		reorderStr := buildFile(permReorder, -1, "")
		editStr := buildFile(permBase, targetIdx, editedDeclText)

		convert := func(s string) []byte {
			switch trial % 3 {
			case 1:
				return []byte(strings.ReplaceAll(s, "\n", "\r\n"))
			case 2:
				return []byte(strings.TrimSuffix(s, "\n"))
			default:
				return []byte(s)
			}
		}
		bBytes, rBytes, eBytes := convert(baseStr), convert(reorderStr), convert(editStr)

		for _, detectMoves := range []bool{true, false} {
			opts := []zm.Option{zm.WithDetectMoves(detectMoves)}
			mFwd := zm.Merge3(bBytes, rBytes, eBytes, opts...)
			mRev := zm.Merge3(bBytes, eBytes, rBytes, opts...)
			if mFwd.Err != nil || mRev.Err != nil {
				t.Fatalf("trial %d (moves=%v): err fwd=%v rev=%v", trial, detectMoves, mFwd.Err, mRev.Err)
			}
			if mFwd.HasConflicts != mRev.HasConflicts {
				t.Fatalf("trial %d (moves=%v): conflict asymmetry fwd=%v rev=%v", trial, detectMoves, mFwd.HasConflicts, mRev.HasConflicts)
			}
			if !mFwd.HasConflicts {
				if !bytes.Equal(mFwd.Merged, mRev.Merged) {
					t.Fatalf("trial %d (moves=%v): clean merge asymmetry", trial, detectMoves)
				}
				if isPureDeletion {
					inTarget := reproFuncsContaining(mFwd.Merged, deletedLineTrim)
					if slices.Contains(inTarget, targetSpec.name) {
						t.Fatalf("trial %d (moves=%v): deleted line %q still present in target %s\nmerged:\n%s",
							trial, detectMoves, deletedLineTrim, targetSpec.name, mFwd.Merged)
					}
					if targetIdx < numTwins {
						for twinIdx := range numTwins {
							if twinIdx != targetIdx && !slices.Contains(inTarget, specs[twinIdx].name) {
								t.Fatalf("trial %d (moves=%v): deletion meant for %s was wrongly applied to twin %s!\nmerged:\n%s",
									trial, detectMoves, targetSpec.name, specs[twinIdx].name, mFwd.Merged)
							}
						}
					}
				} else {
					got := reproFuncsContaining(mFwd.Merged, "// edited_marker")
					if !slices.Equal(got, []string{targetSpec.name}) {
						t.Fatalf("trial %d (moves=%v): clean merge placed edit in %v, want [%s]\nbase:\n%s\nreordered:\n%s\nedited:\n%s\nmerged:\n%s",
							trial, detectMoves, got, targetSpec.name, baseStr, reorderStr, editStr, mFwd.Merged)
					}
				}
			}
		}
	}

	// Symmetry regression: coincident pure deletion at EOF when one side deleted an unclosed top-level declaration header.
	symBase := []byte("line1\nfunc m() {\n\n\tb := 2\n0")
	symOurs := []byte("line1\n\n\n\tb := 2\n")
	symTheirs := []byte("func m() {\n\n\tb := 2\n")
	m1 := zm.Merge3(symBase, symOurs, symTheirs)
	m2 := zm.Merge3(symBase, symTheirs, symOurs)
	if m1.HasConflicts != m2.HasConflicts || (!m1.HasConflicts && !bytes.Equal(m1.Merged, m2.Merged)) {
		t.Fatalf("coincident deletion decl-check asymmetry: fwd=%v rev=%v", m1.HasConflicts, m2.HasConflicts)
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

func TestRandomTwoDifferentReordersDoNotSilentlyDropOne(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261230, 0x7a6d32))

	extractFuncOrder := func(src []byte) []string {
		var order []string
		for _, line := range strings.Split(strings.ReplaceAll(string(src), "\r\n", "\n"), "\n") {
			if rest, ok := strings.CutPrefix(line, "func "); ok {
				name, _, _ := strings.Cut(rest, "(")
				order = append(order, name)
			}
		}
		return order
	}

	isContainedReorder := func(n int, posSub, posSuper []int) bool {
		invSub := func(a, b int) bool {
			if a == b {
				return false
			}
			if a < b {
				return posSub[a] > posSub[b]
			}
			return posSub[b] > posSub[a]
		}
		invSuper := func(a, b int) bool {
			if a == b {
				return false
			}
			if a < b {
				return posSuper[a] > posSuper[b]
			}
			return posSuper[b] > posSuper[a]
		}
		for i := range n {
			for j := i + 1; j < n; j++ {
				if invSub(i, j) && !invSuper(i, j) {
					return false
				}
			}
		}
		for u := range n {
			for v := range n {
				if u == v || !invSuper(u, v) || invSub(u, v) {
					continue
				}
				for w := range n {
					if w == u || w == v {
						continue
					}
					if invSub(u, w) && !invSub(v, w) && !invSuper(v, w) {
						return false
					}
				}
			}
		}
		return true
	}

	for trial := range 300 {
		numFuncs := 4 + rng.IntN(4) // 4..7 functions
		names := make([]string, numFuncs)
		blocks := make([]string, numFuncs)
		for i := range numFuncs {
			name := fmt.Sprintf("Fn%d_%02d", trial, i)
			names[i] = name
			var sb strings.Builder
			if rng.IntN(2) == 0 {
				fmt.Fprintf(&sb, "// %s performs step %d.\n", name, i)
			}
			fmt.Fprintf(&sb, "func %s(a, b int) int {\n", name)
			nBody := 2 + rng.IntN(5)
			for k := range nBody {
				fmt.Fprintf(&sb, "\tv%d := op_%s_%d(a, b)\n", k, name, k)
			}
			sb.WriteString("\treturn 0\n}\n")
			blocks[i] = sb.String()
		}

		makePerm := func(mode int) []int {
			p := make([]int, numFuncs)
			for i := range numFuncs {
				p[i] = i
			}
			switch mode {
			case 0: // adjacent swap
				idx := rng.IntN(numFuncs - 1)
				p[idx], p[idx+1] = p[idx+1], p[idx]
			case 1: // single element moved to a different index
				from := rng.IntN(numFuncs)
				to := rng.IntN(numFuncs - 1)
				if to >= from {
					to++
				}
				val := p[from]
				p = slices.Delete(p, from, from+1)
				p = slices.Insert(p, to, val)
			default: // general shuffle
				for {
					rng.Shuffle(numFuncs, func(i, j int) { p[i], p[j] = p[j], p[i] })
					isIdent := true
					for i := range numFuncs {
						if p[i] != i {
							isIdent = false
							break
						}
					}
					if !isIdent {
						break
					}
				}
			}
			return p
		}

		permBase := make([]int, numFuncs)
		for i := range numFuncs {
			permBase[i] = i
		}
		permOurs := makePerm(trial % 3)
		var permTheirs []int
		for {
			permTheirs = makePerm((trial/3 + 1) % 3)
			if !slices.Equal(permTheirs, permBase) && !slices.Equal(permTheirs, permOurs) {
				break
			}
		}

		render := func(perm []int) []byte {
			parts := make([]string, 0, numFuncs+1)
			parts = append(parts, "package reorderprop\n")
			for _, idx := range perm {
				parts = append(parts, blocks[idx])
			}
			s := strings.Join(parts, "\n")
			switch trial % 3 {
			case 1:
				s = strings.ReplaceAll(s, "\n", "\r\n")
			case 2:
				s = strings.TrimSuffix(s, "\n")
			}
			return []byte(s)
		}

		bBytes := render(permBase)
		oBytes := render(permOurs)
		tBytes := render(permTheirs)

		posOfPerm := func(perm []int) []int {
			pos := make([]int, numFuncs)
			for p, id := range perm {
				pos[id] = p
			}
			return pos
		}
		posO := posOfPerm(permOurs)
		posT := posOfPerm(permTheirs)

		for _, detectMoves := range []bool{true, false} {
			opts := []zm.Option{zm.WithDetectMoves(detectMoves)}
			mFwd := zm.Merge3(bBytes, oBytes, tBytes, opts...)
			mRev := zm.Merge3(bBytes, tBytes, oBytes, opts...)
			if mFwd.Err != nil || mRev.Err != nil {
				t.Fatalf("trial %d (moves=%v): err fwd=%v rev=%v", trial, detectMoves, mFwd.Err, mRev.Err)
			}
			if mFwd.HasConflicts != mRev.HasConflicts {
				t.Fatalf("trial %d (moves=%v): conflict asymmetry fwd=%v rev=%v\nours=%v theirs=%v",
					trial, detectMoves, mFwd.HasConflicts, mRev.HasConflicts, permOurs, permTheirs)
			}
			if mFwd.HasConflicts {
				continue
			}
			if !bytes.Equal(mFwd.Merged, mRev.Merged) {
				t.Fatalf("trial %d (moves=%v): clean merge asymmetry\nours=%v theirs=%v",
					trial, detectMoves, permOurs, permTheirs)
			}

			gotNames := extractFuncOrder(mFwd.Merged)
			if len(gotNames) != numFuncs {
				t.Fatalf("trial %d (moves=%v): clean merge has %d funcs (%v), want %d",
					trial, detectMoves, len(gotNames), gotNames, numFuncs)
			}
			posM := make([]int, numFuncs)
			for i := range numFuncs {
				posM[i] = -1
			}
			for p, nm := range gotNames {
				idx := slices.Index(names, nm)
				if idx < 0 || posM[idx] >= 0 {
					t.Fatalf("trial %d (moves=%v): duplicate or unknown func %q in %v", trial, detectMoves, nm, gotNames)
				}
				posM[idx] = p
			}

			// 1. Unanimity: merged must never invert a pair that neither ours nor theirs inverted.
			for i := range numFuncs {
				for j := i + 1; j < numFuncs; j++ {
					if posM[i] > posM[j] && posO[i] < posO[j] && posT[i] < posT[j] {
						t.Fatalf("trial %d (moves=%v): unrequested inversion (%d,%d) in merged=%v (ours=%v theirs=%v)",
							trial, detectMoves, i, j, gotNames, permOurs, permTheirs)
					}
				}
			}

			// 2. If merged equals one side's file byte-for-byte, the other side's reorder must be genuinely contained in it.
			if bytes.Equal(mFwd.Merged, oBytes) && !isContainedReorder(numFuncs, posT, posO) {
				t.Fatalf("trial %d (moves=%v): clean merge equals ours (%v), dropping non-contained theirs (%v)",
					trial, detectMoves, permOurs, permTheirs)
			}
			if bytes.Equal(mFwd.Merged, tBytes) && !isContainedReorder(numFuncs, posO, posT) {
				t.Fatalf("trial %d (moves=%v): clean merge equals theirs (%v), dropping non-contained ours (%v)",
					trial, detectMoves, permTheirs, permOurs)
			}
		}
	}
}
