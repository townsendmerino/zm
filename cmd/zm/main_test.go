package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type errBrokenPipeWriter struct {
	failAfter int
	written   int
}

func (w *errBrokenPipeWriter) Write(p []byte) (int, error) {
	if w.written+len(p) > w.failAfter {
		return 0, errors.New("write stdout: broken pipe")
	}
	w.written += len(p)
	return len(p), nil
}

func runCLI(args ...string) (code int, stdout, stderr string) {
	var outBuf, errBuf bytes.Buffer
	code = run(args, &outBuf, &errBuf)
	return code, outBuf.String(), errBuf.String()
}

func TestCLIHelpVersionAndParseByteSize(t *testing.T) {
	// Top-level & subcommand help flags must exit 0:
	for _, args := range [][]string{
		{},
		{"-h"},
		{"--help"},
		{"help"},
		{"diff", "-h"},
		{"diff", "--help"},
		{"create-patch", "-h"},
		{"create-patch", "--help"},
		{"patch", "-h"},
		{"apply", "-h"},
		{"apply", "--help"},
		{"merge", "-h"},
		{"merge", "--help"},
	} {
		code, out, errOut := runCLI(args...)
		if code != 0 || !strings.Contains(out, "Usage:") || errOut != "" {
			t.Fatalf("args=%v: code=%d out=%q err=%q", args, code, out, errOut)
		}
		for _, wantFlag := range []string{
			"--unified", "--context", "--no-moves", "--stat", "--color", "--exit-code",
			"--jobs", "--max-memory", "--output", "--in-place", "--git-driver",
			"--stdout", "-L LABEL", "--token-merge", "--no-token-merge", "--version", "--help",
		} {
			if !strings.Contains(out, wantFlag) {
				t.Fatalf("help output missing %q:\n%s", wantFlag, out)
			}
		}
	}

	// Version aliases:
	for _, vArg := range []string{"-V", "--version", "version"} {
		code, out, errOut := runCLI(vArg)
		if code != 0 || !strings.HasPrefix(out, "zm ") || errOut != "" {
			t.Fatalf("arg=%s: code=%d out=%q err=%q", vArg, code, out, errOut)
		}
	}

	// Exhaustive parseByteSize table:
	validSizes := []struct {
		in   string
		want int64
	}{
		{"0", 0},
		{"0B", 0},
		{"0MiB", 0},
		{"512", 512},
		{"64b", 64},
		{"64B", 64},
		{"4k", 4 << 10},
		{"4K", 4 << 10},
		{"4kb", 4 << 10},
		{"4KB", 4 << 10},
		{"4KiB", 4 << 10},
		{"16m", 16 << 20},
		{"16MB", 16 << 20},
		{"16MiB", 16 << 20},
		{" 16 MiB ", 16 << 20},
		{"2g", 2 << 30},
		{"2GB", 2 << 30},
		{"2GiB", 2 << 30},
	}
	for _, tc := range validSizes {
		got, err := parseByteSize(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("parseByteSize(%q) = (%d, %v), want (%d, nil)", tc.in, got, err, tc.want)
		}
	}

	invalidSizes := []string{
		"",
		"   ",
		"MiB",
		"-1",
		"-4KB",
		"10GiGiB",
		"10iiiiG",
		"10TB",
		"10BB",
		"10ib",
		"1.5MB",
		"abc",
		"99999999999G", // int64 overflow
	}
	for _, bad := range invalidSizes {
		if got, err := parseByteSize(bad); err == nil {
			t.Fatalf("parseByteSize(%q) unexpectedly succeeded with %d", bad, got)
		}
	}
}

func TestCLIDiffSubcommandFlagsAndFileDirResolution(t *testing.T) {
	tmp := t.TempDir()
	fOld := filepath.Join(tmp, "old.go")
	fNew := filepath.Join(tmp, "new.go")
	fSame := filepath.Join(tmp, "same.go")

	srcA := "package p\n\nfunc Alpha(x int) int {\n\ta := x + 1\n\tb := a * 2\n\tc := b + 3\n\td := c * 4\n\treturn d\n}\n\nfunc Stay(y int) int {\n\tp := y + 1\n\tq := p * 2\n\tr := q + 3\n\treturn r\n}\n"
	srcB := "package p\n\nfunc Stay(y int) int {\n\tp := y + 1\n\tq := p * 2\n\tr := q + 3\n\treturn r\n}\n\nfunc Alpha(x int) int {\n\ta := x + 10\n\tb := a * 2\n\tc := b + 3\n\td := c * 4\n\treturn d\n}\n"
	_ = os.WriteFile(fOld, []byte(srcA), 0o644)
	_ = os.WriteFile(fNew, []byte(srcB), 0o644)
	_ = os.WriteFile(fSame, []byte(srcA), 0o644)

	// 1. Explicit `diff` & implicit `diff`, `-u`, `-U 1`, `--stat`, `--color`, `--no-moves`, `--exit-code`, `-j`, `--max-memory`:
	if code, out, _ := runCLI(fOld, fSame); code != 0 || out != "" {
		t.Fatalf("identical implicit diff: code=%d out=%q", code, out)
	}
	if code, _, _ := runCLI("diff", "--exit-code", fOld, fSame); code != 0 {
		t.Fatalf("identical --exit-code expected 0, got %d", code)
	}
	if code, out, _ := runCLI("diff", "--exit-code", "--color", "-j", "2", fOld, fNew); code != 1 || !strings.Contains(out, "\x1b[") {
		t.Fatalf("changed --exit-code --color expected code=1 with ANSI escapes, got code=%d out=%q", code, out)
	}
	if code, out, _ := runCLI("diff", "-u", "-U", "1", "--no-moves", fOld, fNew); code != 0 || !strings.Contains(out, "@@ ") {
		t.Fatalf("unified -U 1 failed: code=%d out=%q", code, out)
	}
	if code, out, _ := runCLI("diff", "--stat", fOld, fNew); code != 0 || !strings.Contains(out, "moved (1 blocks)") {
		t.Fatalf("--stat single-file failed: code=%d out=%q", code, out)
	}

	// Binary single-file `--stat`:
	fBin1 := filepath.Join(tmp, "b1.bin")
	fBin2 := filepath.Join(tmp, "b2.bin")
	_ = os.WriteFile(fBin1, []byte("PNG\x00v1"), 0o644)
	_ = os.WriteFile(fBin2, []byte("PNG\x00v22"), 0o644)
	if code, out, _ := runCLI("diff", "--stat", fBin1, fBin2); code != 0 || !strings.Contains(out, "binary files differ (6 B -> 7 B)") {
		t.Fatalf("binary --stat failed: code=%d out=%q", code, out)
	}

	// `--` separator with leading-dash filenames:
	dashA := filepath.Join(tmp, "dashdir")
	_ = os.MkdirAll(dashA, 0o755)
	// Test relative-like `--` handling with full paths & directory diff flags:
	dir1 := filepath.Join(tmp, "dir1")
	dir2 := filepath.Join(tmp, "dir2")
	_ = os.MkdirAll(dir1, 0o755)
	_ = os.MkdirAll(dir2, 0o755)
	_ = os.WriteFile(filepath.Join(dir1, "old.go"), []byte(srcA), 0o644)
	_ = os.WriteFile(filepath.Join(dir2, "old.go"), []byte(srcB), 0o755)
	_ = os.WriteFile(filepath.Join(dir1, "logo.bin"), []byte("BIN\x001"), 0o644)
	_ = os.WriteFile(filepath.Join(dir2, "logo.bin"), []byte("BIN\x0022"), 0o644)
	if runtime.GOOS != "windows" {
		_ = os.WriteFile(filepath.Join(dir1, "exec.sh"), []byte("#!/bin/sh\n"), 0o644)
		_ = os.WriteFile(filepath.Join(dir2, "exec.sh"), []byte("#!/bin/sh\n"), 0o755)
		_ = os.Symlink("t1", filepath.Join(dir1, "sym"))
		_ = os.Symlink("t2", filepath.Join(dir2, "sym"))
	}

	if code, out, _ := runCLI("diff", "--stat", "--exit-code", "--", dir1, dir2); code != 1 || !strings.Contains(out, "old.go:") || !strings.Contains(out, "logo.bin: binary") {
		t.Fatalf("dir --stat failed: code=%d out=%q", code, out)
	}
	if code, out, _ := runCLI("diff", "-u", dir1, dir2); code != 0 || !strings.Contains(out, "diff --git") {
		t.Fatalf("dir -u failed: code=%d out=%q", code, out)
	}
	if code, out, _ := runCLI("diff", dir1, dir2); code != 0 || !strings.Contains(out, "old.go") {
		t.Fatalf("dir structural failed: code=%d out=%q", code, out)
	}

	// 2. `<file> <dir>` and `<dir> <file>` POSIX / git-diff resolution!
	// fOld (".../old.go") vs dir2 (contains "old.go" with srcB) -> must resolve dir2/old.go and detect changes!
	if code, out, _ := runCLI("diff", "-u", "--exit-code", fOld, dir2); code != 1 || !strings.Contains(out, "old.go") {
		t.Fatalf("<file> <dir> resolution failed: code=%d out=%q", code, out)
	}
	if code, out, _ := runCLI("diff", "-u", "--exit-code", dir2, fOld); code != 1 || !strings.Contains(out, "old.go") {
		t.Fatalf("<dir> <file> resolution failed: code=%d out=%q", code, out)
	}
	// fOld vs dir1 (contains identical "old.go" with srcA) -> exit 0!
	if code, out, _ := runCLI("diff", "--exit-code", fOld, dir1); code != 0 || out != "" {
		t.Fatalf("identical <file> <dir> expected exit 0, got code=%d out=%q", code, out)
	}
	// Missing basename in target directory -> clean exit 2!
	if code, _, errOut := runCLI("diff", fNew, dir1); code != 2 || errOut == "" {
		t.Fatalf("missing <file> in <dir> expected exit 2, got code=%d err=%q", code, errOut)
	}
	// Subdirectory collision (`dirSub/old.go` is itself a directory!) -> clean exit 2!
	dirSub := filepath.Join(tmp, "dirSub")
	_ = os.MkdirAll(filepath.Join(dirSub, "old.go"), 0o755)
	if code, _, errOut := runCLI("diff", fOld, dirSub); code != 2 || !strings.Contains(errOut, "cannot compare") {
		t.Fatalf("file vs subdir collision expected exit 2, got code=%d err=%q", code, errOut)
	}

	// 3. Invalid diff flags / args must all exit 2:
	badDiffArgs := [][]string{
		{"diff", "--unknown", fOld, fNew},
		{"diff", "-U"},
		{"diff", "-U", "-1", fOld, fNew},
		{"diff", "-U", "abc", fOld, fNew},
		{"diff", "-j"},
		{"diff", "-j", "0", fOld, fNew},
		{"diff", "--max-memory"},
		{"diff", "--max-memory", "10GiGiB", fOld, fNew},
		{"diff", "--max-memory", "4B", fOld, fNew},
		{"diff", fOld},
		{"diff", filepath.Join(tmp, "nonexistent.go"), fNew},
	}
	for _, args := range badDiffArgs {
		if code, _, _ := runCLI(args...); code != 2 {
			t.Fatalf("args=%v expected exit 2, got %d", args, code)
		}
	}
}

func TestCLICreatePatchApplyAndMerge(t *testing.T) {
	tmp := t.TempDir()
	fOld := filepath.Join(tmp, "old.txt")
	fNew := filepath.Join(tmp, "new.txt")
	fPatch := filepath.Join(tmp, "out.zmp")
	fApplied := filepath.Join(tmp, "applied.txt")

	_ = os.WriteFile(fOld, []byte("hello\nworld\n"), 0o644)
	_ = os.WriteFile(fNew, []byte("hello\nzmp1 world\n"), 0o644)

	// 1. create-patch & apply via `-o` and via stdout (`--max-memory 0` unlimited):
	if code, _, errOut := runCLI("create-patch", "--max-memory", "0", "-o", fPatch, fOld, fNew); code != 0 {
		t.Fatalf("create-patch -o failed: code=%d err=%q", code, errOut)
	}
	if code, _, errOut := runCLI("apply", "--max-memory", "0", "-o", fApplied, fOld, fPatch); code != 0 {
		t.Fatalf("apply -o failed: code=%d err=%q", code, errOut)
	}
	gotBytes, _ := os.ReadFile(fApplied)
	if string(gotBytes) != "hello\nzmp1 world\n" {
		t.Fatalf("applied file mismatch: %q", gotBytes)
	}

	// Stdout mode for `patch` alias and `apply`:
	var rawPatch, rawOut, rawErr bytes.Buffer
	if code := run([]string{"patch", "--", fOld, fNew}, &rawPatch, &rawErr); code != 0 {
		t.Fatalf("patch stdout failed: code=%d err=%q", code, rawErr.String())
	}
	fPatch2 := filepath.Join(tmp, "stdout.zmp")
	_ = os.WriteFile(fPatch2, rawPatch.Bytes(), 0o644)
	if code := run([]string{"apply", "--", fOld, fPatch2}, &rawOut, &rawErr); code != 0 || rawOut.String() != "hello\nzmp1 world\n" {
		t.Fatalf("apply stdout failed: code=%d out=%q", code, rawOut.String())
	}

	// Corrupt patch / wrong base in `apply` must return exit 1; unknown flags must return exit 2!
	if code, _, _ := runCLI("apply", fNew, fPatch); code != 1 {
		t.Fatalf("apply base mismatch expected exit 1, got %d", code)
	}
	for _, args := range [][]string{
		{"create-patch", "--bogus", fOld, fNew},
		{"create-patch", "-o"},
		{"create-patch", "--max-memory"},
		{"create-patch", "--max-memory", "bad", fOld, fNew},
		{"create-patch", fOld},
		{"apply", "--bogus", fOld, fPatch},
		{"apply", "-o"},
		{"apply", "--max-memory"},
		{"apply", "--max-memory", "bad", fOld, fPatch},
		{"apply", fOld},
	} {
		if code, _, _ := runCLI(args...); code != 2 {
			t.Fatalf("args=%v expected exit 2, got %d", args, code)
		}
	}

	// 2. `merge`: `-L` x3 labels, `--token-merge`, `--no-token-merge`, `--no-moves`, `-o`, `-p`, `--in-place`,
	// symlinked `%A` target preservation in `writeFileAtomic`, and binary `-o` vs `--in-place`!
	fBase := filepath.Join(tmp, "base.go")
	fOurs := filepath.Join(tmp, "ours.go")
	fTheirs := filepath.Join(tmp, "theirs.go")
	_ = os.WriteFile(fBase, []byte("x := calc(1, 2)\n"), 0o600)
	_ = os.WriteFile(fOurs, []byte("x := calc(10, 2)\n"), 0o600)
	_ = os.WriteFile(fTheirs, []byte("x := calc(1, 20)\n"), 0o600)

	// Without --token-merge (or with --no-token-merge), same-line edit conflicts (exit 1) and honors -L labels:
	code, out, _ := runCLI("merge", "-p", "--token-merge", "--no-token-merge", "-L", "HEAD_LBL", "-L", "BASE_LBL", "-L", "TOPIC_LBL", fBase, fOurs, fTheirs)
	if code != 1 || !strings.Contains(out, "<<<<<<< HEAD_LBL") || !strings.Contains(out, ">>>>>>> TOPIC_LBL") {
		t.Fatalf("merge -L conflict expected exit 1 with custom labels, got code=%d out=%q", code, out)
	}

	// With --token-merge and symlinked `%A`, writeFileAtomic must update the real target without breaking the symlink!
	fMergedOut := filepath.Join(tmp, "merged_out.go")
	if code, _, errOut := runCLI("merge", "--token-merge", "--no-moves", "-o", fMergedOut, "--", fBase, fOurs, fTheirs); code != 0 {
		t.Fatalf("merge --token-merge -o failed: code=%d err=%q", code, errOut)
	}
	gotMerged, _ := os.ReadFile(fMergedOut)
	if string(gotMerged) != "x := calc(10, 20)\n" {
		t.Fatalf("unexpected token-merged content: %q", gotMerged)
	}

	linkOurs := filepath.Join(tmp, "link_ours.go")
	if err := os.Symlink(fOurs, linkOurs); err == nil {
		if code, _, errOut := runCLI("merge", "--in-place", "--token-merge", fBase, linkOurs, fTheirs); code != 0 {
			t.Fatalf("merge --in-place on symlink failed: code=%d err=%q", code, errOut)
		}
		lfi, lerr := os.Lstat(linkOurs)
		if lerr != nil || (lfi.Mode()&os.ModeSymlink) == 0 {
			t.Fatalf("writeFileAtomic replaced symlink instead of preserving symlink target! mode=%v err=%v", lfi, lerr)
		}
		realBytes, _ := os.ReadFile(fOurs)
		if string(realBytes) != "x := calc(10, 20)\n" {
			t.Fatalf("real target of symlink was not updated: %q", realBytes)
		}
	}

	// Binary conflict CLI behavior: `--in-place` preserves `%A`, whereas explicit `-o` writes `ours` and exits 1:
	bBase := filepath.Join(tmp, "b_base.bin")
	bOurs := filepath.Join(tmp, "b_ours.bin")
	bTheirs := filepath.Join(tmp, "b_theirs.bin")
	bOut := filepath.Join(tmp, "b_out.bin")
	_ = os.WriteFile(bBase, []byte("H\x001\nM\nT\n"), 0o644)
	_ = os.WriteFile(bOurs, []byte("H\x002\nM\nT\n"), 0o644)
	_ = os.WriteFile(bTheirs, []byte("H\x001\nM\nT3\n"), 0o644)

	code, _, errOut := runCLI("merge", "--in-place", bBase, bOurs, bTheirs)
	if code != 1 || !strings.Contains(errOut, "cannot merge binary files") {
		t.Fatalf("binary --in-place expected exit 1, got code=%d err=%q", code, errOut)
	}
	stillOurs, _ := os.ReadFile(bOurs)
	if string(stillOurs) != "H\x002\nM\nT\n" {
		t.Fatalf("binary --in-place corrupted ours: %q", stillOurs)
	}

	code, _, errOut = runCLI("merge", "-o", bOut, bBase, bOurs, bTheirs)
	if code != 1 || !strings.Contains(errOut, "cannot merge binary files") {
		t.Fatalf("binary -o expected exit 1, got code=%d err=%q", code, errOut)
	}
	gotBOut, _ := os.ReadFile(bOut)
	if string(gotBOut) != "H\x002\nM\nT\n" {
		t.Fatalf("binary -o expected ours written to -o target, got %q", gotBOut)
	}

	// Invalid merge flags -> exit 2:
	for _, args := range [][]string{
		{"merge", "--bogus", fBase, fOurs, fTheirs},
		{"merge", "-o"},
		{"merge", "-L"},
		{"merge", "--max-memory"},
		{"merge", "--max-memory", "bad", fBase, fOurs, fTheirs},
		{"merge", fBase, fOurs},
	} {
		if code, _, _ := runCLI(args...); code != 2 {
			t.Fatalf("args=%v expected exit 2, got %d", args, code)
		}
	}
}

func TestCLIBrokenPipeAndMmap8MiBBoundaries(t *testing.T) {
	tmp := t.TempDir()
	f1 := filepath.Join(tmp, "f1.txt")
	f2 := filepath.Join(tmp, "f2.txt")
	fPatch := filepath.Join(tmp, "p.zmp")
	_ = os.WriteFile(f1, []byte("line1\n"), 0o644)
	_ = os.WriteFile(f2, []byte("line2\n"), 0o644)
	_, _, _ = runCLI("create-patch", "-o", fPatch, f1, f2)

	// 1. Failing stdout writer (simulated EPIPE) MUST return exit code 2 across every stdout-emitting command:
	for _, args := range [][]string{
		{"--help"},
		{"--version"},
		{"diff", "-u", f1, f2},
		{"create-patch", f1, f2},
		{"apply", f1, fPatch},
		{"merge", "-p", f1, f1, f2},
	} {
		var errBuf bytes.Buffer
		ew := &errBrokenPipeWriter{failAfter: 0}
		if code := run(args, ew, &errBuf); code != 2 {
			t.Fatalf("broken pipe on %v expected exit 2, got %d (stderr=%q)", args, code, errBuf.String())
		}
	}

	// 2. Exact 8 MiB - 1 (8,388,607 B), 8 MiB (8,388,608 B), and 8 MiB + 1 (8,388,609 B) mmap boundary sweep!
	base8M := bytes.Repeat([]byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcde\n"), mmapMinFileBytes/64)
	for _, delta := range []int{-1, 0, 1} {
		sz := mmapMinFileBytes + delta
		var blob []byte
		if sz <= len(base8M) {
			blob = bytes.Clone(base8M[:sz])
		} else {
			blob = append(bytes.Clone(base8M), 'Z')
		}
		pFile := filepath.Join(tmp, "mmap_boundary.bin")
		if err := os.WriteFile(pFile, blob, 0o644); err != nil {
			t.Fatal(err)
		}

		// Exceeding maxMem by 1 byte must return ErrLimitExceeded without mapping/allocating:
		if _, clean, err := readBoundedFile(pFile, int64(sz-1)); err == nil {
			clean()
			t.Fatalf("sz=%d expected ErrLimitExceeded when maxMem=%d", sz, sz-1)
		}

		got, clean, err := readBoundedFile(pFile, int64(sz))
		if err != nil {
			t.Fatalf("sz=%d readBoundedFile failed: %v", sz, err)
		}
		eq := bytes.Equal(got, blob)
		clean()
		clean() // idempotent double-cleanup check
		if !eq {
			t.Fatalf("sz=%d readBoundedFile content mismatch", sz)
		}
	}
}
