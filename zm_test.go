package zm_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/townsendmerino/zm"
)

func sampleCodeBase() string {
	return `package billing

import (
	"context"
	"errors"
	"fmt"
)

// DeprecatedLegacyV1 will be removed in the refactor branch.
func DeprecatedLegacyV1(id string) error {
	if id == "" {
		return errors.New("missing legacy id")
	}
	return nil
}

// ValidateOrder checks order invariants before charging.
func ValidateOrder(ctx context.Context, orderID string, cents int64) error {
	if orderID == "" {
		return errors.New("empty order id")
	}
	if cents <= 0 {
		return fmt.Errorf("invalid amount %d", cents)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

func FormatReceipt(orderID string, cents int64) string {
	dollars := cents / 100
	rem := cents % 100
	return fmt.Sprintf("Order %s: $%d.%02d", orderID, dollars, rem)
}

func DispatchWebhook(endpoint string, retries int, timeoutSec int) error {
	if endpoint == "" {
		return errors.New("empty endpoint")
	}
	for attempt := 0; attempt <= retries; attempt++ {
		if attempt == retries && timeoutSec <= 0 {
			return errors.New("webhook timed out")
		}
	}
	return nil
}
`
}

func TestMoveWithEditsStructuralCompactnessAndZMP1Integrity(t *testing.T) {
	oldSrc := []byte(sampleCodeBase())

	// Refactor: delete DeprecatedLegacyV1, move ValidateOrder to the bottom AND edit 1 line inside ValidateOrder!
	newSrc := []byte(`package billing

import (
	"context"
	"errors"
	"fmt"
)

func FormatReceipt(orderID string, cents int64) string {
	dollars := cents / 100
	rem := cents % 100
	return fmt.Sprintf("Order %s: $%d.%02d", orderID, dollars, rem)
}

func DispatchWebhook(endpoint string, retries int, timeoutSec int) error {
	if endpoint == "" {
		return errors.New("empty endpoint")
	}
	for attempt := 0; attempt <= retries; attempt++ {
		if attempt == retries && timeoutSec <= 0 {
			return errors.New("webhook timed out")
		}
	}
	return nil
}

// ValidateOrder checks order invariants before charging.
func ValidateOrder(ctx context.Context, orderID string, cents int64) error {
	if orderID == "" {
		return errors.New("empty order id")
	}
	if cents <= 0 || cents > 10_000_000_00 {
		return fmt.Errorf("invalid amount %d", cents)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}
`)

	res := zm.Diff(oldSrc, newSrc)
	if len(res.Moves) != 1 {
		t.Fatalf("expected 1 moved block (ValidateOrder isolated from deleted DeprecatedLegacyV1!), got %d", len(res.Moves))
	}
	mv := res.Moves[0]
	if mv.Exact || mv.Similarity < 0.70 {
		t.Fatalf("expected moved+edited ValidateOrder with high similarity, got Exact=%v Sim=%.2f", mv.Exact, mv.Similarity)
	}

	var structBuf, unifBuf bytes.Buffer
	if err := res.FormatStructural(&structBuf, "a/billing.go", "b/billing.go"); err != nil {
		t.Fatal(err)
	}
	if err := res.FormatUnified(&unifBuf, "a/billing.go", "b/billing.go"); err != nil {
		t.Fatal(err)
	}
	if structBuf.Len() >= unifBuf.Len() {
		t.Fatalf("expected structural diff (%d B) to be more compact than unified diff (%d B)", structBuf.Len(), unifBuf.Len())
	}

	// Verify FormatUnified applies cleanly with real `git apply` (cross-platform) and system `patch` (Unix)!
	tmp := t.TempDir()
	workFile := filepath.Join(tmp, "billing.go")
	patchFile := filepath.Join(tmp, "change.diff")
	if err := os.WriteFile(workFile, oldSrc, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(patchFile, unifBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	initGit := exec.Command("git", "init")
	initGit.Dir = tmp
	_ = initGit.Run()
	cfgGit := exec.Command("git", "config", "core.autocrlf", "false")
	cfgGit.Dir = tmp
	_ = cfgGit.Run()
	applyGit := exec.Command("git", "apply", patchFile)
	applyGit.Dir = tmp
	if out, err := applyGit.CombinedOutput(); err != nil {
		t.Fatalf("git apply failed on FormatUnified output: %v\n%s\nDiff:\n%s", err, out, unifBuf.String())
	}
	patchedGit, _ := os.ReadFile(workFile)
	if !bytes.Equal(patchedGit, newSrc) {
		t.Fatalf("git apply result differed from newSrc")
	}

	if patchBin, err := exec.LookPath("patch"); err == nil && runtime.GOOS != "windows" {
		if err := os.WriteFile(workFile, oldSrc, 0o644); err != nil {
			t.Fatal(err)
		}
		sysPatchFile := filepath.Join(tmp, "sys.diff")
		var sysUnif bytes.Buffer
		_ = res.FormatUnified(&sysUnif, workFile, workFile)
		if err := os.WriteFile(sysPatchFile, sysUnif.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(patchBin, "-s", workFile, sysPatchFile).CombinedOutput(); err != nil {
			t.Fatalf("system patch failed on FormatUnified output: %v\n%s\nDiff:\n%s", err, out, sysUnif.String())
		}
		patchedSys, _ := os.ReadFile(workFile)
		if !bytes.Equal(patchedSys, newSrc) {
			t.Fatalf("system patch result differed from newSrc")
		}
	}

	// Verify ZMP1 move-copy binary patch round-trip & 100% single-bit-flip corruption rejection!
	zmp, err := zm.CreatePatch(oldSrc, newSrc)
	if err != nil {
		t.Fatal(err)
	}
	got, err := zm.ApplyPatch(oldSrc, zmp)
	if err != nil {
		t.Fatalf("ApplyPatch: %v", err)
	}
	if !bytes.Equal(got, newSrc) {
		t.Fatal("ApplyPatch output mismatch")
	}

	// Flip 1 bit in every byte position of zmp -> must ALWAYS reject!
	for i := range len(zmp) {
		corrupt := bytes.Clone(zmp)
		corrupt[i] ^= 0x01
		if _, err := zm.ApplyPatch(oldSrc, corrupt); err == nil {
			t.Fatalf("corrupted patch at byte %d/%d was silently accepted!", i, len(zmp))
		}
	}
	// Wrong base -> ErrBaseMismatch:
	badBase := bytes.Clone(oldSrc)
	badBase[0] ^= 0xFF
	if _, err := zm.ApplyPatch(badBase, zmp); !errors.Is(err, zm.ErrBaseMismatch) {
		t.Fatalf("expected ErrBaseMismatch, got %v", err)
	}
	// MaxMemory enforcement:
	if _, err := zm.ApplyPatch(oldSrc, zmp, zm.WithMaxMemory(16)); !errors.Is(err, zm.ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded, got %v", err)
	}
}

func TestCrossFileMoveAndRenameDiffDir(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()

	// dirA has billing.go (with ValidateOrder + FormatReceipt) and old_util.go
	os.WriteFile(filepath.Join(dirA, "billing.go"), []byte(sampleCodeBase()), 0o644)
	utilContent := "package billing\n\nfunc clampInt(x, lo, hi int) int {\n\tif x < lo {\n\t\treturn lo\n\t}\n\tif x > hi {\n\t\treturn hi\n\t}\n\treturn x\n}\n"
	os.WriteFile(filepath.Join(dirA, "old_util.go"), []byte(utilContent), 0o644)

	// dirB extracts ValidateOrder out of billing.go into validator.go, and renames old_util.go -> math_util.go!
	billingWithoutValidate := strings.Replace(sampleCodeBase(), `// ValidateOrder checks order invariants before charging.
func ValidateOrder(ctx context.Context, orderID string, cents int64) error {
	if orderID == "" {
		return errors.New("empty order id")
	}
	if cents <= 0 {
		return fmt.Errorf("invalid amount %d", cents)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

`, "", 1)
	validatorGo := `package billing

import (
	"context"
	"errors"
	"fmt"
)

// ValidateOrder checks order invariants before charging.
func ValidateOrder(ctx context.Context, orderID string, cents int64) error {
	if orderID == "" {
		return errors.New("empty order id")
	}
	if cents <= 0 {
		return fmt.Errorf("invalid amount %d", cents)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}
`
	os.WriteFile(filepath.Join(dirB, "billing.go"), []byte(billingWithoutValidate), 0o644)
	os.WriteFile(filepath.Join(dirB, "validator.go"), []byte(validatorGo), 0o644)
	os.WriteFile(filepath.Join(dirB, "math_util.go"), []byte(utilContent), 0o644)

	dres, err := zm.DiffDir(dirA, dirB)
	if err != nil {
		t.Fatal(err)
	}

	foundRename := false
	for _, ent := range dres.Entries {
		if ent.Kind == zm.FileRenamed && ent.OldPath == "old_util.go" && ent.NewPath == "math_util.go" {
			foundRename = true
		}
	}
	if !foundRename {
		t.Fatalf("expected old_util.go -> math_util.go rename, got %+v", dres.Entries)
	}

	foundCrossMove := false
	for _, xm := range dres.CrossFileMoves {
		if xm.OldPath == "billing.go" && xm.NewPath == "validator.go" {
			foundCrossMove = true
		}
	}
	if !foundCrossMove {
		t.Fatalf("expected cross-file move billing.go -> validator.go, got %+v", dres.CrossFileMoves)
	}
}

func TestMerge3MoveAwareMatrixAndLiveGitDriver(t *testing.T) {
	base := []byte(sampleCodeBase())

	// Branch `ours`: deletes DeprecatedLegacyV1, moves ValidateOrder to EOF, AND adds an upper-bound check on `cents` at top of ValidateOrder,
	// AND updates retries int -> retries int64 on DispatchWebhook signature!
	ours := []byte(`package billing

import (
	"context"
	"errors"
	"fmt"
)

func FormatReceipt(orderID string, cents int64) string {
	dollars := cents / 100
	rem := cents % 100
	return fmt.Sprintf("Order %s: $%d.%02d", orderID, dollars, rem)
}

func DispatchWebhook(endpoint string, retries int64, timeoutSec int) error {
	if endpoint == "" {
		return errors.New("empty endpoint")
	}
	for attempt := int64(0); attempt <= retries; attempt++ {
		if attempt == retries && timeoutSec <= 0 {
			return errors.New("webhook timed out")
		}
	}
	return nil
}

// ValidateOrder checks order invariants before charging.
func ValidateOrder(ctx context.Context, orderID string, cents int64) error {
	if orderID == "" {
		return errors.New("empty order id: required")
	}
	if cents <= 0 {
		return fmt.Errorf("invalid amount %d", cents)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}
`)

	// Branch `theirs`: keeps ValidateOrder in its original place, fixes a bug in the `ctx.Err()` check at bottom of ValidateOrder,
	// AND updates `timeoutSec int` -> `timeoutMs int` on DispatchWebhook signature!
	// Wait: let's keep `for attempt := 0` unchanged in DispatchWebhook so only the signature line has dual non-overlapping token edits!
	oursCleanSig := bytes.ReplaceAll(ours, []byte("int64(0)"), []byte("0"))
	theirs := []byte(`package billing

import (
	"context"
	"errors"
	"fmt"
)

// DeprecatedLegacyV1 will be removed in the refactor branch.
func DeprecatedLegacyV1(id string) error {
	if id == "" {
		return errors.New("missing legacy id")
	}
	return nil
}

// ValidateOrder checks order invariants before charging.
func ValidateOrder(ctx context.Context, orderID string, cents int64) error {
	if orderID == "" {
		return errors.New("empty order id")
	}
	if cents <= 0 {
		return fmt.Errorf("invalid amount %d", cents)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("order context canceled: %w", err)
	}
	return nil
}

func FormatReceipt(orderID string, cents int64) string {
	dollars := cents / 100
	rem := cents % 100
	return fmt.Sprintf("Order %s: $%d.%02d", orderID, dollars, rem)
}

func DispatchWebhook(endpoint string, retries int, timeoutMs int) error {
	if endpoint == "" {
		return errors.New("empty endpoint")
	}
	for attempt := 0; attempt <= retries; attempt++ {
		if attempt == retries && timeoutSec <= 0 {
			return errors.New("webhook timed out")
		}
	}
	return nil
}
`)

	// 1. Forward merge (ours moved + edited, theirs edited in place, with opt-in WithTokenMerge):
	m1 := zm.Merge3(base, oursCleanSig, theirs, zm.WithTokenMerge(true))
	if m1.HasConflicts {
		t.Fatalf("expected 0 conflicts in move+edit 3-way merge, got %d:\n%s", m1.Conflicts, m1.Merged)
	}
	if m1.MovesTransported != 1 || m1.TokensMerged != 1 {
		t.Fatalf("expected MovesTransported=1 TokensMerged=1, got %+v", m1)
	}

	// 2. Reverse merge (theirs moved + edited, ours edited in place) MUST be 100% byte-identical!
	m2 := zm.Merge3(base, theirs, oursCleanSig, zm.WithTokenMerge(true))
	if m2.HasConflicts || !bytes.Equal(m1.Merged, m2.Merged) {
		t.Fatalf("Merge3 symmetry failed!\nforward:\n%s\nreverse:\n%s", m1.Merged, m2.Merged)
	}

	mergedStr := string(m1.Merged)
	if strings.Contains(mergedStr, "DeprecatedLegacyV1") {
		t.Fatalf("deleted DeprecatedLegacyV1 reappeared in merged output:\n%s", mergedStr)
	}
	if !strings.Contains(mergedStr, `empty order id: required`) || !strings.Contains(mergedStr, `order context canceled: %w`) {
		t.Fatalf("both branches' inner edits inside moved ValidateOrder were not preserved:\n%s", mergedStr)
	}
	if !strings.Contains(mergedStr, `func DispatchWebhook(endpoint string, retries int64, timeoutMs int) error`) {
		t.Fatalf("intra-line token merge failed:\n%s", mergedStr)
	}

	// 3. True overlapping conflict inside moved function MUST flag HasConflicts=true at moved destination!
	theirsConflicting := bytes.ReplaceAll(theirs, []byte(`"empty order id"`), []byte(`"orderID cannot be blank"`))
	mConf := zm.Merge3(base, oursCleanSig, theirsConflicting, zm.WithTokenMerge(true))
	if !mConf.HasConflicts || mConf.Conflicts != 1 {
		t.Fatalf("expected 1 true conflict when both branches edit same line inside moved function, got %+v", mConf)
	}
	if !bytes.Contains(mConf.Merged, []byte("<<<<<<<")) {
		t.Fatalf("missing conflict markers in true conflict")
	}

	// 4. Live `git merge` custom driver end-to-end integration test!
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

	repo := filepath.Join(tmp, "repo")
	os.MkdirAll(repo, 0o755)
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "core.autocrlf", "false")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	os.WriteFile(filepath.Join(repo, "billing.go"), base, 0o644)
	os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.go merge=zm\n"), 0o644)
	runGit("add", ".")
	runGit("commit", "-m", "base")

	runGit("checkout", "-b", "hotfix")
	os.WriteFile(filepath.Join(repo, "billing.go"), theirs, 0o644)
	runGit("commit", "-am", "hotfix inside ValidateOrder")

	runGit("checkout", "main")
	os.WriteFile(filepath.Join(repo, "billing.go"), oursCleanSig, 0o644)
	runGit("commit", "-am", "refactor move ValidateOrder and delete legacy")

	// First confirm standard `git merge-file` FAILS with a false conflict on these exact 3 files!
	fBase := filepath.Join(tmp, "base.go")
	fOurs := filepath.Join(tmp, "ours.go")
	fTheirs := filepath.Join(tmp, "theirs.go")
	os.WriteFile(fBase, base, 0o644)
	os.WriteFile(fOurs, oursCleanSig, 0o644)
	os.WriteFile(fTheirs, theirs, 0o644)
	if err := exec.Command("git", "merge-file", "-p", fOurs, fBase, fTheirs).Run(); err == nil {
		t.Fatalf("expected standard git merge-file to fail with false conflict!")
	}

	// Now configure `zm merge --git-driver --token-merge %O %A %B` and run real `git merge hotfix`!
	runGit("config", "merge.zm.name", "zm structural move-aware merge driver")
	runGit("config", "merge.zm.driver", fmt.Sprintf("'%s' merge --git-driver --token-merge %%O %%A %%B", filepath.ToSlash(zmBin)))
	runGit("merge", "--no-edit", "hotfix")

	gitMerged, err := os.ReadFile(filepath.Join(repo, "billing.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gitMerged, m1.Merged) {
		t.Fatalf("live git merge output differed from zm.Merge3!")
	}
}

func FuzzDiffAndPatchRoundTrip(f *testing.F) {
	f.Add([]byte("func a() {\n\tx := 1\n\ty := 2\n}\nfunc b() {\n\tz := 3\n}\n"),
		[]byte("func b() {\n\tz := 4\n}\nfunc a() {\n\tx := 1\n\ty := 2\n}\n"))
	f.Add([]byte("no trailing newline"), []byte("changed\nwith newline\n"))
	f.Fuzz(func(t *testing.T, oldB, newB []byte) {
		if len(oldB) > 32<<10 || len(newB) > 32<<10 {
			return
		}
		patch, err := zm.CreatePatch(oldB, newB)
		if err != nil {
			t.Fatalf("CreatePatch failed: %v", err)
		}
		got, err := zm.ApplyPatch(oldB, patch)
		if err != nil {
			t.Fatalf("ApplyPatch failed: %v", err)
		}
		if !bytes.Equal(got, newB) {
			t.Fatalf("ApplyPatch round-trip mismatch: got %d B, want %d B", len(got), len(newB))
		}
	})
}

func FuzzMerge3Symmetry(f *testing.F) {
	f.Add(
		[]byte("line1\nfunc m() {\n\ta := 1\n\tb := 2\n\tc := 3\n}\nlineEnd\n"),
		[]byte("line1\nlineEnd\nfunc m() {\n\ta := 10\n\tb := 2\n\tc := 3\n}\n"),
		[]byte("line1\nfunc m() {\n\ta := 1\n\tb := 2\n\tc := 30\n}\nlineEnd\n"),
	)
	f.Fuzz(func(t *testing.T, base, ours, theirs []byte) {
		if len(base) > 16<<10 || len(ours) > 16<<10 || len(theirs) > 16<<10 {
			return
		}
		m1 := zm.Merge3(base, ours, theirs)
		m2 := zm.Merge3(base, theirs, ours)
		if m1.HasConflicts != m2.HasConflicts {
			t.Fatalf("conflict asymmetry: forward=%v reverse=%v", m1.HasConflicts, m2.HasConflicts)
		}
		if !m1.HasConflicts && !bytes.Equal(m1.Merged, m2.Merged) {
			t.Fatalf("clean merge asymmetry!\nforward:\n%q\nreverse:\n%q", m1.Merged, m2.Merged)
		}
		// Clean-merge conflict-marker oracle: if inputs had no `<<<<<<<`, a clean merge must NEVER emit `<<<<<<<`!
		if !m1.HasConflicts && !bytes.Contains(base, []byte("<<<<<<<")) && !bytes.Contains(ours, []byte("<<<<<<<")) && !bytes.Contains(theirs, []byte("<<<<<<<")) {
			if bytes.Contains(m1.Merged, []byte("<<<<<<<")) {
				t.Fatalf("clean merge emitted hidden conflict markers!\n%s", m1.Merged)
			}
		}
	})
}
