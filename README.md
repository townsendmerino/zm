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
- **Faster than C `diff` and `git diff`, with 2.5–2.7× smaller refactor diffs & 72% lower Peak RSS than `v0.1.0`:** Pairs moved *and* inner-edited blocks across single files and multi-file directory trees (`zm diff dirA/ dirB/` detects both file renames and **cross-file moved functions**), collapsing 100-line moved functions down to a 1-line move header plus only the inner modified lines—cutting noise for code review and LLM context windows while running **2.2–3.6× faster** than `git diff --histogram`, **1.7× faster** than `/usr/bin/diff -u`, and **16.0–21.3× faster** than `diff -ru`.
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

With Git 2.44 or newer, pass `-L %X -L %S -L %Y` so conflict markers carry Git's branch and revision labels instead of `ours` and `theirs`:

```ini
[merge "zm"]
    name = zm move-aware structural 3-way merge driver
    driver = zm merge --git-driver -L %X -L %S -L %Y %O %A %B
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

1. **64-Byte SIMD Line Scanner, 3-Zone Lazy Affix Trimming, & 16-Byte `noscan` Line Table (`internal/simd`, `scan.go`):** Strips identical leading/trailing file regions via register-only ARM64 NEON, pure-VEX AMD64 AVX2, or 8-word XOR-OR SWAR before extracting newline bitmasks 64 bytes at a time (`NewlineMask64`), packing each line into a pointer-free 16-byte `lineInfo` (`4` lines per L1 cache line) hashed with 128-bit folded `wymix` multiplication and lazy boundary expansion for hunk sliders.
2. **Equivalence-Class Generation-Stamped Histogram Patience LCS + Structural Hunk-Slider Normalization (`histogram.go`):** Interns active middle lines into `uint32` equivalence IDs, anchors recursively via a zero-allocation generation-stamped direct table with a flat triangular `int16` Myers leaf arena, and slides ambiguous boundary hunks onto top-level declarations and doc-comments so hunks never slice off the trailing `return nil \n }` of an adjacent function.
3. **Multi-Declaration Hunk Splitting + 32-Slot MinHash LSH Inverted Index (`moves.go`, `patch.go`):** Splits multi-function deletion/insertion hunks along top-level declaration boundaries and indexes 32-slot deterministic MinHash postings over trimmed lines and pointer-free lexical token 3-grams, verified by exact Sørensen–Dice overlap, lossless cardinality pruning, and pooled `64 KiB` zero-heap unchanged-file directory streaming.
4. **Affix-Shared Declaration-Guarded 3-Way Move Transport (`merge3.go`):** Shares `base` prefix/suffix line indices across branches, verifies both moved-block declaration identifiers and enclosing top-level declarations on every clean-merge hunk (`func Foo` edits never land in `func Bar`, and incompatible declaration reorders raise conflicts rather than dropping one side), isolates binary (`\x00`) files from text splicing, and merges in-place edits with moved+inner-edited blocks by exact line coordinates.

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
  zm [diff] [flags] <old> <new>                   Move- & structure-aware file or directory diff
  zm create-patch [flags] <old> <new>             Create CRC-32C-verified move-copy ZMP1 patch (alias: patch)
  zm apply [flags] <old> <patch.zmp>              Apply and verify ZMP1 patch
  zm merge [flags] <base> <ours> <theirs>         Move-aware conflict-free 3-way merge

Diff flags:
  -u, --unified          Output standard unified diff (git apply / patch compatible)
  -U, --context N        Context lines around unified hunks (default 3)
      --no-moves         Disable moved-block pairing
      --stat             Print per-file / summary line & move counts only
      --color            Enable ANSI color output
      --exit-code        Exit with status 1 when inputs differ (diff(1) style)
  -j, --jobs N           Worker goroutines for directory diff (default GOMAXPROCS)
      --max-memory SIZE  Memory ceiling (e.g. 128M, 1G; 0 = unlimited)

Patch / Apply flags:
  -o, --output FILE      Write output atomically to FILE instead of stdout
      --max-memory SIZE  Memory ceiling (apply defaults to 1G; 0 = unlimited)

Merge flags:
      --in-place         Write merged result atomically back to <ours>
      --git-driver       Git merge driver mode (--in-place + ours/base/theirs default labels)
  -p, --stdout           Write merged result to stdout even with --in-place / --git-driver
  -o, --output FILE      Write merged result atomically to FILE
  -L LABEL               Conflict marker label (repeatable up to 3x: ours, base, theirs)
      --no-moves         Disable 3-way moved-block transport
      --token-merge      Enable opt-in same-line disjoint token merging
      --no-token-merge   Disable same-line token merging (default)
      --max-memory SIZE  Memory ceiling (e.g. 128M, 1G; 0 = unlimited)

Global flags:
  -V, --version          Print version and hardware SIMD status
  -h, --help             Show this help
```

---

## Benchmarks (Apple M1 Pro, 8 Cores)

![zm 4-Panel Pareto Benchmarks vs. diff, diff3, and git](docs/pareto.svg)

### 1. Single-File & Directory Tree Refactor Diffs

| Workload | Tool | Median Time | Peak RSS | Diff Bytes | Diff Lines |
|---|---:|---:|---:|---:|---:|
| **40,007-Line Go Refactor**<br>(`1.34 MiB`, `40` moved & edited funcs) | **`zm diff` (move-aware)**<br>**`zm diff -u` (unified)**<br>`/usr/bin/diff -u`<br>`git diff --histogram`<br>`git diff --histogram --color=always --color-moved=plain` | **12.9 ms**<br>**10.1 ms**<br>17.6 ms<br>28.3 ms<br>28.8 ms | **13.8 MiB**<br>**13.6 MiB**<br>9.9 MiB<br>12.1 MiB<br>12.1 MiB | **24,929 B (2.5× smaller)**<br>60,707 B<br>61,236 B<br>62,258 B<br>83,445 B | **701**<br>1,596<br>1,610<br>1,598<br>1,598 |
| **64-File Directory Tree**<br>(`164,000` lines, `16` refactored files) | **`zm diff -j 8` (cross-file moves)**<br>**`zm diff -u -j 8`**<br>`/usr/bin/diff -ru`<br>`git diff --no-index --histogram` | **13.5 ms**<br>**10.1 ms**<br>215.4 ms<br>36.3 ms | 18.9 MiB<br>14.9 MiB<br>2.2 MiB<br>6.1 MiB | **140,064 B (2.7× smaller)**<br>376,320 B<br>381,216 B<br>390,304 B | **4,112**<br>10,064<br>10,064<br>10,080 |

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
