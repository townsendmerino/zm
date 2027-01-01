# Changelog

## [v0.2.2] - 2026-12-30

- Report a merge conflict instead of a clean merge when an edit would land inside a different top-level declaration or when a moved range crosses a declaration boundary, using a linear-time lexical declaration index across Go, Rust, Python, JS/TS, and C/C++ while preserving clean in-place declaration renames with concurrent body edits.
- Report a merge conflict with uncorrupted branch payloads when two sides reorder top-level declarations or moved blocks in incompatible orders instead of dropping one side's reorder.
- Default `zm merge --git-driver` conflict marker labels to `ours`, `base`, and `theirs` when `-L` is not supplied, reject a fourth `-L` flag, and document `-L %X -L %S -L %Y` for Git 2.44 and newer.
- Enforce cumulative `WithMaxMemory` / `--max-memory` budgets across multi-file CLI reads and `DiffDir`, create atomic temporary files with `0600` permissions, print subcommand error prefixes consistently once, and list all subcommand flags in `--help` and the README CLI reference.

## [v0.2.1] - 2026-12-29

### Correctness, Conformance & Hardening
- **Git-compatible binary (`\x00`) safety (`scan.go`, `merge3.go`, `patch.go`, `moves.go`):** Added `zm.IsBinary` (full-input `\x00` detection with shared-affix deduplication in `scanDocFromBase` and zero regression on `40k`-line diffs); `Merge3` refuses non-trivial binary text splicing and preserves `%A` untouched in `--git-driver`, `FormatUnified` emits `Binary files a/... and b/... differ`, and `DiffDir` skips binary shingling/cross-file move pairing.
- **High-frequency boilerplate LCS & structural `Merge3` / patch fidelity (`histogram.go`, `merge3.go`, `patch.go`, `cmd/zm`):** Replaced `uint8` `255` histogram frequency wrap with saturating `uint16` counts, Pass-2 non-substantive histogram anchors, and a bounded linear-space Myers middle-snake fallback (`findMiddleSnake`) for `> 512`-line repeated-boilerplate rewrites; added dual-move blank-separator deduplication, conflicting renamed-signature rejection, topological ordering of nested unilateral moves, qualified Rust `impl Trait for Type` identifier extraction, global similarity sorting in `DiffDir` rename pairing, C-quoted trailing-space headers, `120000` retargeted-symlink unified headers, and strict CLI flag/argument validation.
- **Standard conformance & live differential-oracle suites:** Added NUL-byte binary safety tests (`binary_test.go`), live `git apply` & `/usr/bin/patch` round-trip reconstruction + `FuzzFormatUnifiedOracle` (`unified_oracle_test.go`), live `git merge-file --diff3` oracle + multi-language Go/Rust/Python/TS structural move corpus (`merge_oracle_test.go`), SIMD alignment/boundary torture tests (`boundary_test.go`), `ZMP1` wire-digest pinning (`golden_test.go`), `godoc` testable examples (`example_test.go`), CLI integration tests (`cmd/zm/main_test.go`), and 4-OS / `386` / `s390x` / fuzz CI checks.

## [v0.2.0] - 2026-12-29

### Performance & Memory
- **5.5× faster in-process `Diff` (`4.66 GB/s` localized edits) & 72% lower CLI Peak RSS (`13.5 MiB`):** Packed `lineInfo` from `56 B` down to a pointer-free `16 B` (`noscan`, 4 lines per cache line), added register-SIMD 3-zone common-affix trimming (`CommonPrefixBytes` / `CommonSuffixBytes`) with lazy slider metadata expansion, replaced serial line hashing with 128-bit folded `wymix` multiplication (`12.1 GB/s`), and added single-`UMOV` ARM64 NEON / pure-VEX AVX2 `NewlineMask64` (`27.5 GB/s`).
- **Zero-allocation recursive Histogram LCS & triangular `int16` Myers arena (`histogram.go`):** Interns active middle lines into `uint32` equivalence-class IDs (`1`-cycle comparisons) with a generation-stamped direct lookup table and flat triangular `int16` Myers trace buffer.
- **32-slot MinHash LSH inverted index & zero-heap unchanged-file `DiffDir` (`moves.go`, `patch.go`):** Added Jaccard-calibrated 32-slot MinHash inverted postings with deterministic `HashBytes64Fixed` shingling, pointer-free `moveArena` tokenization, concurrent dual-tree walks, fixed `GOMAXPROCS` worker pools, and pooled `64 KiB` streaming chunk comparisons (`0` heap bytes allocated on unchanged files `> 64 KiB`; **`2.84 GB/s`** directory diff throughput, **16.9–21.6× faster** than `diff -ru`).
- **Affix-shared `Merge3`, exact-cap `ZMP1` (`3.31 GB/s` `ApplyPatch`), streaming `32 KiB` formatters, & CLI `>= 8 MiB` `mmap` (`merge3.go`, `patch.go`, `cmd/zm`).**

## [v0.1.0] - 2026-12-29

### Features
- **Zero-dependency move- & structure-aware diff and 3-way merge engine (`package zm` & `cmd/zm`):** 64-byte ARM64 NEON, pure-VEX AMD64 AVX2, and borrow-free 64-bit SWAR newline/brace indexing (`GOEXPERIMENT=simd`, `CGO_ENABLED=0`) combined with per-process seeded Histogram Patience LCS and structural hunk-slider normalization.
- **32-slot MinHash moved-block-with-edits & cross-file refactor detection:** Pairs relocated and inner-edited functions across both single files and multi-file directory trees (`zm.Diff`, `zm.DiffDir`), shrinking refactored diffs by **2.5–2.8×** while running **1.8–4.3× faster** than `git diff` and **12.6× faster** than `diff -ru`.
- **Conflict-free move-aware 3-way merge & Git custom merge driver (`zm.Merge3`, `zm merge --git-driver`):** Transports and merges concurrent edits across moved functions without false conflicts (**18/18** moved-function merges clean by default; **20/20** with opt-in `--token-merge`, vs. **0/20** for `git merge-file` and `diff3`).
- **Dual-`CRC-32C` `ZMP1` move-copy patches:** Lossless copy-from-old binary/text patching (`zm.CreatePatch`, `zm.ApplyPatch`) plus `git apply`-compatible directory unified diffs (`-u`).
