package zm_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/townsendmerino/zm"
)

func makeF(n int) string {
	return fmt.Sprintf("func Foo(x int) int {\n\ty := x + %d\n\tz := y * 2\n\treturn z + x\n}\n", n)
}

func makeVars(prefix string, count int) string {
	var sb strings.Builder
	for i := range count {
		fmt.Fprintf(&sb, "var %s%d = %d\n", prefix, i, i)
	}
	return sb.String()
}

func TestSonnetCriticalAndHighRegressions(t *testing.T) {
	// C1: Stripping trailing newline on one side while other side appends a line must NOT glue `"b"` + `"c\n"` into `"bc\n"`!
	t.Run("C1_dropped_trailing_newline_no_line_gluing", func(t *testing.T) {
		base := []byte("a\nb\n")
		ours := []byte("x\na\nb")
		theirs := []byte("a\nb\nc\n")
		res := zm.Merge3(base, ours, theirs)
		if !res.HasConflicts {
			t.Fatalf("C1 expected conflict instead of gluing lines, got clean merge:\n%q", res.Merged)
		}
		if bytes.Contains(res.Merged, []byte("bc\n")) {
			t.Fatalf("C1 glued lines into 'bc':\n%q", res.Merged)
		}
	})

	// C2: Move-transported edit must splice at exact structural line range, NEVER inside an earlier identical string literal!
	t.Run("C2_move_splice_ignores_earlier_identical_string_literal", func(t *testing.T) {
		A := makeVars("a", 5)
		B := makeVars("b", 5)
		F := makeF(1)
		F9 := makeF(9)

		base := []byte(A + F + B)
		ours := []byte(A + B + "var usage = `\n" + F + "`\n" + F)
		theirs := []byte(A + F9 + B)

		res := zm.Merge3(base, ours, theirs)
		if res.HasConflicts {
			t.Fatalf("C2 expected clean merge, got conflicts:\n%s", res.Merged)
		}
		want := A + B + "var usage = `\n" + F + "`\n" + F9
		if string(res.Merged) != want {
			t.Fatalf("C2 wrong splice location!\ngot:\n%s\nwant:\n%s", res.Merged, want)
		}
	})

	// C3: Dual move to same anchor must NOT revert a surrounding line deletion made by theirs!
	t.Run("C3_dual_move_does_not_revert_surrounding_deletion", func(t *testing.T) {
		F := makeF(1)
		V := makeVars("v", 30)
		base := []byte(F + V + "old1 := 1\nold2 := 2\nZ := 0\n")
		ours := []byte(V + "old1 := 1\n" + F + "Z := 0\n")
		theirs := []byte(V + F + "Z := 0\n")

		res := zm.Merge3(base, ours, theirs)
		// Here ours deleted old2 and inserted F, while theirs deleted BOTH old1 & old2 and inserted F:
		// old1 must NEVER silently come back in a clean 0-conflict merge!
		if !res.HasConflicts && strings.Contains(string(res.Merged), "old1 := 1") {
			t.Fatalf("C3 silently resurrected deleted line old1 := 1 with 0 conflicts!\n%s", res.Merged)
		}
	})

	// H1: Moving the same function to two DIFFERENT destinations must raise a conflict, never duplicate `func Foo`!
	t.Run("H1_divergent_move_destinations_conflict", func(t *testing.T) {
		A := makeVars("a", 5)
		B := makeVars("b", 5)
		base := []byte(A + makeF(1) + B)
		ours := []byte(makeF(100) + A + B)
		theirs := []byte(A + B + makeF(200))

		m1 := zm.Merge3(base, ours, theirs)
		m2 := zm.Merge3(base, theirs, ours)
		if !m1.HasConflicts || !m2.HasConflicts {
			t.Fatalf("H1 expected conflict on divergent move destinations, got m1=%v m2=%v:\n%s", m1.HasConflicts, m2.HasConflicts, m1.Merged)
		}
	})

	// H2: Token merge is disabled by default so semantic clashes on the same line safely conflict!
	t.Run("H2_token_merge_disabled_by_default", func(t *testing.T) {
		base := []byte("if a < b {\n\tx := f(a, b)\n}\n")
		ours := []byte("if a <= b {\n\tx := g(a, b)\n}\n")
		theirs := []byte("if a < b-1 {\n\t// x := f(a, b)\n}\n")

		res := zm.Merge3(base, ours, theirs)
		if !res.HasConflicts {
			t.Fatalf("H2 expected conflict by default on same-line semantic clashes, got clean:\n%s", res.Merged)
		}
	})

	// H3: Deleting `func Foo` and adding a similar `func Bar` must NOT falsely transport Foo's bugfix into Bar!
	t.Run("H3_delete_Foo_add_Bar_preserves_modify_delete_conflict", func(t *testing.T) {
		A := makeVars("a", 5)
		B := makeVars("b", 5)
		F1 := makeF(1)
		F9 := makeF(9)
		Bar := "func Bar(x int) int {\n\ty := x + 1\n\tz := y * 2\n\tlog(z)\n\treturn z + x\n}\n"

		base := []byte(A + F1 + B)
		ours := []byte(A + B + Bar)
		theirs := []byte(A + F9 + B)

		res := zm.Merge3(base, ours, theirs)
		if !res.HasConflicts {
			t.Fatalf("H3 falsely grafted Foo's edit onto Bar without conflict!\n%s", res.Merged)
		}
	})

	// H4: Crafted 23-byte ZMP1 patch with newLen = 1<<62 or huge numOps must return ErrCorruptPatch/ErrLimitExceeded instantly without panic!
	t.Run("H4_malicious_23_byte_huge_newLen_patch", func(t *testing.T) {
		base := []byte("hello\n")
		crc := crc32.Checksum(base, crc32.MakeTable(crc32.Castagnoli))
		var patch []byte
		patch = append(patch, "ZMP1"...)
		var hdr [8]byte
		binary.LittleEndian.PutUint32(hdr[0:4], crc)
		binary.LittleEndian.PutUint32(hdr[4:8], 0)
		patch = append(patch, hdr[:]...)
		patch = binary.AppendUvarint(patch, uint64(len(base)))
		patch = binary.AppendUvarint(patch, uint64(1)<<62) // 4 EiB!
		patch = binary.AppendUvarint(patch, 0)

		if _, err := zm.ApplyPatch(base, patch); err == nil {
			t.Fatalf("H4 expected error on 4 EiB header patch, got nil")
		}

		// Huge numOps = 1<<46 on small newLen must also fail in <1ms without 66s spin:
		var patchSpin []byte
		patchSpin = append(patchSpin, "ZMP1"...)
		patchSpin = append(patchSpin, hdr[:]...)
		patchSpin = binary.AppendUvarint(patchSpin, uint64(len(base)))
		patchSpin = binary.AppendUvarint(patchSpin, uint64(1)<<46)
		patchSpin = binary.AppendUvarint(patchSpin, uint64(1)<<45)
		if _, err := zm.ApplyPatch(base, patchSpin); err == nil {
			t.Fatalf("H4 expected instant error on huge numOps patch")
		}
	})

	// H5 + M2 + M5: Symlinked directory roots, retargeted inner symlinks, empty added file, and `git apply` on directory `diff -u`!
	t.Run("H5_M2_M5_symlink_roots_empty_files_and_git_apply_dir_diff", func(t *testing.T) {
		tmp := t.TempDir()
		realA := filepath.Join(tmp, "realA")
		realB := filepath.Join(tmp, "realB")
		os.MkdirAll(realA, 0o755)
		os.MkdirAll(realB, 0o755)

		body := "package p\n\nfunc Alpha() int {\n\tx := 1\n\ty := 2\n\treturn x + y\n}\n"
		os.WriteFile(filepath.Join(realA, "old_name.go"), []byte(body), 0o644)
		os.WriteFile(filepath.Join(realB, "new_name.go"), []byte(strings.Replace(body, "x := 1", "x := 10", 1)), 0o644)
		os.WriteFile(filepath.Join(realB, "empty.txt"), nil, 0o644)

		linkA := filepath.Join(tmp, "linkA")
		linkB := filepath.Join(tmp, "linkB")
		os.Symlink(realA, linkA)
		os.Symlink(realB, linkB)

		dres, err := zm.DiffDir(linkA, linkB)
		if err != nil {
			t.Fatal(err)
		}
		if len(dres.Entries) != 2 {
			t.Fatalf("H5/M5 expected 2 entries (rename + empty file) via symlinked roots, got %d: %+v", len(dres.Entries), dres.Entries)
		}
		var structOut bytes.Buffer
		_ = dres.FormatStructural(&structOut)
		if !strings.Contains(structOut.String(), "empty.txt") {
			t.Fatalf("M5 structural diff omitted added empty file:\n%s", structOut.String())
		}

		// M2: Verify `dres.FormatUnified` applies cleanly with real `git apply`!
		applyDir := filepath.Join(tmp, "applyTarget")
		os.MkdirAll(applyDir, 0o755)
		os.WriteFile(filepath.Join(applyDir, "old_name.go"), []byte(body), 0o644)
		var unifPatch bytes.Buffer
		if err := dres.FormatUnified(&unifPatch); err != nil {
			t.Fatal(err)
		}
		patchPath := filepath.Join(tmp, "dir.patch")
		os.WriteFile(patchPath, unifPatch.Bytes(), 0o644)

		gitInit := exec.Command("git", "init")
		gitInit.Dir = applyDir
		_ = gitInit.Run()
		gitApply := exec.Command("git", "apply", patchPath)
		gitApply.Dir = applyDir
		if out, err := gitApply.CombinedOutput(); err != nil {
			t.Fatalf("M2 git apply failed on DirDiffResult.FormatUnified: %v\n%s\nPatch:\n%s", err, out, unifPatch.String())
		}
		if _, err := os.Stat(filepath.Join(applyDir, "new_name.go")); err != nil {
			t.Fatalf("M2 renamed new_name.go missing after git apply: %v", err)
		}
		if _, err := os.Stat(filepath.Join(applyDir, "empty.txt")); err != nil {
			t.Fatalf("M2 added empty.txt missing after git apply: %v", err)
		}
	})

	// H6: Dedenting a statement inside a moved Python function MUST NOT be labeled "re-indented" with hidden inner diff!
	t.Run("H6_python_non_uniform_dedent_shows_inner_diff", func(t *testing.T) {
		oldPy := []byte("def keep():\n    return 1\n\ndef cleanup(p, dry):\n    if not dry:\n        log(p)\n        os.remove(p)\n    return True\n")
		// Move cleanup above keep AND dedent `os.remove(p)` out of `if not dry:`!
		newPy := []byte("def cleanup(p, dry):\n    if not dry:\n        log(p)\n    os.remove(p)\n    return True\n\ndef keep():\n    return 1\n")

		dr := zm.Diff(oldPy, newPy)
		var out bytes.Buffer
		if err := dr.FormatStructural(&out, "a/app.py", "b/app.py"); err != nil {
			t.Fatal(err)
		}
		s := out.String()
		if strings.Contains(s, "re-indented)") {
			t.Fatalf("H6 falsely labeled non-uniform Python dedent as pure re-indented:\n%s", s)
		}
		if !strings.Contains(s, "os.remove(p)") {
			t.Fatalf("H6 hid semantic os.remove(p) dedent change from structural diff:\n%s", s)
		}
	})

	// M4 + Low: CLI atomic rename replaces inode (doesn't truncate in place) & CRLF conflict markers!
	t.Run("M4_atomic_cli_write_and_CRLF_conflict_markers", func(t *testing.T) {
		// CRLF conflict markers:
		res := zm.Merge3([]byte("a\r\nb\r\n"), []byte("a\r\nX\r\n"), []byte("a\r\nY\r\n"))
		if !res.HasConflicts || !bytes.Contains(res.Merged, []byte("<<<<<<< ours\r\n")) || !bytes.Contains(res.Merged, []byte("=======\r\n")) {
			t.Fatalf("expected CRLF conflict markers on CRLF files, got %q", res.Merged)
		}

		// Atomic write replaces inode on `zm merge --git-driver`:
		tmp := t.TempDir()
		zmBin := filepath.Join(tmp, "zm")
		if runtime.GOOS == "windows" {
			zmBin += ".exe"
		}
		buildCmd := exec.Command("go", "build", "-o", zmBin, "./cmd/zm")
		buildCmd.Env = append(os.Environ(), "GOWORK=off")
		if out, err := buildCmd.CombinedOutput(); err != nil {
			t.Fatalf("build zm: %v\n%s", err, out)
		}
		fb := filepath.Join(tmp, "base")
		fo := filepath.Join(tmp, "ours")
		ft := filepath.Join(tmp, "theirs")
		os.WriteFile(fb, []byte("a\nb\n"), 0o600)
		os.WriteFile(fo, []byte("A\nb\n"), 0o600)
		os.WriteFile(ft, []byte("a\nB\n"), 0o600)

		foOrigLink := filepath.Join(tmp, "ours.orig_hardlink")
		if err := os.Link(fo, foOrigLink); err != nil {
			t.Fatalf("os.Link: %v", err)
		}

		// Verify `-p` with `--git-driver` prints to stdout WITHOUT modifying `ours`:
		outP, err := exec.Command(zmBin, "merge", "--git-driver", "-p", fb, fo, ft).CombinedOutput()
		if err != nil || string(outP) != "A\nB\n" {
			t.Fatalf("merge --git-driver -p failed: %v %q", err, outP)
		}
		unchangedOurs, _ := os.ReadFile(fo)
		if string(unchangedOurs) != "A\nb\n" {
			t.Fatalf("-p still overwrote ours!")
		}

		// Now run real `--git-driver` and verify atomic rename replaced `ours` without mutating `ours.orig_hardlink`:
		if out, err := exec.Command(zmBin, "merge", "--git-driver", fb, fo, ft).CombinedOutput(); err != nil {
			t.Fatalf("merge --git-driver failed: %v %s", err, out)
		}
		mergedOurs, _ := os.ReadFile(fo)
		origHardlinkBytes, _ := os.ReadFile(foOrigLink)
		if string(mergedOurs) != "A\nB\n" || string(origHardlinkBytes) != "A\nb\n" {
			t.Fatalf("M4 atomic rename failed: ours=%q origHardlink=%q", mergedOurs, origHardlinkBytes)
		}
		fiOrig, _ := os.Stat(foOrigLink)
		fiAfter, _ := os.Stat(fo)
		if os.SameFile(fiOrig, fiAfter) {
			t.Fatalf("M4 expected atomic rename to replace file inode, but os.SameFile returned true")
		}
		if runtime.GOOS != "windows" && fiAfter.Mode().Perm() != 0o600 {
			t.Fatalf("M4 expected 0600 mode preserved, got %o", fiAfter.Mode().Perm())
		}

		// M6: WithMaxMemory enforced on Merge3 and CreatePatch:
		mLim := zm.Merge3([]byte("hello\n"), []byte("world\n"), []byte("there\n"), zm.WithMaxMemory(4))
		if !errors.Is(mLim.Err, zm.ErrLimitExceeded) {
			t.Fatalf("M6 expected ErrLimitExceeded on Merge3, got %v", mLim.Err)
		}
		if _, err := zm.CreatePatch([]byte("hello\n"), []byte("world\n"), zm.WithMaxMemory(4)); !errors.Is(err, zm.ErrLimitExceeded) {
			t.Fatalf("M6 expected ErrLimitExceeded on CreatePatch, got %v", err)
		}
	})

	// Pass 2 Regressions: nested Host/Guest inherited preConf (#1), 63%-similar divergent dual move (#2),
	// modify+move vs delete with trailing blank line (#3), hostile symlink target newline patch injection (#4),
	// file->symlink replacement order + 0755 executable mode + tab filename in `git apply`, Diff WithMaxMemory, and symlink in-place write!
	t.Run("Pass2_inherited_preConf_divergent_low_sim_patch_injection_and_modes", func(t *testing.T) {
		// #1: Nested Host/Guest where Guest has an inner conflict and Host is moved: HasConflicts MUST be true!
		hostBase := "func Host(a int) int {\n\tr := a * 2\n\ts := r + 1\n\treturn s\n}\n"
		guestBase := "func Guest(b int) int {\n\tv := b + 10\n\tw := v * 3\n\treturn w\n}\n"
		filler := makeVars("k", 15)
		base1 := []byte(filler + hostBase + filler + guestBase)
		// Ours moves Guest right next to/inside Host area and edits Guest `b + 10` -> `b + 20`
		guestOurs := strings.Replace(guestBase, "b + 10", "b + 20", 1)
		ours1 := []byte(filler + "func Host(a int) int {\n\tr := a * 2\n" + guestOurs + "\ts := r + 1\n\treturn s\n}\n" + filler)
		// Theirs moves Host to top and edits Guest `b + 10` -> `b + 99`!
		guestTheirs := strings.Replace(guestBase, "b + 10", "b + 99", 1)
		theirs1 := []byte(hostBase + filler + filler + guestTheirs)

		m1 := zm.Merge3(base1, ours1, theirs1)
		if !m1.HasConflicts && bytes.Contains(m1.Merged, []byte("<<<<<<<")) {
			t.Fatalf("Pass2 #1 CRITICAL: HasConflicts=false while Merged contains conflict markers!\n%s", m1.Merged)
		}
		if !m1.HasConflicts {
			t.Fatalf("Pass2 #1 expected conflict on colliding Guest edit")
		}

		// #2: Both sides move F1 to different places while ours rewrites 2 of 5 body lines (~63% similar) -> MUST conflict, not duplicate F1!
		f1 := "func F1(x int) int {\n\ta := x + 1\n\tb := a * 2\n\tc := b - 3\n\td := c + 4\n\treturn d\n}\n\n"
		f7 := strings.ReplaceAll(makeF(7), "Foo", "F7") + "\n"
		f12 := strings.ReplaceAll(makeF(12), "Foo", "F12") + "\n"
		f1Edited := "func F1(x int) int {\n\ta := x + 100\n\tb := a * 999\n\tc := b - 3\n\td := c + 4\n\treturn d\n}\n\n"
		m2 := zm.Merge3([]byte(f1+f7+f12), []byte(f7+f1Edited+f12), []byte(f7+f12+f1))
		if !m2.HasConflicts {
			t.Fatalf("Pass2 #2 expected divergent move conflict on 63%%-similar F1, got clean duplicate:\n%s", m2.Merged)
		}

		// #3: Ours moves + edits F; theirs deletes F (including trailing blank line!) -> MUST raise modify/delete conflict!
		m3 := zm.Merge3([]byte(f1+f7+f12), []byte(f7+f1Edited+f12), []byte(f7+f12))
		if !m3.HasConflicts {
			t.Fatalf("Pass2 #3 expected modify/delete conflict when moved+edited F1 was deleted by theirs, got clean:\n%s", m3.Merged)
		}

		// #4: Hostile symlink target containing `\n` MUST fail FormatUnified with ErrUnsafeSymlinkTarget!
		tmp := t.TempDir()
		dOld := filepath.Join(tmp, "dOld")
		dNew := filepath.Join(tmp, "dNew")
		os.MkdirAll(dOld, 0o755)
		os.MkdirAll(dNew, 0o755)
		evilTarget := "t\ndiff --git a/PWNED b/PWNED\nnew file mode 100755\n--- /dev/null\n+++ b/PWNED\n@@ -0,0 +1 @@\n+injected"
		os.Symlink(evilTarget, filepath.Join(dNew, "evil_link"))
		evilRes, err := zm.DiffDir(dOld, dNew)
		if err != nil {
			t.Fatal(err)
		}
		var patchBuf bytes.Buffer
		if err := evilRes.FormatUnified(&patchBuf); !errors.Is(err, zm.ErrUnsafeSymlinkTarget) {
			t.Fatalf("Pass2 #4 expected ErrUnsafeSymlinkTarget, got %v", err)
		}

		// Verify C-style Git header escaping for tabs/quotes across all platforms (including Windows NTFS):
		var tabHdrBuf bytes.Buffer
		if err := zm.Diff([]byte("a\n"), []byte("b\n")).FormatUnified(&tabHdrBuf, "a/tab\tfile.txt", "b/tab\tfile.txt"); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(tabHdrBuf.String(), "\"a/tab\\tfile.txt\"") {
			t.Fatalf("expected C-quoted tab header path, got:\n%s", tabHdrBuf.String())
		}

		// Medium: File -> Symlink replacement, +x 0755 script, and special filename in `git apply`!
		gOld := filepath.Join(tmp, "gOld")
		gNew := filepath.Join(tmp, "gNew")
		os.MkdirAll(gOld, 0o755)
		os.MkdirAll(gNew, 0o755)
		os.WriteFile(filepath.Join(gOld, "replace_me"), []byte("regular file\n"), 0o644)
		if err := os.Symlink("target.txt", filepath.Join(gNew, "replace_me")); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("skipping symlink replacement check without Windows symlink privilege: %v", err)
			}
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(gNew, "run.sh"), []byte("#!/bin/sh\necho ok\n"), 0o755)
		os.WriteFile(filepath.Join(gNew, "space file.txt"), []byte("hello space\n"), 0o644)
		if runtime.GOOS != "windows" {
			if err := os.WriteFile(filepath.Join(gNew, "tab\tfile.txt"), []byte("hello tab\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		gRes, err := zm.DiffDir(gOld, gNew)
		if err != nil {
			t.Fatal(err)
		}
		patchBuf.Reset()
		if err := gRes.FormatUnified(&patchBuf); err != nil {
			t.Fatalf("FormatUnified failed: %v", err)
		}
		pFile := filepath.Join(tmp, "good.patch")
		os.WriteFile(pFile, patchBuf.Bytes(), 0o644)

		gApply := filepath.Join(tmp, "gApply")
		os.MkdirAll(gApply, 0o755)
		os.WriteFile(filepath.Join(gApply, "replace_me"), []byte("regular file\n"), 0o644)
		initCmd := exec.Command("git", "init")
		initCmd.Dir = gApply
		_ = initCmd.Run()
		cfgCRLF := exec.Command("git", "config", "core.autocrlf", "false")
		cfgCRLF.Dir = gApply
		_ = cfgCRLF.Run()
		appCmd := exec.Command("git", "apply", pFile)
		appCmd.Dir = gApply
		if out, err := appCmd.CombinedOutput(); err != nil {
			t.Fatalf("git apply failed on file->symlink + 0755 + special filename: %v\n%s\nPatch:\n%s", err, out, patchBuf.String())
		}
		if _, err := os.Stat(filepath.Join(gApply, "space file.txt")); err != nil {
			t.Fatalf("expected space file.txt after git apply: %v", err)
		}
		if runtime.GOOS != "windows" {
			fiRun, err := os.Stat(filepath.Join(gApply, "run.sh"))
			if err != nil || (fiRun.Mode().Perm()&0o111) == 0 {
				t.Fatalf("expected run.sh to have +x executable bit after git apply, got %v", fiRun)
			}
			lfiRep, err := os.Lstat(filepath.Join(gApply, "replace_me"))
			if err != nil || (lfiRep.Mode()&os.ModeSymlink) == 0 {
				t.Fatalf("expected replace_me to become symlink after git apply, got %v", lfiRep)
			}
		} else {
			if _, err := os.Lstat(filepath.Join(gApply, "replace_me")); err != nil {
				t.Fatalf("expected replace_me to exist after git apply on Windows: %v", err)
			}
		}

		// Medium: Diff enforces WithMaxMemory directly!
		drLim := zm.Diff(bytes.Repeat([]byte("a\n"), 5000), bytes.Repeat([]byte("b\n"), 5000), zm.WithMaxMemory(64))
		if !errors.Is(drLim.Err, zm.ErrLimitExceeded) {
			t.Fatalf("expected Diff WithMaxMemory ErrLimitExceeded, got %v", drLim.Err)
		}

		// Pass 3 Post-Opt Regressions: EOF block without trailing '\n' transported to non-EOF must conflict (never glue lines)!
		eofFn := "func TailFunc(x int) int {\n\ty := x + 1\n\tz := y * 2\n\treturn z\n}\n"
		eofFnNoNL := "func TailFunc(x int) int {\n\ty := x + 99\n\tz := y * 2\n\treturn z\n}" // stripped trailing '\n' at EOF!
		leadVars := makeVars("m", 12)
		baseEOF := []byte(leadVars + eofFn)
		oursMovedTop := []byte(eofFn + leadVars)
		theirsStrippedEOF := []byte(leadVars + eofFnNoNL)
		mFwd := zm.Merge3(baseEOF, oursMovedTop, theirsStrippedEOF)
		mRev := zm.Merge3(baseEOF, theirsStrippedEOF, oursMovedTop)
		if !mFwd.HasConflicts || !mRev.HasConflicts {
			t.Fatalf("expected conflict when transporting EOF block without trailing newline to non-EOF, got fwd=%v rev=%v:\n%q", mFwd.HasConflicts, mRev.HasConflicts, mFwd.Merged)
		}
		if bytes.Contains(mFwd.Merged, []byte("}var m0")) || bytes.Contains(mRev.Merged, []byte("}var m0")) {
			t.Fatalf("glued '}var m0' across transported EOF block without newline!\n%q", mFwd.Merged)
		}
	})
}
