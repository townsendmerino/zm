package zm_test

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/townsendmerino/zm"
)

func buildSyntheticBinary(size int, tag byte, nulOffsets ...int) []byte {
	if size == 0 {
		return []byte{}
	}
	b := make([]byte, size)
	for i := range b {
		if i%40 == 39 {
			b[i] = '\n'
		} else {
			b[i] = byte('A' + ((i + int(tag)) % 26))
		}
	}
	// Optional PNG/ELF header flavor when large enough
	if size >= 8 && tag == 'P' {
		copy(b[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	} else if size >= 4 && tag == 'E' {
		copy(b[:4], []byte{0x7f, 'E', 'L', 'F'})
	}
	for _, off := range nulOffsets {
		if off >= 0 && off < size {
			b[off] = 0x00
		}
	}
	return b
}

func TestIsBinary(t *testing.T) {
	if zm.IsBinary(nil) || zm.IsBinary([]byte{}) {
		t.Fatal("empty slice reported as binary")
	}
	if zm.IsBinary([]byte("plain ASCII\nand UTF-8 αβγ 🚀\r\n")) {
		t.Fatal("valid UTF-8 text reported as binary")
	}
	for _, off := range []int{0, 1, 63, 64, 65, 7999, 20000, 65536} {
		buf := bytes.Repeat([]byte("x"), off+16)
		buf[off] = 0
		if !zm.IsBinary(buf) {
			t.Fatalf("IsBinary missed NUL at offset %d", off)
		}
	}
}

func TestMerge3BinarySafety(t *testing.T) {
	// 1. Trivial 3-way binary merges (ours == theirs, base == ours, base == theirs) must succeed cleanly!
	pngBase := buildSyntheticBinary(4096, 'P', 8, 12, 2048)
	pngV2 := bytes.Clone(pngBase)
	copy(pngV2[100:116], []byte("IDAT_UPDATED_V2!"))

	if m := zm.Merge3(pngBase, pngV2, pngV2); m.HasConflicts || !bytes.Equal(m.Merged, pngV2) {
		t.Fatalf("ours == theirs binary fast-path failed: conflicts=%v", m.HasConflicts)
	}
	if m := zm.Merge3(pngBase, pngBase, pngV2); m.HasConflicts || !bytes.Equal(m.Merged, pngV2) {
		t.Fatalf("base == ours binary fast-forward failed: conflicts=%v", m.HasConflicts)
	}
	if m := zm.Merge3(pngBase, pngV2, pngBase); m.HasConflicts || !bytes.Equal(m.Merged, pngV2) {
		t.Fatalf("base == theirs binary keep-ours failed: conflicts=%v", m.HasConflicts)
	}

	// 2. Concurrent edits in separate newline-delimited regions of PNG, ELF, UTF-16, and late-NUL blobs
	// (NUL at offset 0, 7999, and 20000) MUST NOT line-splice binary bytes or inject ASCII <<<<<<< markers!
	type binCase struct {
		name   string
		nulOff int
		tag    byte
	}
	cases := []binCase{
		{name: "PNG_nul_at_0", nulOff: 0, tag: 'P'},
		{name: "ELF_nul_at_7999", nulOff: 7999, tag: 'E'},
		{name: "Late_nul_at_20000", nulOff: 20000, tag: 'B'},
		{name: "UTF16LE_blob", nulOff: 1, tag: 'U'},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := buildSyntheticBinary(24000, tc.tag, tc.nulOff)
			if tc.tag == 'U' {
				// UTF-16LE ASCII pattern: every odd byte is 0x00, with 0x0A,0x00 newlines
				for i := 0; i+1 < len(base); i += 2 {
					if (i/2)%32 == 31 {
						base[i] = '\n'
					} else {
						base[i] = 'a' + byte((i/2)%26)
					}
					base[i+1] = 0x00
				}
			}
			ours := bytes.Clone(base)
			theirs := bytes.Clone(base)
			// Disjoint edits separated by hundreds of '\n' lines so a text merger would silently splice them:
			copy(ours[120:136], []byte("OURS_HEADER_EDIT"))
			copy(theirs[22000:22018], []byte("THEIRS_FOOTER_EDIT"))

			for _, optSets := range [][]zm.Option{
				nil,
				{zm.WithTokenMerge(true)},
				{zm.WithDetectMoves(false)},
				{zm.WithDetectMoves(false), zm.WithTokenMerge(true)},
			} {
				m := zm.Merge3(base, ours, theirs, optSets...)
				if !m.HasConflicts || m.Conflicts != 1 || !m.IsBinary {
					t.Fatalf("expected HasConflicts=true Conflicts=1 IsBinary=true, got %+v", m)
				}
				if !bytes.Equal(m.Merged, ours) {
					t.Fatalf("expected Merged to preserve ours intact without splicing theirs or markers")
				}
				if bytes.Contains(m.Merged, []byte("<<<<<<<")) || bytes.Contains(m.Merged, []byte("THEIRS_FOOTER_EDIT")) {
					t.Fatalf("binary Merge3 corrupted binary payload with markers or spliced theirs bytes")
				}
			}
		})
	}

	// Also verify when base is pure text while ONLY ours or ONLY theirs introduces binary NUL bytes:
	textBase := bytes.Repeat([]byte("line of normal text\n"), 600)
	textOurs := append([]byte("ours header\n"), textBase...)
	binTheirs := append(bytes.Clone(textBase), "footer\x00binary\n"...)
	for _, pair := range [][2][]byte{{textOurs, binTheirs}, {binTheirs, textOurs}} {
		m := zm.Merge3(textBase, pair[0], pair[1])
		if !m.HasConflicts || !m.IsBinary || !bytes.Equal(m.Merged, pair[0]) {
			t.Fatalf("expected binary conflict when one branch introduces NUL, got %+v", m)
		}
	}

	// 3. End-to-end CLI `zm merge --git-driver` binary conflict protection:
	// Exit code MUST be 1, stderr MUST explain binary refusal, and %A (ours) MUST NOT be overwritten with <<<<<<<!
	tmp := t.TempDir()
	zmBin := filepath.Join(tmp, "zm")
	if runtime.GOOS == "windows" {
		zmBin += ".exe"
	}
	buildCmd := exec.Command("go", "build", "-o", zmBin, "./cmd/zm")
	buildCmd.Env = append(os.Environ(), "GOWORK=off")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build cmd/zm: %v\n%s", err, out)
	}

	base := buildSyntheticBinary(2048, 'P', 8, 512)
	ours := bytes.Clone(base)
	theirs := bytes.Clone(base)
	copy(ours[32:48], []byte("OURS_CHUNK_DATA!"))
	copy(theirs[1800:1816], []byte("THEIR_CHUNK_DATA"))

	fBase := filepath.Join(tmp, "base.png")
	fOurs := filepath.Join(tmp, "ours.png")
	fTheirs := filepath.Join(tmp, "theirs.png")
	if err := os.WriteFile(fBase, base, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fOurs, ours, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fTheirs, theirs, 0o644); err != nil {
		t.Fatal(err)
	}

	fiBefore, err := os.Stat(fOurs)
	if err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	cmd := exec.Command(zmBin, "merge", "--git-driver", fBase, fOurs, fTheirs)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("expected exit code 1 on binary merge conflict, got err=%v", err)
	}
	if !strings.Contains(stderr.String(), "cannot merge binary files") {
		t.Fatalf("expected binary error message on stderr, got %q", stderr.String())
	}
	gotOurs, err := os.ReadFile(fOurs)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotOurs, ours) {
		t.Fatalf("--git-driver altered %%A on binary conflict!")
	}
	fiAfter, err := os.Stat(fOurs)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(fiBefore, fiAfter) {
		t.Fatalf("expected %%A inode untouched on binary conflict")
	}

	// Trivial binary fast-forward via --git-driver MUST exit 0 and update %A cleanly:
	if err := os.WriteFile(fOurs, base, 0o644); err != nil {
		t.Fatal(err)
	}
	ffOut, err := exec.Command(zmBin, "merge", "--git-driver", fBase, fOurs, fTheirs).CombinedOutput()
	if err != nil {
		t.Fatalf("expected trivial binary fast-forward to exit 0, got %v: %s", err, ffOut)
	}
	gotFF, _ := os.ReadFile(fOurs)
	if !bytes.Equal(gotFF, theirs) {
		t.Fatalf("expected trivial binary fast-forward to write theirs into %%A")
	}
}

func TestDiffAndDiffDirBinaryHandling(t *testing.T) {
	// 1. Single-file Diff, FormatUnified, and FormatStructural (including control-char stripping):
	binA := buildSyntheticBinary(256, 'P', 8, 128)
	binB := bytes.Clone(binA)
	binB[200] ^= 0xFF
	binB = append(binB, 0x00, 0x42)

	if same := zm.Diff(binA, binA); same.HasChanges() {
		t.Fatal("identical binary slices reported HasChanges() = true")
	}

	dr := zm.Diff(binA, binB)
	if !dr.IsBinary || !dr.HasChanges() || len(dr.Moves) != 0 {
		t.Fatalf("unexpected DiffResult on binary pair: IsBinary=%v HasChanges=%v Moves=%d", dr.IsBinary, dr.HasChanges(), len(dr.Moves))
	}

	var uBuf, sBuf bytes.Buffer
	if err := dr.FormatUnified(&uBuf, "a/logo.png", "b/logo.png"); err != nil {
		t.Fatal(err)
	}
	if uBuf.String() != "Binary files a/logo.png and b/logo.png differ\n" {
		t.Fatalf("unexpected FormatUnified binary output: %q", uBuf.String())
	}
	if zm.IsBinary(uBuf.Bytes()) {
		t.Fatal("FormatUnified emitted raw NUL bytes")
	}

	// Hostile control chars in label must be stripped in FormatStructural:
	if err := dr.FormatStructural(&sBuf, "a/logo\n\x00\x1b.png", "b/logo\r\t.png"); err != nil {
		t.Fatal(err)
	}
	wantStruct := "binary files a/logo.png and b/logo.png differ (256 B -> 258 B)\n"
	if sBuf.String() != wantStruct {
		t.Fatalf("FormatStructural binary summary mismatch:\ngot  %q\nwant %q", sBuf.String(), wantStruct)
	}

	// 2. Directory DiffDir with modified, added, deleted, exact-renamed, and near-identical binary blobs:
	dirA := t.TempDir()
	dirB := t.TempDir()

	// Modified binary (> 64 KiB to exercise compareOrLoadLargePair binary mismatch path too):
	largeBinA := buildSyntheticBinary(70000, 'P', 8, 66000)
	largeBinB := bytes.Clone(largeBinA)
	largeBinB[68000] ^= 0x55
	os.WriteFile(filepath.Join(dirA, "mod.png"), largeBinA, 0o644)
	os.WriteFile(filepath.Join(dirB, "mod.png"), largeBinB, 0o644)

	// Unchanged large binary (> 64 KiB):
	os.WriteFile(filepath.Join(dirA, "same.png"), largeBinA, 0o644)
	os.WriteFile(filepath.Join(dirB, "same.png"), largeBinA, 0o644)

	// Exact byte-identical binary rename:
	exactBin := buildSyntheticBinary(1024, 'E', 0, 500)
	os.WriteFile(filepath.Join(dirA, "old_icon.bin"), exactBin, 0o644)
	os.MkdirAll(filepath.Join(dirB, "assets"), 0o755)
	os.WriteFile(filepath.Join(dirB, "assets", "new_icon.bin"), exactBin, 0o644)

	// Near-identical (95% same lines + embedded NUL) deleted & added binary files:
	// MUST NOT fuzzy-pair as FileRenamed and MUST NOT produce bogus CrossFileMoves!
	codeLikeBinOld := []byte("func SharedBinaryFunc(x int) int {\n\ta := x + 1\n\tb := a * 2\n\tc := b + 3\n\treturn c\n}\n\x00v1\n")
	codeLikeBinNew := []byte("func SharedBinaryFunc(x int) int {\n\ta := x + 1\n\tb := a * 2\n\tc := b + 3\n\treturn c\n}\n\x00v2\n")
	os.WriteFile(filepath.Join(dirA, "del_blob.bin"), codeLikeBinOld, 0o644)
	os.WriteFile(filepath.Join(dirB, "add_blob.bin"), codeLikeBinNew, 0o644)

	dres, err := zm.DiffDir(dirA, dirB)
	if err != nil {
		t.Fatal(err)
	}
	if len(dres.CrossFileMoves) != 0 {
		t.Fatalf("expected 0 bogus CrossFileMoves across binary files, got %+v", dres.CrossFileMoves)
	}

	var sawMod, sawExactRename, sawDel, sawAdd bool
	for _, ent := range dres.Entries {
		switch {
		case ent.Kind == zm.FileModified && ent.NewPath == "mod.png":
			sawMod = ent.IsBinary && ent.Diff != nil && ent.Diff.IsBinary
		case ent.Kind == zm.FileRenamed && ent.OldPath == "old_icon.bin" && ent.NewPath == "assets/new_icon.bin":
			sawExactRename = ent.IsBinary && ent.Similarity == 1.0 && !ent.Diff.HasChanges()
		case ent.Kind == zm.FileDeleted && ent.OldPath == "del_blob.bin":
			sawDel = ent.IsBinary && ent.Diff != nil && ent.Diff.IsBinary
		case ent.Kind == zm.FileAdded && ent.NewPath == "add_blob.bin":
			sawAdd = ent.IsBinary && ent.Diff != nil && ent.Diff.IsBinary
		default:
			t.Fatalf("unexpected DiffDir entry (fuzzy binary rename or unchanged leak?): %+v", ent)
		}
	}
	if !sawMod || !sawExactRename || !sawDel || !sawAdd {
		t.Fatalf("missing expected binary entries: mod=%v rename=%v del=%v add=%v", sawMod, sawExactRename, sawDel, sawAdd)
	}

	var dirUnif, dirStruct bytes.Buffer
	if err := dres.FormatUnified(&dirUnif); err != nil {
		t.Fatal(err)
	}
	if err := dres.FormatStructural(&dirStruct); err != nil {
		t.Fatal(err)
	}
	if zm.IsBinary(dirUnif.Bytes()) || zm.IsBinary(dirStruct.Bytes()) {
		t.Fatal("directory formatters emitted raw NUL bytes")
	}
	unifStr := dirUnif.String()
	for _, wantSub := range []string{
		"Binary files a/mod.png and b/mod.png differ\n",
		"Binary files a/del_blob.bin and /dev/null differ\n",
		"Binary files /dev/null and b/add_blob.bin differ\n",
		"rename from old_icon.bin\nrename to assets/new_icon.bin\n",
	} {
		if !strings.Contains(unifStr, wantSub) {
			t.Fatalf("DirDiffResult.FormatUnified missing %q in:\n%s", wantSub, unifStr)
		}
	}

	// 3. Lossless ZMP1 CreatePatch / ApplyPatch across 0 B, 64 B, and 64 KiB + 1 B binary blobs:
	sizes := []int{0, 1, 64, 4096, (64 << 10) + 1}
	for _, szOld := range sizes {
		for _, szNew := range sizes {
			oldBlob := buildSyntheticBinary(szOld, 'P', 0, szOld/3, szOld-1)
			newBlob := buildSyntheticBinary(szNew, 'E', 0, szNew/2, szNew-1)
			if szOld > 32 && szNew > 32 {
				// Share an interior binary region to verify copy ops + literal ops mix cleanly:
				copy(newBlob[8:24], oldBlob[8:24])
			}
			patch, err := zm.CreatePatch(oldBlob, newBlob)
			if err != nil {
				t.Fatalf("CreatePatch(%d -> %d): %v", szOld, szNew, err)
			}
			got, err := zm.ApplyPatch(oldBlob, patch)
			if err != nil {
				t.Fatalf("ApplyPatch(%d -> %d): %v", szOld, szNew, err)
			}
			if !bytes.Equal(got, newBlob) {
				t.Fatalf("ZMP1 binary round-trip mismatch (%d -> %d)", szOld, szNew)
			}
		}
	}
}
