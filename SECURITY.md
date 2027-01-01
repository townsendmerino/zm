# Security Policy & Threat Model

`zm` is designed to safely diff, patch, and 3-way merge **untrusted** source files, directory trees, and `ZMP1` patches in both Go libraries (`package zm`) and Git/CLI workflows (`cmd/zm`).

---

## Built-In Defenses Against Untrusted Input

### 1. Memory, Hash-Collision, & Integer-Overflow Governance (`WithMaxMemory` / `--max-memory`)
- **Zero-alloc Pass-1 validation & CLI memory bounds on `ApplyPatch`:** `ZMP1` patch headers validate unsigned `uvarint` lengths and `numOps` against actual patch byte sizes (`numOps <= (len(patch)-pos)/3`), then perform a zero-allocation Pass-1 op-stream check verifying that every copy/literal offset and length fits in bounds and sums to `newLen` before performing a single exact `newLen` allocation in Pass 2—defeating multi-exabyte `newLen` header bombs in constant time. Go callers applying untrusted patches should pass `zm.WithMaxMemory(...)`; the `zm apply` CLI enforces a safe `1 GiB` default `--max-memory` ceiling out of the box (`--max-memory 0` to disable), while `Diff`, `DiffDir`, `CreatePatch`, and `Merge3` enforce cumulative `WithMaxMemory` / `--max-memory` budgets across file reads and `lineInfo` index tables.
- **Per-process seeded line hashing:** `simd.HashBytes64` mixes a `crypto/rand` 64-bit per-process seed into every line's 64-bit `wymix` hash during `ScanDoc`, which `histogramState.internMiddle` uses to index open-addressed equivalence-class buckets (verified by exact byte equality), preventing crafted hash-collision inputs from degrading line interning to `O(N^2)`.
- **Dual Castagnoli `CRC-32C` verification:** Every `ZMP1` patch verifies `CRC-32C(oldBytes)` before applying and `CRC-32C(out)` before returning.

### 2. Semantic Merge Safety, Binary Isolation, & Atomic File Replacement
- **Declaration-identity & reorder merge guards:** Automatic 3-way merge move transport (`zm.Merge3`) verifies matching top-level declaration identifiers (e.g., `func Foo` never grafts edits onto a newly created `func Bar`, while still permitting clean in-place declaration renames paired with concurrent body edits), keeps clean-merge edits inside their enclosing top-level declarations without transporting ranges across declaration boundaries, requires uniform relative indentation deltas before labeling a move `"re-indented"`, raises explicit conflicts on divergent two-destination moves, conflicting reorders, or stripped trailing newlines, and keeps same-line `--token-merge` strictly opt-in. Top-level declaration tracking uses fast lexical and structural heuristics (handling raw/multiline strings, block comments, decorators, and multi-line signatures across Go, Rust, Python, JS/TS, and C/C++) rather than full compiler AST/type resolution, so merged code should always be verified by your project's compiler and test suite.
- **Full-input binary (`\x00`) NUL-byte isolation:** `zm.IsBinary` scans the entire input for embedded NUL (`\x00`) bytes (with `isBinaryPairChanged` and `scanDocFromBase` deduplicating shared prefix/suffix scans); `Merge3` refuses non-trivial binary text splicing and preserves `%A` untouched under `--git-driver` / `--in-place` (exiting `1`), while `DiffDir` skips text shingling and cross-file move pairing on binary files.
- **Atomic symlink-preserving CLI writes:** `cmd/zm` resolves symlink targets before writing `-o`, `--in-place`, and `--git-driver` outputs via `0600` sibling temporary files (`.zm.tmp.*`), preserves existing target permissions before renaming, calls `fsync`, and atomically renames over the target so crashes or `ENOSPC` never expose secret files, break symlinks, or leave truncated working-tree files.

---

## Reporting a Vulnerability

Please **do not** open a public GitHub issue for suspected security vulnerabilities. Report vulnerabilities privately via **[GitHub Private Vulnerability Reporting](https://github.com/townsendmerino/zm/security/advisories/new)** with a minimal reproduction case and commit SHA or tag.
