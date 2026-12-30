# Security Policy & Threat Model

`zm` is designed to safely diff, patch, and 3-way merge **untrusted** source files, directory trees, and `ZMP1` patches in both Go libraries (`package zm`) and Git/CLI workflows (`cmd/zm`).

---

## Built-In Defenses Against Untrusted Input

### 1. Memory, Hash-Collision, & Integer-Overflow Governance (`WithMaxMemory` / `--max-memory`)
- **Pre-allocation & loop bounds on `ApplyPatch`:** `ZMP1` patch headers validate unsigned `uvarint` lengths and `numOps` against actual patch byte sizes (`numOps <= (len(patch)-pos)/3`) and cap initial buffer pre-allocation (`<= 4 MiB`), defeating multi-exabyte `newLen` header bombs in constant time.
- **Per-process seeded Histogram hashing:** `findHistogramAnchor` mixes a `crypto/rand` 64-bit per-process seed into open-addressed line-bucket slots, preventing crafted hash-collision inputs from degrading histogram construction to `O(N^2)`.
- **Dual Castagnoli `CRC-32C` verification:** Every `ZMP1` patch verifies `CRC-32C(oldBytes)` before applying and `CRC-32C(out)` before returning.

### 2. Semantic Merge Safety & Atomic File Replacement
- **Declaration-identity move guards:** Automatic 3-way merge move transport (`zm.Merge3`) verifies matching top-level declaration identifiers (e.g., `func Foo` never grafts edits onto a newly created `func Bar`), keeps clean-merge edits inside their enclosing top-level declarations without transporting ranges across declaration boundaries, requires uniform relative indentation deltas before labeling a move `"re-indented"`, raises explicit conflicts on divergent two-destination moves, conflicting reorders, or stripped trailing newlines, and keeps same-line `--token-merge` strictly opt-in.
- **Atomic CLI writes:** `cmd/zm` writes `-o` and `--git-driver` outputs via sibling temporary files (`.zm.tmp.*`), preserves target permissions, calls `fsync`, and atomically renames over the target so crashes or `ENOSPC` never leave truncated working-tree files.

---

## Reporting a Vulnerability

Please **do not** open a public GitHub issue for suspected security vulnerabilities. Report vulnerabilities privately via **[GitHub Private Vulnerability Reporting](https://github.com/townsendmerino/zm/security/advisories/new)** with a minimal reproduction case and commit SHA or tag.
