# `zm` — Move- & Structure-Aware Source Diff, `CRC-32C` Patch, & Conflict-Free 3-Way Merge in Pure Go

[![Go Reference](https://pkg.go.dev/badge/github.com/townsendmerino/zm.svg)](https://pkg.go.dev/github.com/townsendmerino/zm)
[![CI](https://github.com/townsendmerino/zm/actions/workflows/ci.yml/badge.svg)](https://github.com/townsendmerino/zm/actions/workflows/ci.yml)
[![License: Apache-2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)

`zm` is a zero-dependency, pure-Go (`CGO_ENABLED=0`) move- and structure-aware source diff, `CRC-32C`-verified patch, cross-file refactor analyzer, and **conflict-free 3-way Git merge** library and CLI—unifying and advancing the jobs of **`diff` / `diff3` / `patch`**, **`git diff --histogram --color-moved`**, **`difftastic`**, and **`git merge-file`** in one static binary and importable Go package.

## Table of Contents

- [Introduction](#zm--move---structure-aware-source-diff-crc-32c-patch--conflict-free-3-way-merge-in-pure-go)
- [Highlights](#highlights)
- [Installation](#installation)
  - [Go Library](#go-library)
  - [CLI (`zm`)](#cli-zm)
- [Git Custom Merge Driver Setup](#git-custom-merge-driver-setup)
- [Algorithms & Architecture](#algorithms--architecture)
- [Go Library Usage](#go-library-usage)
  - [1. Move-Aware Structural & Unified Diff (`Diff`, `DiffDir`)](#1-move-aware-structural--unified-diff-diff-diffdir)
  - [2. Conflict-Free 3-Way Merge (`Merge3`)](#2-conflict-free-3-way-merge-merge3)
  - [3. Dual-`CRC-32C` Move-Copy Patching (`CreatePatch`, `ApplyPatch`)](#3-dual-crc-32c-move-copy-patching-createpatch-applypatch)
- [CLI Reference (`cmd/zm`)](#cli-reference-cmdzm)
- [Benchmarks (Apple M1 Pro, 8 Cores)](#benchmarks-apple-m1-pro-8-cores)
- [Security & Semantic Merge Safety](#security--semantic-merge-safety)
- [License](#license)

## Highlights

- **Zero external dependencies:** Pure Go standard library only (`CGO_ENABLED=0`), compiling cleanly across macOS, Linux, Windows, BSD, and 32-bit or big-endian architectures.
- **Eliminates false 3-way Git merge conflicts on refactored code:** When one branch relocates a function (optionally making inner edits to it) while another branch fixes a bug inside that function at its original location, `git merge-file` and `diff3` fail with false conflicts **20/20** times. `zm merge` cleanly transports and merges both sets of edits at the moved destination (**18/18** moved-function scenarios clean by default; **20/20** with opt-in `--token-merge`).
- **Faster than C `diff` and `git diff`, with 2.5–2.8× smaller refactor diffs:** Pairs moved *and* inner-edited blocks across single files and multi-file directory trees (`zm diff dirA/ dirB/` detects both file renames and **cross-file moved functions**), collapsing 100-line moved functions down to a 1-line move header plus only the inner modified lines—cutting noise for code review and LLM context windows while running **1.9–4.3× faster** than `git diff` and **12.6× faster** than `diff -ru`.
- **Dual-`CRC-32C` `ZMP1` move-copy patches & `git apply`-compatible `-u` diffs:** Encodes relocated blocks as zero-literal `copy(offset, len)` instructions from `oldBytes` verified by Castagnoli `CRC-32C` over both base and target inputs, alongside standard unified diffs (`-u`) compatible with `/usr/bin/patch` and `git apply`.

---

## Installation

### Go Library

```bash
go get github.com/townsendmerino/zm@latest
```

### CLI (`zm`)

**Homebrew (macOS / Linux):**
```bash
brew install --cask townsendmerino/tap/zm
```

**Scoop (Windows):**
```powershell
scoop bucket add townsendmerino https://github.com/townsendmerino/scoop-bucket
scoop install zm
```

**From source (`go install`):**
```bash
# With Go 1.27+ hardware SIMD acceleration (ARM64 NEON / AMD64 AVX2):
GOEXPERIMENT=simd go install github.com/townsendmerino/zm/cmd/zm@latest

# Standard portable build:
go install github.com/townsendmerino/zm/cmd/zm@latest
```

---

## Git Custom Merge Driver Setup

Register `zm` once in `~/.gitconfig` to eliminate false merge conflicts across moved functions in `git merge`, `git rebase`, and `git cherry-pick`:

```ini
[merge "zm"]
    name = zm move-aware structural 3-way merge driver
    driver = zm merge --git-driver %O %A %B
```

Then enable it per repository in `.gitattributes`:

```gitattributes
*.go   merge=zm
*.rs   merge=zm
*.ts   merge=zm
*.js   merge=zm
*.py   merge=zm
```

---

## Algorithms & Architecture

1. **64-Byte SIMD Line & Structural Scanner (`internal/simd`, `scan.go`):** Extracts newline and brace lane bitmasks 64 bytes at a time via ARM64 NEON or pure-VEX AMD64 AVX2 (with borrow-free 64-bit SWAR fallback), strips identical 64-byte file prefixes/suffixes, and computes dual exact + whitespace-trimmed 64-bit hashes plus top-level declaration flags (`func`, `type`, `fn`, `impl`, `def`, `class`, `export function`).
2. **Seeded Histogram Patience LCS + Structural Hunk-Slider Normalization (`histogram.go`):** Anchors recursively on lowest-occurrence non-boilerplate lines with bounded Myers DP on leaf spans, then slides ambiguous boundary hunks onto top-level declarations and doc-comments so hunks never slice off the trailing `return nil \n }` of an adjacent function.
3. **Multi-Declaration Hunk Splitting + 32-Slot MinHash Move Pairing (`moves.go`):** Splits multi-function deletion/insertion hunks along top-level declaration boundaries before computing 32-slot deterministic MinHash signatures over trimmed lines and lexical token 3-grams, verified by exact Sørensen–Dice overlap and recursive sub-block Histogram diffs.
4. **Declaration-Guarded 3-Way Move Transport (`merge3.go`):** Verifies declaration identifier preservation (`func Foo` never grafts onto `func Bar`), merges in-place edits from one branch with moved+inner-edited blocks from the other branch via recursive 3-way block merge, and splices results structurally by exact line coordinates.

---

## Go Library Usage

### 1. Move-Aware Structural & Unified Diff (`Diff`, `DiffDir`)

```go
res := zm.Diff(oldSrc, newSrc)
_ = res.FormatStructural(os.Stdout, "a/service.go", "b/service.go", zm.WithColor(true))

// Multi-core directory comparison with whole-file rename & cross-file function move detection:
dirRes, err := zm.DiffDir("./v1", "./v2", zm.WithWorkers(8))
if err == nil {
	_ = dirRes.FormatStructural(os.Stdout)
}
```

### 2. Conflict-Free 3-Way Merge (`Merge3`)

```go
m := zm.Merge3(baseBytes, oursBytes, theirsBytes)
if m.HasConflicts {
	// True overlapping edit conflict — m.Merged contains standard Git conflict markers
}
fmt.Printf("Clean merge! (%d moved blocks transported)\n", m.MovesTransported)
```

### 3. Dual-`CRC-32C` Move-Copy Patching (`CreatePatch`, `ApplyPatch`)

```go
patch, err := zm.CreatePatch(oldBytes, newBytes)
restored, err := zm.ApplyPatch(oldBytes, patch, zm.WithMaxMemory(256<<20))
```

---

## CLI Reference (`cmd/zm`)

```text
Usage:
  zm diff [-u] [--stat] [--color] [--exit-code] [-j N] <old> <new>
                                                  Move- & structure-aware file or directory diff
  zm create-patch <old> <new> [-o patch.zmp]      Create CRC-32C-verified move-copy ZMP1 patch
  zm apply <old> <patch.zmp> [-o new]             Apply and verify ZMP1 patch
  zm merge [--git-driver] [--token-merge] [-p] [-o out] <base> <ours> <theirs>
                                                  Move-aware conflict-free 3-way merge
```

---

## Benchmarks (Apple M1 Pro, 8 Cores)

![zm 4-Panel Pareto Benchmarks vs. diff, diff3, and git](docs/pareto.svg)

### 1. Single-File & Directory Tree Refactor Diffs

| Workload | Tool | Median Time | Peak RSS | Diff Bytes | Diff Lines |
|---|---:|---:|---:|---:|---:|
| **40,007-Line Go Refactor**<br>(`1.34 MiB`, `40` moved & edited funcs) | **`zm diff` (move-aware)**<br>**`zm diff -u` (unified)**<br>`/usr/bin/diff -u`<br>`git diff --histogram`<br>`git diff --color-moved=plain` | **15.3 ms**<br>**11.7 ms**<br>17.6 ms<br>28.5 ms<br>65.4 ms | 18.2 MiB<br>18.2 MiB<br>9.9 MiB<br>12.0 MiB<br>12.3 MiB | **24,929 B (2.5× smaller)**<br>60,707 B<br>61,236 B<br>62,258 B<br>2,139,765 B | **701**<br>1,596<br>1,610<br>1,598<br>45,004 |
| **64-File Directory Tree**<br>(`164,000` lines, `16` refactored files) | **`zm diff -j 8` (cross-file moves)**<br>**`zm diff -u -j 8`**<br>`/usr/bin/diff -ru`<br>`git diff --no-index --histogram` | **16.9 ms**<br>**12.8 ms**<br>212.2 ms<br>35.1 ms | 24.7 MiB<br>21.8 MiB<br>2.2 MiB<br>6.1 MiB | **140,064 B (2.8× smaller)**<br>376,320 B<br>381,216 B<br>390,304 B | **4,112**<br>10,064<br>10,064<br>10,080 |

### 2. 3-Way Merge False-Conflict Benchmark (`20` Refactor + Concurrent Bugfix Scenarios)

| Merge Engine | Clean Merges | False Conflicts |
|---|---:|---:|
| **`zm merge` (default)** | **18 / 20** (`18/18` moved functions) | **0** on moved functions |
| **`zm merge --token-merge`** | **20 / 20** | **0 / 20** |
| `git merge-file` (`2.54.0`) | 0 / 20 | 20 / 20 |
| `/usr/bin/diff3 -m` | 0 / 20 | 20 / 20 |

---

## Security & Semantic Merge Safety

See [SECURITY.md](SECURITY.md) for `WithMaxMemory` / `--max-memory` bounds, per-process seeded Histogram hashing, declaration-identity merge guards, and atomic sibling temp-file replacement.

## License

Licensed under the [Apache License, Version 2.0](LICENSE).
