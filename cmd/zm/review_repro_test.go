package main

// Regression tests for the findings from the December 2026 correctness review (zm at v0.2.1).

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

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
	defMarkers := markerLines("merge", "--git-driver", base, ours, theirs)
	if defMarkers[0] != "<<<<<<< ours" || defMarkers[len(defMarkers)-1] != ">>>>>>> theirs" {
		t.Errorf("default --git-driver markers = %q, want [\"<<<<<<< ours\", \">>>>>>> theirs\"]", defMarkers)
	}
}

func TestGitDriverLivePercentXSYLabels(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found on PATH")
	}
	verOut, err := exec.Command(gitPath, "--version").CombinedOutput()
	if err != nil {
		t.Skipf("git --version failed: %v", err)
	}
	// Git 2.44+ supports %S, %X, %Y custom merge driver label placeholders.
	var maj, min int
	if !strings.HasPrefix(string(verOut), "git version ") {
		t.Skipf("unexpected git --version: %q", string(verOut))
	}
	fields := strings.Split(strings.Fields(string(verOut))[2], ".")
	if len(fields) >= 2 {
		for _, ch := range fields[0] {
			if ch >= '0' && ch <= '9' {
				maj = maj*10 + int(ch-'0')
			}
		}
		for _, ch := range fields[1] {
			if ch >= '0' && ch <= '9' {
				min = min*10 + int(ch-'0')
			} else {
				break
			}
		}
	}
	if maj < 2 || (maj == 2 && min < 44) {
		t.Skipf("git %d.%d < 2.44; skipping -L %%X -L %%S -L %%Y end-to-end test", maj, min)
	}

	tmp := t.TempDir()
	bin := filepath.Join(tmp, "zm")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	buildCmd := exec.Command("go", "build", "-o", bin, ".")
	buildCmd.Env = append(os.Environ(), "GOWORK=off")
	if out, berr := buildCmd.CombinedOutput(); berr != nil {
		t.Fatalf("go build cmd/zm: %v\n%s", berr, out)
	}

	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun := func(args ...string) (string, error) {
		c := exec.Command(gitPath, args...)
		c.Dir = repo
		c.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, gerr := c.CombinedOutput()
		return string(out), gerr
	}
	mustGit := func(args ...string) {
		t.Helper()
		if out, gerr := gitRun(args...); gerr != nil {
			t.Fatalf("git %v: %v\n%s", args, gerr, out)
		}
	}

	mustGit("init", "-b", "main")
	driverCmd := `"` + filepath.ToSlash(bin) + `" merge --git-driver -L %X -L %S -L %Y %O %A %B`
	mustGit("config", "merge.zm.name", "zm test driver")
	mustGit("config", "merge.zm.driver", driverCmd)
	reproWrite(t, repo, ".gitattributes", "*.txt merge=zm\n")
	reproWrite(t, repo, "note.txt", "alpha\nbeta\ngamma\n")
	mustGit("add", ".gitattributes", "note.txt")
	mustGit("commit", "-m", "base")

	mustGit("checkout", "-b", "feature/topic")
	reproWrite(t, repo, "note.txt", "alpha\nbeta from feature\ngamma\n")
	mustGit("commit", "-am", "feature edit")

	mustGit("checkout", "main")
	reproWrite(t, repo, "note.txt", "alpha\nbeta from main\ngamma\n")
	mustGit("commit", "-am", "main edit")

	if _, merr := gitRun("merge", "feature/topic"); merr == nil {
		t.Fatalf("expected git merge conflict, got exit 0")
	}
	mergedBytes, err := os.ReadFile(filepath.Join(repo, "note.txt"))
	if err != nil {
		t.Fatal(err)
	}
	merged := string(mergedBytes)
	if !strings.Contains(merged, "<<<<<<< HEAD\n") || !strings.Contains(merged, ">>>>>>> feature/topic\n") {
		t.Fatalf("expected HEAD and feature/topic labels from -L %%X -L %%S -L %%Y, got:\n%s", merged)
	}
}

// Listed in the review under zj-6, which covers both tools. Errors that come from the
// package already start with "zm: ", and the command puts its own prefix in front, so the
// user sees "zm merge: zm: memory limit exceeded" and "zm: zm: corrupt or mismatched patch".
func TestReproErrorMessagesCarryThePrefixOnce(t *testing.T) {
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
		wantPrefix := "zm " + args[0] + ": "
		if !strings.HasPrefix(stderr, wantPrefix) {
			t.Errorf("%s stderr = %q, want prefix %q", args[0], stderr, wantPrefix)
		}
	}
}

func TestAuditCLIMaxMemoryCumulativeFourLabelsAndTempPerms(t *testing.T) {
	dir := t.TempDir()
	chunk60 := strings.Repeat("x", 59) + "\n" // 60 bytes
	base := reproWrite(t, dir, "base.txt", chunk60)
	ours := reproWrite(t, dir, "ours.txt", strings.Repeat("y", 59)+"\n")
	theirs := reproWrite(t, dir, "theirs.txt", strings.Repeat("z", 59)+"\n")

	// 1. Cumulative --max-memory budget across multi-file reads:
	// Each file is 60B (<= 100B individually), but 2 files = 120B > 100B and 3 files = 180B > 150B.
	if code, _, stderr := runCLI("merge", "--max-memory", "150", base, ours, theirs); code != 2 || !strings.HasPrefix(stderr, "zm merge: memory limit exceeded") {
		t.Fatalf("merge cumulative --max-memory: code=%d stderr=%q", code, stderr)
	}
	if code, _, stderr := runCLI("diff", "--max-memory", "100", base, ours); code != 2 || !strings.HasPrefix(stderr, "zm diff: memory limit exceeded") {
		t.Fatalf("diff cumulative --max-memory: code=%d stderr=%q", code, stderr)
	}
	if code, _, stderr := runCLI("create-patch", "--max-memory", "100", base, ours); code != 2 || !strings.HasPrefix(stderr, "zm create-patch: memory limit exceeded") {
		t.Fatalf("create-patch cumulative --max-memory: code=%d stderr=%q", code, stderr)
	}
	patchPath := filepath.Join(dir, "p.zmp")
	if code, _, stderr := runCLI("create-patch", "-o", patchPath, base, ours); code != 0 {
		t.Fatalf("create-patch valid failed: code=%d stderr=%q", code, stderr)
	}
	if code, _, stderr := runCLI("apply", "--max-memory", "70", base, patchPath); code != 2 || !strings.HasPrefix(stderr, "zm apply: memory limit exceeded") {
		t.Fatalf("apply cumulative --max-memory: code=%d stderr=%q", code, stderr)
	}

	// 2. Reject a 4th -L flag in `zm merge`:
	code, _, stderr := runCLI("merge", "-L", "one", "-L", "two", "-L", "three", "-L", "four", base, ours, theirs)
	if code != 2 || !strings.Contains(stderr, "zm merge: -L may be specified at most 3 times") {
		t.Fatalf("4th -L expected exit 2 with clear message, got code=%d stderr=%q", code, stderr)
	}

	// 3. writeFileAtomic creates new files with 0600 (never world-readable 0644) and preserves existing 0600/0640 modes:
	if runtime.GOOS != "windows" {
		newOut := filepath.Join(dir, "secret_out.txt")
		if err := writeFileAtomic(newOut, []byte("secret\n")); err != nil {
			t.Fatalf("writeFileAtomic new file: %v", err)
		}
		fi, err := os.Stat(newOut)
		if err != nil {
			t.Fatal(err)
		}
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Fatalf("new atomic file perm = %04o, want 0600", perm)
		}

		// Overwriting an existing 0640 file preserves 0640:
		if err := os.Chmod(newOut, 0o640); err != nil {
			t.Fatal(err)
		}
		if err := writeFileAtomic(newOut, []byte("updated\n")); err != nil {
			t.Fatal(err)
		}
		fi2, err := os.Stat(newOut)
		if err != nil {
			t.Fatal(err)
		}
		if perm := fi2.Mode().Perm(); perm != 0o640 {
			t.Fatalf("overwritten atomic file perm = %04o, want 0640", perm)
		}
	}
}
