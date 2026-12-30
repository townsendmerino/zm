# Security Policy & Threat Model

`zm` is designed to safely diff, patch, and 3-way merge **untrusted** source files, directory trees, and `ZMP1` patches in both Go libraries (`package zm`) and Git/CLI workflows (`cmd/zm`).

---

## Built-In Defenses Against Untrusted Input

### 1. Memory, Hash-Collision, & Integer-Overflow Governance (`WithMaxMemory` / `--max-memory`)
- **Pre-allocation, loop, & CLI memory bounds on `ApplyPatch`:** `ZMP1` patch headers validate unsigned `uvarint` lengths and `numOps` against actual patch byte sizes (`numOps <= (len(patch)-pos)/3`) and cap initial buffer pre-allocation (`<= 4 MiB`), defeating multi-exabyte `newLen` header bombs in constant time. `zm apply` enforces a safe `1 GiB` default `--max-memory` ceiling on untrusted patches (`--max-memory 0` to disable), while `Diff`, `DiffDir`, and `Merge3` enforce `WithMaxMemory` across file reads and `lineInfo` index budgets.
- **Per-process seeded Histogram hashing:** `findHistogramAnchor` mixes a `crypto/rand` 64-bit per-process seed into open-addressed line-bucket slots, preventing crafted hash-collision inputs from degrading histogram construction to `O(N^2)`.
- **Dual Castagnoli `CRC-32C` verification:** Every `ZMP1` patch verifies `CRC-32C(oldBytes)` before applying and `CRC-32C(out)` before returning.

### 2. Semantic Merge Safety, Binary Isolation, & Atomic File Replacement
- **Declaration-identity & reorder merge guards:** Automatic 3-way merge move transport (`zm.Merge3`) verifies matching top-level declaration identifiers (e.g., `func Foo` never grafts edits onto a newly created `func Bar`), keeps clean-merge edits inside their enclosing top-level declarations without transporting ranges across declaration boundaries, requires uniform relative indentation deltas before labeling a move `"re-indented"`, raises explicit conflicts on divergent two-destination moves, conflicting reorders, or stripped trailing newlines, and keeps same-line `--token-merge` strictly opt-in.
- **Binary (`\x00`) NUL-byte isolation:** `zm.IsBinary` detects NUL bytes in the first `8,000` bytes during line scanning; `Merge3` refuses non-trivial binary text splicing and preserves `%A` untouched under `--git-driver` / `--in-place` (exiting `1`), while `DiffDir` skips text shingling and cross-file move pairing on binary files.
- **Atomic symlink-preserving CLI writes:** `cmd/zm` resolves symlink targets before writing `-o`, `--in-place`, and `--git-driver` outputs via sibling temporary files (`.zm.tmp.*`), preserves target permissions, calls `fsync`, and atomically renames over the target so crashes or `ENOSPC` never break symlinks or leave truncated working-tree files.

---

## Reporting a Vulnerability

Please **do not** open a public GitHub issue for suspected security vulnerabilities. Report vulnerabilities privately via **[GitHub Private Vulnerability Reporting](https://github.com/townsendmerino/zm/security/advisories/new)** with a minimal reproduction case and commit SHA or tag.
