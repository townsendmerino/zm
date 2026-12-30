package zm_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/townsendmerino/zm"
)

// splitRawLines splits raw at '\n' boundaries identically to POSIX unified diff line indexing,
// keeping trailing '\n' on every line that had one.
func splitRawLines(raw []byte) [][]byte {
	if len(raw) == 0 {
		return nil
	}
	var out [][]byte
	start := 0
	for i, b := range raw {
		if b == '\n' {
			out = append(out, raw[start:i+1])
			start = i + 1
		}
	}
	if start < len(raw) {
		out = append(out, raw[start:])
	}
	return out
}

func parseHunkRange(spec string) (start, count int, err error) {
	if len(spec) == 0 || (spec[0] != '-' && spec[0] != '+') {
		return 0, 0, fmt.Errorf("invalid range prefix %q", spec)
	}
	rest := spec[1:]
	if comma := strings.IndexByte(rest, ','); comma >= 0 {
		s, err1 := strconv.Atoi(rest[:comma])
		c, err2 := strconv.Atoi(rest[comma+1:])
		if err1 != nil || err2 != nil {
			return 0, 0, fmt.Errorf("invalid range %q", spec)
		}
		return s, c, nil
	}
	s, err1 := strconv.Atoi(rest)
	if err1 != nil {
		return 0, 0, err1
	}
	return s, 1, nil
}

// applyUnified parses and applies a single-file POSIX/Git unified diff in memory,
// verifying every context and deletion line byte-for-byte against oldB.
func applyUnified(oldB, patch []byte) ([]byte, error) {
	if len(patch) == 0 {
		return bytes.Clone(oldB), nil
	}
	oldLines := splitRawLines(oldB)
	pLines := splitRawLines(patch)
	if len(pLines) < 3 || !bytes.HasPrefix(pLines[0], []byte("--- ")) || !bytes.HasPrefix(pLines[1], []byte("+++ ")) {
		return nil, fmt.Errorf("missing unified header lines")
	}

	var out []byte
	oldPos := 0
	idx := 2

	for idx < len(pLines) {
		hdr := string(bytes.TrimRight(pLines[idx], "\r\n"))
		idx++
		if !strings.HasPrefix(hdr, "@@ ") || !strings.HasSuffix(hdr, " @@") {
			return nil, fmt.Errorf("invalid hunk header %q", hdr)
		}
		fields := strings.Fields(hdr)
		if len(fields) != 4 {
			return nil, fmt.Errorf("unexpected hunk header fields %q", hdr)
		}
		oldDisp, oldCount, err1 := parseHunkRange(fields[1])
		_, newCount, err2 := parseHunkRange(fields[2])
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("parse hunk ranges: %v / %v", err1, err2)
		}

		var hunkOldStart int
		if oldCount == 0 {
			hunkOldStart = oldDisp
		} else {
			hunkOldStart = oldDisp - 1
		}
		if hunkOldStart < oldPos || hunkOldStart > len(oldLines) {
			return nil, fmt.Errorf("hunk oldStart %d out of bounds (oldPos=%d len=%d)", hunkOldStart, oldPos, len(oldLines))
		}
		for oldPos < hunkOldStart {
			out = append(out, oldLines[oldPos]...)
			oldPos++
		}

		remOld, remNew := oldCount, newCount
		for remOld > 0 || remNew > 0 {
			if idx >= len(pLines) {
				return nil, fmt.Errorf("truncated hunk (remOld=%d remNew=%d)", remOld, remNew)
			}
			rawLn := pLines[idx]
			idx++
			if len(rawLn) == 0 {
				return nil, fmt.Errorf("empty hunk line")
			}
			sign := rawLn[0]
			payload := rawLn[1:]

			if idx < len(pLines) && bytes.HasPrefix(pLines[idx], []byte(`\ No newline at end of file`)) {
				// Unified diff appends a single '\n' before "\ No newline at end of file\n"
				if len(payload) == 0 || payload[len(payload)-1] != '\n' {
					return nil, fmt.Errorf("no-newline marker after line without trailing LF")
				}
				payload = payload[:len(payload)-1]
				idx++
			}

			switch sign {
			case ' ':
				if remOld <= 0 || remNew <= 0 || oldPos >= len(oldLines) {
					return nil, fmt.Errorf("unexpected context line at oldPos=%d", oldPos)
				}
				if !bytes.Equal(oldLines[oldPos], payload) {
					return nil, fmt.Errorf("context mismatch at line %d: got %q, want %q", oldPos+1, payload, oldLines[oldPos])
				}
				out = append(out, payload...)
				oldPos++
				remOld--
				remNew--
			case '-':
				if remOld <= 0 || oldPos >= len(oldLines) {
					return nil, fmt.Errorf("unexpected delete line at oldPos=%d", oldPos)
				}
				if !bytes.Equal(oldLines[oldPos], payload) {
					return nil, fmt.Errorf("delete mismatch at line %d: got %q, want %q", oldPos+1, payload, oldLines[oldPos])
				}
				oldPos++
				remOld--
			case '+':
				if remNew <= 0 {
					return nil, fmt.Errorf("unexpected insert line")
				}
				out = append(out, payload...)
				remNew--
			default:
				return nil, fmt.Errorf("unexpected hunk prefix %q", sign)
			}
		}
	}

	for oldPos < len(oldLines) {
		out = append(out, oldLines[oldPos]...)
		oldPos++
	}
	return out, nil
}

func TestFormatUnifiedEOFAndEOLCrossProductOracle(t *testing.T) {
	gitBin, gitErr := exec.LookPath("git")
	var patchBin string
	var isGNUPatch bool
	if runtime.GOOS != "windows" {
		if p, err := exec.LookPath("patch"); err == nil {
			patchBin = p
			ver, _ := exec.Command(patchBin, "--version").CombinedOutput()
			isGNUPatch = bytes.Contains(ver, []byte("GNU "))
		}
	}

	// Curated corpus spanning empty, missing EOF '\n', non-LF EOF context lines, CRLF, mixed EOL, and bare '\r':
	tenLineNoEOF := "l1\nl2\nl3\nl4\nl5\nl6\nl7\nl8\nl9\nl10_no_nl"
	tenLineEditTopNoEOF := "l1_EDITED\nl2\nl3\nl4\nl5\nl6\nl7\nl8\nl9\nl10_no_nl"
	tenLineCRLFNoEOF := strings.ReplaceAll(tenLineNoEOF, "\n", "\r\n")
	tenLineCRLFEditTopNoEOF := strings.ReplaceAll(tenLineEditTopNoEOF, "\n", "\r\n")

	inputs := []string{
		"",
		"a",
		"a\n",
		"a\r\n",
		"a\r",
		"a\nb",
		"a\nb\n",
		"a\nc",
		"a\nc\n",
		"a\nb\r",
		"a\r\nb",
		"a\r\nb\r\n",
		"a\r\nc",
		"a\r\nc\r\n",
		"a\r\nb\r",
		"line1\nline2\r\nline3",
		"line1\r\nline2\nline3\r\n",
		tenLineNoEOF,
		tenLineEditTopNoEOF,
		tenLineCRLFNoEOF,
		tenLineCRLFEditTopNoEOF,
	}

	// Build deterministic directed pairs: full cross-product on first 15 core EOF/CRLF states + targeted pairs on 10-line context cases.
	var pairs [][2][]byte
	const crossN = 15
	for i := range crossN {
		for j := range crossN {
			pairs = append(pairs, [2][]byte{[]byte(inputs[i]), []byte(inputs[j])})
		}
	}
	extraPairs := [][2]string{
		{tenLineNoEOF, tenLineEditTopNoEOF},
		{tenLineEditTopNoEOF, tenLineNoEOF},
		{tenLineNoEOF, tenLineNoEOF + "\n"},
		{tenLineCRLFNoEOF, tenLineCRLFEditTopNoEOF},
		{tenLineCRLFEditTopNoEOF, tenLineCRLFNoEOF},
		{inputs[15], inputs[16]},
		{inputs[16], inputs[15]},
	}
	for _, ep := range extraPairs {
		pairs = append(pairs, [2][]byte{[]byte(ep[0]), []byte(ep[1])})
	}

	tmp := t.TempDir()
	if gitErr == nil {
		initCmd := exec.Command(gitBin, "init", "-q")
		initCmd.Dir = tmp
		if out, err := initCmd.CombinedOutput(); err != nil {
			t.Fatalf("git init: %v\n%s", err, out)
		}
		cfgCmd := exec.Command(gitBin, "config", "core.autocrlf", "false")
		cfgCmd.Dir = tmp
		_ = cfgCmd.Run()
	}

	workFile := filepath.Join(tmp, "target.txt")
	patchFile := filepath.Join(tmp, "change.patch")

	// Focused live-subprocess oracle set covering every tricky EOF/CRLF/bare-CR/empty/context transition:
	liveSubprocessPairs := [][2]string{
		{"", "a"},
		{"a", ""},
		{"", "a\n"},
		{"a\n", ""},
		{"a\nb", "a\nb\n"},
		{"a\nb\n", "a\nb"},
		{"a\nb", "a\nc"},
		{"a\nb", "a\nc\n"},
		{"a\nb\n", "a\nc"},
		{"a\nb", "a\nb\r"},
		{"a\nb\r", "a\nb"},
		{"a\nb\r", "a\nb\n"},
		{"a\r\nb", "a\r\nb\r\n"},
		{"a\r\nb\r\n", "a\r\nb"},
		{"a\r\nb", "a\r\nc"},
		{"a\r\nb\r", "a\r\nc\r\n"},
		{"line1\nline2\r\nline3", "line1\r\nline2\nline3\r\n"},
		{tenLineNoEOF, tenLineEditTopNoEOF},
		{tenLineEditTopNoEOF, tenLineNoEOF},
		{tenLineNoEOF, tenLineNoEOF + "\n"},
		{tenLineCRLFNoEOF, tenLineCRLFEditTopNoEOF},
	}

	// 1. Exhaustive 696-case in-process applyUnified oracle across all pairs & context widths (-U 3, -U 1, -U 0):
	for idx, pair := range pairs {
		oldB, newB := pair[0], pair[1]
		for _, ctx := range []int{3, 1, 0} {
			dr := zm.Diff(oldB, newB)
			var uBuf bytes.Buffer
			if err := dr.FormatUnified(&uBuf, "a/target.txt", "b/target.txt", zm.WithContextLines(ctx)); err != nil {
				t.Fatalf("pair %d ctx %d FormatUnified error: %v", idx, ctx, err)
			}
			gotInProc, err := applyUnified(oldB, uBuf.Bytes())
			if err != nil {
				t.Fatalf("pair %d (%q -> %q) ctx %d applyUnified error: %v\nPatch:\n%s", idx, oldB, newB, ctx, err, uBuf.String())
			}
			if !bytes.Equal(gotInProc, newB) {
				t.Fatalf("pair %d ctx %d applyUnified mismatch:\ngot  %q\nwant %q\nPatch:\n%s", idx, ctx, gotInProc, newB, uBuf.String())
			}
			if bytes.Equal(oldB, newB) && uBuf.Len() != 0 {
				t.Fatalf("expected empty unified output on identical inputs, got %q", uBuf.String())
			}
		}
	}

	// 2. Live `git apply` (all OSes) and live `/usr/bin/patch` (Unix) across -U 3, -U 1, -U 0 on every tricky transition:
	for idx, lp := range liveSubprocessPairs {
		oldB, newB := []byte(lp[0]), []byte(lp[1])
		dr := zm.Diff(oldB, newB)
		for _, ctx := range []int{3, 1, 0} {
			if gitErr == nil {
				var uBuf bytes.Buffer
				if err := dr.FormatUnified(&uBuf, "a/target.txt", "b/target.txt", zm.WithContextLines(ctx)); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(workFile, oldB, 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(patchFile, uBuf.Bytes(), 0o644); err != nil {
					t.Fatal(err)
				}
				args := []string{"apply", "--whitespace=nowarn"}
				if ctx == 0 {
					args = append(args, "--unidiff-zero")
				}
				args = append(args, patchFile)
				cmd := exec.Command(gitBin, args...)
				cmd.Dir = tmp
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git apply failed on live case %d (%q -> %q) ctx=%d: %v\n%s\nPatch:\n%q",
						idx, oldB, newB, ctx, err, out, uBuf.String())
				}
				gotGit, err := os.ReadFile(workFile)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(gotGit, newB) {
					t.Fatalf("git apply output mismatch on live case %d (%q -> %q) ctx=%d:\ngot  %q\nwant %q",
						idx, oldB, newB, ctx, gotGit, newB)
				}
			}

			if patchBin != "" {
				if err := os.WriteFile(workFile, oldB, 0o644); err != nil {
					t.Fatal(err)
				}
				var sysBuf bytes.Buffer
				if err := dr.FormatUnified(&sysBuf, workFile, workFile, zm.WithContextLines(ctx)); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(patchFile, sysBuf.Bytes(), 0o644); err != nil {
					t.Fatal(err)
				}
				var pArgs []string
				if isGNUPatch {
					pArgs = []string{"--binary", "-f", "-s", workFile, patchFile}
				} else {
					pArgs = []string{"-f", "-s", workFile, patchFile}
				}
				if out, err := exec.Command(patchBin, pArgs...).CombinedOutput(); err != nil {
					t.Fatalf("system patch failed on live case %d (%q -> %q) ctx=%d: %v\n%s\nPatch:\n%q",
						idx, oldB, newB, ctx, err, out, sysBuf.String())
				}
				gotSys, err := os.ReadFile(workFile)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(gotSys, newB) {
					t.Fatalf("system patch output mismatch on live case %d (%q -> %q) ctx=%d:\ngot  %q\nwant %q",
						idx, oldB, newB, ctx, gotSys, newB)
				}
			}
		}
	}

	// Verify FormatStructural makes EOF-newline and CRLF-only diffs explicitly visible:
	var sEOF bytes.Buffer
	_ = zm.Diff([]byte("a\nb"), []byte("a\nb\n")).FormatStructural(&sEOF, "a/f", "b/f")
	if !strings.Contains(sEOF.String(), `\ No newline at end of file`) {
		t.Fatalf("FormatStructural hid missing EOF newline:\n%s", sEOF.String())
	}

	var sCRLF bytes.Buffer
	_ = zm.Diff([]byte("alpha\r\n"), []byte("alpha\n")).FormatStructural(&sCRLF, "a/f", "b/f")
	if !strings.Contains(sCRLF.String(), `-alpha\r`) {
		t.Fatalf("FormatStructural hid CRLF-vs-LF difference:\n%s", sCRLF.String())
	}
}

func TestDirDiffFormatUnifiedGitApplyTorture(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not available in PATH")
	}

	tmp := t.TempDir()
	dirOld := filepath.Join(tmp, "old")
	dirNew := filepath.Join(tmp, "new")
	dirApply := filepath.Join(tmp, "apply")
	for _, d := range []string{dirOld, dirNew, dirApply} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	writeBothOldAndApply := func(rel string, data []byte, perm os.FileMode) {
		for _, root := range []string{dirOld, dirApply} {
			full := filepath.Join(root, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, data, perm); err != nil {
				t.Fatal(err)
			}
		}
	}
	writeNew := func(rel string, data []byte, perm os.FileMode) {
		full := filepath.Join(dirNew, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, perm); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Empty added & empty deleted files:
	writeBothOldAndApply("empty_deleted.txt", nil, 0o644)
	writeNew("empty_added.txt", nil, 0o644)

	// 2. Interior space, leading space, UTF-8, and (non-Windows) trailing-space filenames:
	writeBothOldAndApply("interior space.txt", []byte("before interior\n"), 0o644)
	writeNew("interior space.txt", []byte("after interior\n"), 0o644)

	writeBothOldAndApply(" leading_space.txt", []byte("before leading\n"), 0o644)
	writeNew(" leading_space.txt", []byte("after leading\n"), 0o644)

	writeBothOldAndApply("utf8_αβγ_日本語.txt", []byte("こんにちは v1\n"), 0o644)
	writeNew("utf8_αβγ_日本語.txt", []byte("こんにちは v2\n"), 0o644)

	if runtime.GOOS != "windows" {
		writeBothOldAndApply("trailing_space ", []byte("before trailing\n"), 0o644)
		writeNew("trailing_space ", []byte("after trailing\n"), 0o644)

		// 3. Mode-only change (0644 -> 0755) + Rename + Edit + Mode change (0644 -> 0755):
		writeBothOldAndApply("mode_only.sh", []byte("#!/bin/sh\necho same\n"), 0o644)
		writeNew("mode_only.sh", []byte("#!/bin/sh\necho same\n"), 0o755)
	}

	scriptOld := "#!/bin/sh\necho step1\necho step2\necho step3\necho step4\n"
	scriptNew := "#!/bin/sh\necho step1\necho step2_updated\necho step3\necho step4\n"
	writeBothOldAndApply("scripts/deploy_old.sh", []byte(scriptOld), 0o644)
	writeNew("scripts/deploy_new.sh", []byte(scriptNew), 0o755)

	// 4. Symlinks: verify FormatUnified 120000 index headers on all platforms where os.Symlink works,
	// and apply 120000 symlinks via `git apply` on POSIX (Git for Windows defaults core.symlinks=false for dangling links).
	if symTmp := t.TempDir(); true {
		sOld := filepath.Join(symTmp, "old")
		sNew := filepath.Join(symTmp, "new")
		_ = os.MkdirAll(sOld, 0o755)
		_ = os.MkdirAll(sNew, 0o755)
		if err := os.Symlink("v1.txt", filepath.Join(sOld, "retarget_link")); err == nil {
			_ = os.Symlink("v2.txt", filepath.Join(sNew, "retarget_link"))
			sd, serr := zm.DiffDir(sOld, sNew)
			if serr != nil {
				t.Fatal(serr)
			}
			var sb bytes.Buffer
			if err := sd.FormatUnified(&sb); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(sb.String(), "index 0000000..0000000 120000\n") {
				t.Fatalf("expected 120000 index header on retargeted symlink, got:\n%s", sb.String())
			}
		}
	}

	symlinksSupported := runtime.GOOS != "windows"
	if symlinksSupported {
		if err := os.Symlink("v1.txt", filepath.Join(dirOld, "retarget_link")); err != nil {
			t.Fatal(err)
		}
		_ = os.Symlink("v1.txt", filepath.Join(dirApply, "retarget_link"))
		if err := os.Symlink("v2.txt", filepath.Join(dirNew, "retarget_link")); err != nil {
			t.Fatal(err)
		}

		// Added symlink:
		if err := os.Symlink("added_target.txt", filepath.Join(dirNew, "added_link")); err != nil {
			t.Fatal(err)
		}
		// Deleted symlink:
		_ = os.Symlink("old_target.txt", filepath.Join(dirOld, "deleted_link"))
		_ = os.Symlink("old_target.txt", filepath.Join(dirApply, "deleted_link"))

		// Symlink -> regular file replacement:
		_ = os.Symlink("was_link.txt", filepath.Join(dirOld, "link_to_file"))
		_ = os.Symlink("was_link.txt", filepath.Join(dirApply, "link_to_file"))
		writeNew("link_to_file", []byte("now a regular file\n"), 0o644)

		// Regular file -> symlink replacement:
		writeBothOldAndApply("file_to_link", []byte("was a regular file\n"), 0o644)
		if err := os.Symlink("now_link.txt", filepath.Join(dirNew, "file_to_link")); err != nil {
			t.Fatal(err)
		}
	}

	dres, err := zm.DiffDir(dirOld, dirNew)
	if err != nil {
		t.Fatal(err)
	}
	var patchBuf bytes.Buffer
	if err := dres.FormatUnified(&patchBuf); err != nil {
		t.Fatalf("DirDiffResult.FormatUnified: %v", err)
	}
	patchStr := patchBuf.String()
	if symlinksSupported && !strings.Contains(patchStr, "index 0000000..0000000 120000\n") {
		t.Fatalf("expected 120000 index header on retargeted symlink, got:\n%s", patchStr)
	}
	if runtime.GOOS != "windows" && !strings.Contains(patchStr, `"a/trailing_space "`) {
		t.Fatalf("expected C-quoted trailing-space header path, got:\n%s", patchStr)
	}

	patchPath := filepath.Join(tmp, "torture.patch")
	if err := os.WriteFile(patchPath, patchBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command(gitBin, args...)
		cmd.Dir = dirApply
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s\nPatch:\n%s", args, err, out, patchStr)
		}
	}
	runGit("init", "-q")
	runGit("config", "core.autocrlf", "false")
	runGit("apply", "--whitespace=nowarn", patchPath)

	// Verify dirApply now matches dirNew with 0 remaining differences!
	verifyDiff, err := zm.DiffDir(dirApply, dirNew)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		// Windows FS doesn't track POSIX 0755 bit
		for _, ent := range verifyDiff.Entries {
			if ent.Kind != zm.FileModeChanged {
				t.Fatalf("unexpected post-apply difference vs dirNew on Windows: %+v", ent)
			}
		}
	} else if len(verifyDiff.Entries) != 0 {
		var rem bytes.Buffer
		_ = verifyDiff.FormatUnified(&rem)
		t.Fatalf("expected 0 differences between git-applied tree and dirNew, got %d:\n%s", len(verifyDiff.Entries), rem.String())
	}
}

func FuzzFormatUnifiedOracle(f *testing.F) {
	f.Add([]byte(""), []byte("a"))
	f.Add([]byte("a\nb"), []byte("a\nb\n"))
	f.Add([]byte("a\nb\n"), []byte("a\nc"))
	f.Add([]byte("a\r\nb\r"), []byte("a\r\nc\r\n"))
	f.Add([]byte("func a() {\n\tx := 1\n}\n"), []byte("func a() {\n\tx := 2\n}\n"))
	f.Add([]byte("bin\x00v1"), []byte("bin\x00v2"))

	f.Fuzz(func(t *testing.T, oldB, newB []byte) {
		if len(oldB) > 16<<10 || len(newB) > 16<<10 {
			return
		}
		dr := zm.Diff(oldB, newB)
		if !bytes.Equal(oldB, newB) && (zm.IsBinary(oldB) || zm.IsBinary(newB)) {
			if !dr.IsBinary {
				t.Fatalf("expected IsBinary=true on differing NUL inputs")
			}
			var uBuf bytes.Buffer
			if err := dr.FormatUnified(&uBuf, "a/f", "b/f"); err != nil {
				t.Fatal(err)
			}
			if uBuf.String() != "Binary files a/f and b/f differ\n" {
				t.Fatalf("unexpected binary unified header: %q", uBuf.String())
			}
			return
		}

		for _, ctx := range []int{3, 0} {
			var uBuf bytes.Buffer
			if err := dr.FormatUnified(&uBuf, "a/f", "b/f", zm.WithContextLines(ctx)); err != nil {
				t.Fatalf("FormatUnified(ctx=%d): %v", ctx, err)
			}
			got, err := applyUnified(oldB, uBuf.Bytes())
			if err != nil {
				t.Fatalf("applyUnified(ctx=%d) error: %v\nold=%q\nnew=%q\npatch:\n%s", ctx, err, oldB, newB, uBuf.String())
			}
			if !bytes.Equal(got, newB) {
				t.Fatalf("applyUnified(ctx=%d) mismatch:\ngot  %q\nwant %q\npatch:\n%s", ctx, got, newB, uBuf.String())
			}
		}
	})
}
