# Changelog

## [v0.1.0] - 2026-12-29

### Features
- **Zero-dependency move- & structure-aware diff and 3-way merge engine (`package zm` & `cmd/zm`):** 64-byte ARM64 NEON, pure-VEX AMD64 AVX2, and borrow-free 64-bit SWAR newline/brace indexing (`GOEXPERIMENT=simd`, `CGO_ENABLED=0`) combined with per-process seeded Histogram Patience LCS and structural hunk-slider normalization.
- **32-slot MinHash moved-block-with-edits & cross-file refactor detection:** Pairs relocated and inner-edited functions across both single files and multi-file directory trees (`zm.Diff`, `zm.DiffDir`), shrinking refactored diffs by **2.5–2.8×** while running **1.8–4.3× faster** than `git diff` and **12.6× faster** than `diff -ru`.
- **Conflict-free move-aware 3-way merge & Git custom merge driver (`zm.Merge3`, `zm merge --git-driver`):** Transports and merges concurrent edits across moved functions without false conflicts (**18/18** moved-function merges clean by default; **20/20** with opt-in `--token-merge`, vs. **0/20** for `git merge-file` and `diff3`).
- **Dual-`CRC-32C` `ZMP1` move-copy patches:** Lossless copy-from-old binary/text patching (`zm.CreatePatch`, `zm.ApplyPatch`) plus `git apply`-compatible directory unified diffs (`-u`).
