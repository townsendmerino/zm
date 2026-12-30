package main

// Reproductions of open findings from the December 2026 correctness review (zm at v0.2.1).
// Each test asserts the behavior the review recommends, so it fails until its finding is
// fixed. They are skipped by default so the suite stays green; run them with
//
//	ZM_REVIEW_REPRO=1 go test -run TestRepro ./...
//
// When a finding is fixed, delete the reviewRepro call at the top of its test and the test
// becomes an ordinary regression test.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func reviewRepro(t *testing.T, finding string) {
	t.Helper()
	if os.Getenv("ZM_REVIEW_REPRO") == "" {
		t.Skipf("reproduces open review finding %s; set ZM_REVIEW_REPRO=1 to run it", finding)
	}
}

func reproWrite(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// zm-3. As a git merge driver zm is run as `zm merge --git-driver %O %A %B`, and git puts
// the three versions in temporary files named .merge_file_XXXXXX. With no -L given, zm
// labels the conflict markers with the paths of the ours and theirs files, so a conflict in
// the working tree reads
//
//	<<<<<<< .merge_file_UaBpvj
//	...
//	>>>>>>> .merge_file_Jgw2b6
//
// and nothing says which side is which. In --git-driver mode the default labels should be
// the sides' names, or the documented driver line should pass -L. The run with explicit
// labels is the control and passes today.
func TestReproGitDriverConflictMarkersNameTheSides(t *testing.T) {
	reviewRepro(t, "zm-3")

	dir := t.TempDir()
	const oursText = "one\ntwo, changed by ours\nthree\n"
	base := reproWrite(t, dir, ".merge_file_a1B2c3", "one\ntwo\nthree\n")
	ours := reproWrite(t, dir, ".merge_file_d4E5f6", oursText)
	theirs := reproWrite(t, dir, ".merge_file_g7H8i9", "one\ntwo, changed by theirs\nthree\n")

	markerLines := func(args ...string) []string {
		t.Helper()
		if err := os.WriteFile(ours, []byte(oursText), 0o644); err != nil {
			t.Fatal(err)
		}
		code, _, stderr := runCLI(args...)
		if code != 1 {
			t.Fatalf("zm %s: exit %d, %s; want 1 for a conflict", strings.Join(args[:2], " "), code, stderr)
		}
		merged, err := os.ReadFile(ours)
		if err != nil {
			t.Fatal(err)
		}
		var lines []string
		for _, line := range strings.Split(string(merged), "\n") {
			if strings.HasPrefix(line, "<<<<<<<") || strings.HasPrefix(line, "|||||||") || strings.HasPrefix(line, ">>>>>>>") {
				lines = append(lines, line)
			}
		}
		if len(lines) < 2 {
			t.Fatalf("no conflict markers in the merged file:\n%s", merged)
		}
		return lines
	}

	control := markerLines("merge", "--git-driver", "-L", "ours", "-L", "base", "-L", "theirs", base, ours, theirs)
	if control[0] != "<<<<<<< ours" || control[len(control)-1] != ">>>>>>> theirs" {
		t.Fatalf("control: with -L the markers are %q", control)
	}

	for _, line := range markerLines("merge", "--git-driver", base, ours, theirs) {
		if strings.Contains(line, ".merge_file_") {
			t.Errorf("conflict marker is labeled with git's temporary file: %q", line)
		}
	}
}

// Listed in the review under zj-6, which covers both tools. Errors that come from the
// package already start with "zm: ", and the command puts its own prefix in front, so the
// user sees "zm merge: zm: memory limit exceeded" and "zm: zm: corrupt or mismatched patch".
func TestReproErrorMessagesCarryThePrefixOnce(t *testing.T) {
	reviewRepro(t, "zj-6")

	dir := t.TempDir()
	a := reproWrite(t, dir, "a.txt", "one\ntwo\nthree\n")
	b := reproWrite(t, dir, "b.txt", "one\n2\nthree\n")
	for _, args := range [][]string{
		{"merge", "--max-memory", "1", a, a, b},
		{"diff", "--max-memory", "1", a, b},
		{"create-patch", "--max-memory", "1", a, b},
		{"apply", a, b}, // b is not a patch
	} {
		code, _, stderr := runCLI(args...)
		if code == 0 {
			t.Fatalf("zm %s: exit 0, want an error", args[0])
		}
		if strings.Contains(stderr, ": zm: ") {
			t.Errorf("%s prints %q", args[0], strings.TrimSpace(stderr))
		}
	}
}
