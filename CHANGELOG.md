# Changelog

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
