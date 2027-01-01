package main

import (
	"bufio"
	"cmp"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"

	"github.com/townsendmerino/zm"
)

var version = ""

func resolvedVersion() string {
	if version != "" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return "dev"
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func cleanErrMsg(err error) string {
	return strings.TrimPrefix(err.Error(), "zm: ")
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		if err := printUsage(stdout); err != nil {
			fmt.Fprintf(stderr, "zm: %s\n", cleanErrMsg(err))
			return 2
		}
		return 0
	}
	switch args[0] {
	case "-h", "--help", "help":
		if err := printUsage(stdout); err != nil {
			fmt.Fprintf(stderr, "zm: %s\n", cleanErrMsg(err))
			return 2
		}
		return 0
	case "-V", "--version", "version":
		if _, err := fmt.Fprintf(stdout, "zm %s (%s, simd=%v)\n", resolvedVersion(), runtime.Version(), zm.SIMDEnabled()); err != nil {
			fmt.Fprintf(stderr, "zm: %s\n", cleanErrMsg(err))
			return 2
		}
		return 0
	case "diff":
		return runDiff(args[1:], stdout, stderr)
	case "patch", "create-patch":
		return runCreatePatch(args[1:], stdout, stderr)
	case "apply":
		return runApply(args[1:], stdout, stderr)
	case "merge":
		return runMerge(args[1:], stdout, stderr)
	default:
		return runDiff(args, stdout, stderr)
	}
}

func runDiff(args []string, stdout, stderr io.Writer) int {
	var (
		unified    bool
		statOnly   bool
		color      bool
		noMoves    bool
		exitCode   bool
		ctxLines   = 3
		workers    = runtime.GOMAXPROCS(0)
		maxMem     int64
		positional []string
	)
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") {
			positional = append(positional, a)
			continue
		}
		switch a {
		case "-h", "--help":
			if err := printUsage(stdout); err != nil {
				fmt.Fprintf(stderr, "zm diff: %s\n", cleanErrMsg(err))
				return 2
			}
			return 0
		case "-u", "--unified":
			unified = true
		case "--stat":
			statOnly = true
		case "--color":
			color = true
		case "--no-moves":
			noMoves = true
		case "--exit-code":
			exitCode = true
		case "-U", "--context":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "zm diff: -U requires a line count")
				return 2
			}
			i++
			v, err := strconv.Atoi(args[i])
			if err != nil || v < 0 {
				fmt.Fprintf(stderr, "zm diff: invalid context %q\n", args[i])
				return 2
			}
			ctxLines = v
		case "-j", "--jobs":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "zm diff: -j requires a worker count")
				return 2
			}
			i++
			v, err := strconv.Atoi(args[i])
			if err != nil || v < 1 {
				fmt.Fprintf(stderr, "zm diff: invalid worker count %q\n", args[i])
				return 2
			}
			workers = v
		case "--max-memory":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "zm diff: --max-memory requires a byte size")
				return 2
			}
			i++
			v, err := parseByteSize(args[i])
			if err != nil {
				fmt.Fprintf(stderr, "zm diff: invalid --max-memory %q\n", args[i])
				return 2
			}
			maxMem = v
		default:
			fmt.Fprintf(stderr, "zm diff: unknown flag %q\n", a)
			return 2
		}
	}
	if len(positional) != 2 {
		fmt.Fprintln(stderr, "usage: zm diff [-u] [-U N] [--no-moves] [--stat] [--color] [--exit-code] [-j N] [--max-memory SIZE] <old> <new>")
		return 2
	}

	oldPath, newPath := positional[0], positional[1]
	fi1, err1 := os.Stat(oldPath)
	fi2, err2 := os.Stat(newPath)
	if err1 != nil || err2 != nil {
		fmt.Fprintf(stderr, "zm diff: %s\n", cleanErrMsg(cmp.Or(err1, err2)))
		return 2
	}
	if fi1.IsDir() != fi2.IsDir() {
		if fi1.IsDir() {
			cand := filepath.Join(oldPath, filepath.Base(newPath))
			cfi, cerr := os.Stat(cand)
			if cerr != nil {
				fmt.Fprintf(stderr, "zm diff: %s\n", cleanErrMsg(cerr))
				return 2
			}
			if cfi.IsDir() {
				fmt.Fprintf(stderr, "zm diff: cannot compare directory %q with file %q\n", cand, newPath)
				return 2
			}
			oldPath, fi1 = cand, cfi
		} else {
			cand := filepath.Join(newPath, filepath.Base(oldPath))
			cfi, cerr := os.Stat(cand)
			if cerr != nil {
				fmt.Fprintf(stderr, "zm diff: %s\n", cleanErrMsg(cerr))
				return 2
			}
			if cfi.IsDir() {
				fmt.Fprintf(stderr, "zm diff: cannot compare file %q with directory %q\n", oldPath, cand)
				return 2
			}
			newPath, fi2 = cand, cfi
		}
	}

	opts := []zm.Option{
		zm.WithDetectMoves(!noMoves),
		zm.WithContextLines(ctxLines),
		zm.WithColor(color),
		zm.WithWorkers(workers),
		zm.WithMaxMemory(maxMem),
	}

	bw := bufio.NewWriterSize(stdout, 256<<10)
	hasDiff := false

	if fi1.IsDir() && fi2.IsDir() {
		dres, err := zm.DiffDir(oldPath, newPath, opts...)
		if err != nil {
			fmt.Fprintf(stderr, "zm diff: %s\n", cleanErrMsg(err))
			return 2
		}
		if len(dres.Entries) == 0 {
			return 0
		}
		hasDiff = true
		if statOnly {
			for _, ent := range dres.Entries {
				label := cmp.Or(ent.NewPath, ent.OldPath)
				if ent.Diff != nil && ent.Diff.IsBinary {
					oLen := ent.Diff.OldDoc.ByteLen()
					nLen := ent.Diff.NewDoc.ByteLen()
					if _, werr := fmt.Fprintf(bw, "%s: binary (%d B -> %d B)\n", label, oLen, nLen); werr != nil {
						fmt.Fprintf(stderr, "zm diff: %s\n", cleanErrMsg(werr))
						return 2
					}
				} else if ent.Diff != nil {
					st := ent.Diff.Stats()
					if _, werr := fmt.Fprintf(bw, "%s: +%d -%d ~%d moved\n", label, st.LinesAdded, st.LinesDeleted, st.LinesMoved); werr != nil {
						fmt.Fprintf(stderr, "zm diff: %s\n", cleanErrMsg(werr))
						return 2
					}
				} else if ent.Kind == zm.FileModeChanged {
					if _, werr := fmt.Fprintf(bw, "%s: mode %s -> %s\n", label, ent.OldMode, ent.NewMode); werr != nil {
						fmt.Fprintf(stderr, "zm diff: %s\n", cleanErrMsg(werr))
						return 2
					}
				} else {
					if _, werr := fmt.Fprintf(bw, "%s: symlink %q -> %q\n", label, ent.OldTarget, ent.NewTarget); werr != nil {
						fmt.Fprintf(stderr, "zm diff: %s\n", cleanErrMsg(werr))
						return 2
					}
				}
			}
		} else if unified {
			if err := dres.FormatUnified(bw, opts...); err != nil {
				fmt.Fprintf(stderr, "zm diff: %s\n", cleanErrMsg(err))
				return 2
			}
		} else {
			if err := dres.FormatStructural(bw, opts...); err != nil {
				fmt.Fprintf(stderr, "zm diff: %s\n", cleanErrMsg(err))
				return 2
			}
		}
	} else {
		var usedMem int64
		ob, cleanOld, err := readBoundedWithBudget(oldPath, maxMem, &usedMem)
		if err != nil {
			fmt.Fprintf(stderr, "zm diff: %s\n", cleanErrMsg(err))
			return 2
		}
		defer cleanOld()
		nb, cleanNew, err := readBoundedWithBudget(newPath, maxMem, &usedMem)
		if err != nil {
			fmt.Fprintf(stderr, "zm diff: %s\n", cleanErrMsg(err))
			return 2
		}
		defer cleanNew()
		res := zm.Diff(ob, nb, opts...)
		if res.Err != nil {
			fmt.Fprintf(stderr, "zm diff: %s\n", cleanErrMsg(res.Err))
			return 2
		}
		if res.HasChanges() {
			hasDiff = true
			var ferr error
			if statOnly {
				if res.IsBinary {
					_, ferr = fmt.Fprintf(bw, "binary files differ (%d B -> %d B)\n", len(ob), len(nb))
				} else {
					st := res.Stats()
					_, ferr = fmt.Fprintf(bw, "+%d -%d ~%d moved (%d blocks)\n", st.LinesAdded, st.LinesDeleted, st.LinesMoved, st.MoveBlocks)
				}
			} else if unified {
				ferr = res.FormatUnified(bw, oldPath, newPath, opts...)
			} else {
				ferr = res.FormatStructural(bw, oldPath, newPath, opts...)
			}
			if ferr != nil {
				fmt.Fprintf(stderr, "zm diff: %s\n", cleanErrMsg(ferr))
				return 2
			}
		}
	}

	if err := bw.Flush(); err != nil {
		fmt.Fprintf(stderr, "zm diff: %s\n", cleanErrMsg(err))
		return 2
	}
	if exitCode && hasDiff {
		return 1
	}
	return 0
}

func runCreatePatch(args []string, stdout, stderr io.Writer) int {
	var outPath string
	var maxMem int64
	var pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") {
			pos = append(pos, a)
			continue
		}
		switch a {
		case "-h", "--help":
			if err := printUsage(stdout); err != nil {
				fmt.Fprintf(stderr, "zm create-patch: %s\n", cleanErrMsg(err))
				return 2
			}
			return 0
		case "-o", "--output":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "zm create-patch: -o requires path")
				return 2
			}
			i++
			outPath = args[i]
		case "--max-memory":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "zm create-patch: --max-memory requires size")
				return 2
			}
			i++
			v, err := parseByteSize(args[i])
			if err != nil {
				fmt.Fprintf(stderr, "zm create-patch: invalid --max-memory %q\n", args[i])
				return 2
			}
			maxMem = v
		default:
			fmt.Fprintf(stderr, "zm create-patch: unknown flag %q\n", a)
			return 2
		}
	}
	if len(pos) != 2 {
		fmt.Fprintln(stderr, "usage: zm create-patch [-o patch.zmp] [--max-memory SIZE] <old> <new>")
		return 2
	}
	var usedMem int64
	ob, cleanOld, err := readBoundedWithBudget(pos[0], maxMem, &usedMem)
	if err != nil {
		fmt.Fprintf(stderr, "zm create-patch: %s\n", cleanErrMsg(err))
		return 2
	}
	defer cleanOld()
	nb, cleanNew, err := readBoundedWithBudget(pos[1], maxMem, &usedMem)
	if err != nil {
		fmt.Fprintf(stderr, "zm create-patch: %s\n", cleanErrMsg(err))
		return 2
	}
	defer cleanNew()
	p, err := zm.CreatePatch(ob, nb, zm.WithMaxMemory(maxMem))
	cleanNew()
	cleanOld()
	if err != nil {
		fmt.Fprintf(stderr, "zm create-patch: %s\n", cleanErrMsg(err))
		return 2
	}
	if outPath != "" {
		if err := writeFileAtomic(outPath, p); err != nil {
			fmt.Fprintf(stderr, "zm create-patch: %s\n", cleanErrMsg(err))
			return 2
		}
		return 0
	}
	if _, err := stdout.Write(p); err != nil {
		fmt.Fprintf(stderr, "zm create-patch: %s\n", cleanErrMsg(err))
		return 2
	}
	return 0
}

func runApply(args []string, stdout, stderr io.Writer) int {
	var outPath string
	var maxMem int64 = 1 << 30 // safe 1 GiB default ceiling on untrusted patches
	var pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") {
			pos = append(pos, a)
			continue
		}
		switch a {
		case "-h", "--help":
			if err := printUsage(stdout); err != nil {
				fmt.Fprintf(stderr, "zm apply: %s\n", cleanErrMsg(err))
				return 2
			}
			return 0
		case "-o", "--output":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "zm apply: -o requires path")
				return 2
			}
			i++
			outPath = args[i]
		case "--max-memory":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "zm apply: --max-memory requires size")
				return 2
			}
			i++
			v, err := parseByteSize(args[i])
			if err != nil {
				fmt.Fprintf(stderr, "zm apply: invalid --max-memory %q\n", args[i])
				return 2
			}
			maxMem = v
		default:
			fmt.Fprintf(stderr, "zm apply: unknown flag %q\n", a)
			return 2
		}
	}
	if len(pos) != 2 {
		fmt.Fprintln(stderr, "usage: zm apply [-o reconstructed] [--max-memory SIZE] <old> <patch.zmp>")
		return 2
	}
	var usedMem int64
	ob, cleanOld, err := readBoundedWithBudget(pos[0], maxMem, &usedMem)
	if err != nil {
		fmt.Fprintf(stderr, "zm apply: %s\n", cleanErrMsg(err))
		return 2
	}
	defer cleanOld()
	pb, cleanPatch, err := readBoundedWithBudget(pos[1], maxMem, &usedMem)
	if err != nil {
		fmt.Fprintf(stderr, "zm apply: %s\n", cleanErrMsg(err))
		return 2
	}
	defer cleanPatch()
	out, err := zm.ApplyPatch(ob, pb, zm.WithMaxMemory(maxMem))
	cleanPatch()
	cleanOld()
	if err != nil {
		fmt.Fprintf(stderr, "zm apply: %s\n", cleanErrMsg(err))
		return 1
	}
	if outPath != "" {
		if err := writeFileAtomic(outPath, out); err != nil {
			fmt.Fprintf(stderr, "zm apply: %s\n", cleanErrMsg(err))
			return 2
		}
		return 0
	}
	if _, err := stdout.Write(out); err != nil {
		fmt.Fprintf(stderr, "zm apply: %s\n", cleanErrMsg(err))
		return 2
	}
	return 0
}

func runMerge(args []string, stdout, stderr io.Writer) int {
	var (
		writeOurs   bool
		gitDriver   bool
		forceStdout bool
		outPath     string
		noMoves     bool
		tokMerge    bool
		maxMem      int64
		labels      zm.MergeLabels
		hasLOurs    bool
		hasLBase    bool
		hasLTheirs  bool
		labelIdx    int
		pos         []string
	)
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") {
			pos = append(pos, a)
			continue
		}
		switch a {
		case "-h", "--help":
			if err := printUsage(stdout); err != nil {
				fmt.Fprintf(stderr, "zm merge: %s\n", cleanErrMsg(err))
				return 2
			}
			return 0
		case "--in-place":
			writeOurs = true
		case "--git-driver":
			writeOurs = true
			gitDriver = true
		case "-p", "--stdout":
			forceStdout = true
		case "-o", "--output":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "zm merge: -o requires path")
				return 2
			}
			i++
			outPath = args[i]
		case "-L":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "zm merge: -L requires label")
				return 2
			}
			if labelIdx >= 3 {
				fmt.Fprintln(stderr, "zm merge: -L may be specified at most 3 times")
				return 2
			}
			i++
			switch labelIdx {
			case 0:
				labels.Ours = args[i]
				hasLOurs = true
			case 1:
				labels.Base = args[i]
				hasLBase = true
			default:
				labels.Theirs = args[i]
				hasLTheirs = true
			}
			labelIdx++
		case "--no-moves":
			noMoves = true
		case "--token-merge":
			tokMerge = true
		case "--no-token-merge":
			tokMerge = false
		case "--max-memory":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "zm merge: --max-memory requires size")
				return 2
			}
			i++
			v, err := parseByteSize(args[i])
			if err != nil {
				fmt.Fprintf(stderr, "zm merge: invalid --max-memory %q\n", args[i])
				return 2
			}
			maxMem = v
		default:
			fmt.Fprintf(stderr, "zm merge: unknown flag %q\n", a)
			return 2
		}
	}
	if len(pos) != 3 {
		fmt.Fprintln(stderr, "usage: zm merge [--in-place] [--git-driver] [-p] [-o out] [-L label]... [--no-moves] [--token-merge] [--max-memory SIZE] <base> <ours> <theirs>")
		return 2
	}

	var usedMem int64
	baseB, cleanBase, err := readBoundedWithBudget(pos[0], maxMem, &usedMem)
	if err != nil {
		fmt.Fprintf(stderr, "zm merge: %s\n", cleanErrMsg(err))
		return 2
	}
	defer cleanBase()
	oursB, cleanOurs, err := readBoundedWithBudget(pos[1], maxMem, &usedMem)
	if err != nil {
		fmt.Fprintf(stderr, "zm merge: %s\n", cleanErrMsg(err))
		return 2
	}
	defer cleanOurs()
	theirsB, cleanTheirs, err := readBoundedWithBudget(pos[2], maxMem, &usedMem)
	if err != nil {
		fmt.Fprintf(stderr, "zm merge: %s\n", cleanErrMsg(err))
		return 2
	}
	defer cleanTheirs()

	if gitDriver {
		if !hasLOurs && labels.Ours == "" {
			labels.Ours = "ours"
		}
		if !hasLBase && labels.Base == "" {
			labels.Base = "base"
		}
		if !hasLTheirs && labels.Theirs == "" {
			labels.Theirs = "theirs"
		}
	} else {
		if !hasLOurs && labels.Ours == "" {
			labels.Ours = pos[1]
		}
		if !hasLTheirs && labels.Theirs == "" {
			labels.Theirs = pos[2]
		}
	}

	mres := zm.Merge3Labeled(baseB, oursB, theirsB, labels,
		zm.WithDetectMoves(!noMoves),
		zm.WithTokenMerge(tokMerge),
		zm.WithMaxMemory(maxMem),
	)
	// Always unmap input mappings before any in-place writeFileAtomic (Windows file-lock & POSIX safety).
	cleanTheirs()
	cleanOurs()
	cleanBase()
	if mres.Err != nil {
		fmt.Fprintf(stderr, "zm merge: %s\n", cleanErrMsg(mres.Err))
		return 2
	}
	if mres.IsBinary && mres.HasConflicts {
		fmt.Fprint(stderr, "zm merge: cannot merge binary files\n")
		if outPath != "" {
			if err := writeFileAtomic(outPath, mres.Merged); err != nil {
				fmt.Fprintf(stderr, "zm merge: %s\n", cleanErrMsg(err))
				return 2
			}
		}
		return 1
	}

	target := outPath
	if !forceStdout && writeOurs && target == "" {
		target = pos[1]
	}
	if target != "" {
		if err := writeFileAtomic(target, mres.Merged); err != nil {
			fmt.Fprintf(stderr, "zm merge: %s\n", cleanErrMsg(err))
			return 2
		}
	} else {
		if _, err := stdout.Write(mres.Merged); err != nil {
			fmt.Fprintf(stderr, "zm merge: %s\n", cleanErrMsg(err))
			return 2
		}
	}

	if mres.HasConflicts {
		return 1
	}
	return 0
}

const mmapMinFileBytes = 8 << 20

func noopCleanup() {}

func readBoundedWithBudget(path string, maxMem int64, used *int64) ([]byte, func(), error) {
	if maxMem <= 0 {
		return readBoundedFile(path, 0)
	}
	rem := maxMem - *used
	if rem < 0 {
		return nil, noopCleanup, zm.ErrLimitExceeded
	}
	b, clean, err := readBoundedFileInner(path, rem, true)
	if err != nil {
		return nil, noopCleanup, err
	}
	*used += int64(len(b))
	if *used > maxMem {
		clean()
		return nil, noopCleanup, zm.ErrLimitExceeded
	}
	return b, clean, nil
}

func readBoundedFile(path string, maxMem int64) ([]byte, func(), error) {
	return readBoundedFileInner(path, maxMem, maxMem > 0)
}

func readBoundedFileInner(path string, maxMem int64, enforce bool) ([]byte, func(), error) {
	if enforce && maxMem < 0 {
		return nil, noopCleanup, zm.ErrLimitExceeded
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, noopCleanup, err
	}
	defer f.Close()

	if fi, err := f.Stat(); err == nil && fi.Mode().IsRegular() {
		sz := fi.Size()
		if enforce && sz > maxMem {
			return nil, noopCleanup, zm.ErrLimitExceeded
		}
		if sz == 0 {
			var probe [1]byte
			n, rerr := f.Read(probe[:])
			if n == 0 && (rerr == io.EOF || rerr == nil) {
				return []byte{}, noopCleanup, nil
			}
			if enforce && maxMem == 0 {
				return nil, noopCleanup, zm.ErrLimitExceeded
			}
			if _, serr := f.Seek(0, io.SeekStart); serr != nil {
				return nil, noopCleanup, serr
			}
		} else {
			if sz >= mmapMinFileBytes {
				if mapped, cleanup, ok := tryMmapReadOnly(f, sz); ok {
					return mapped, cleanup, nil
				}
			}
			if uint64(sz) > uint64(int(^uint(0)>>1)) {
				return nil, noopCleanup, zm.ErrLimitExceeded
			}
			buf := make([]byte, int(sz))
			n, rerr := io.ReadFull(f, buf)
			if rerr == io.ErrUnexpectedEOF || rerr == io.EOF {
				return buf[:n], noopCleanup, nil
			}
			if rerr != nil {
				return nil, noopCleanup, rerr
			}
			var extra [1]byte
			if en, _ := f.Read(extra[:]); en > 0 {
				if enforce && sz+1 > maxMem {
					return nil, noopCleanup, zm.ErrLimitExceeded
				}
				var rest []byte
				if enforce {
					rem := maxMem - sz
					rest, rerr = io.ReadAll(io.LimitReader(f, rem))
					if rerr != nil {
						return nil, noopCleanup, rerr
					}
					if int64(len(rest))+1 > rem {
						return nil, noopCleanup, zm.ErrLimitExceeded
					}
				} else {
					rest, rerr = io.ReadAll(f)
					if rerr != nil {
						return nil, noopCleanup, rerr
					}
				}
				buf = append(buf, extra[0])
				buf = append(buf, rest...)
			}
			return buf, noopCleanup, nil
		}
	}

	if !enforce {
		data, err := io.ReadAll(f)
		return data, noopCleanup, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxMem+1))
	if err != nil {
		return nil, noopCleanup, err
	}
	if int64(len(data)) > maxMem {
		return nil, noopCleanup, zm.ErrLimitExceeded
	}
	return data, noopCleanup, nil
}

func writeFileAtomic(target string, data []byte) error {
	realTarget := target
	if lfi, err := os.Lstat(target); err == nil && (lfi.Mode()&os.ModeSymlink) != 0 {
		if resolved, rerr := filepath.EvalSymlinks(target); rerr == nil {
			realTarget = resolved
		}
	}
	var existingMode os.FileMode
	existed := false
	if fi, err := os.Stat(realTarget); err == nil {
		existingMode = fi.Mode().Perm()
		existed = true
	}
	dir := filepath.Dir(realTarget)
	var tmp *os.File
	for attempt := range 64 {
		cand := filepath.Join(dir, fmt.Sprintf(".zm.tmp.%d.%d", os.Getpid(), attempt))
		f, err := os.OpenFile(cand, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			tmp = f
			break
		}
		if !os.IsExist(err) {
			return err
		}
	}
	if tmp == nil {
		var err error
		tmp, err = os.CreateTemp(dir, ".zm.tmp.*")
		if err != nil {
			return err
		}
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if existed {
		if err := os.Chmod(tmpName, existingMode); err != nil {
			return err
		}
	}
	if err := os.Rename(tmpName, realTarget); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func parseByteSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty size")
	}
	unitStart := len(s)
	for unitStart > 0 {
		c := s[unitStart-1]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			unitStart--
		} else {
			break
		}
	}
	numPart := strings.TrimSpace(s[:unitStart])
	unitPart := strings.ToUpper(s[unitStart:])
	if numPart == "" {
		return 0, fmt.Errorf("invalid byte size")
	}
	var mult int64
	switch unitPart {
	case "", "B":
		mult = 1
	case "K", "KB", "KIB":
		mult = 1 << 10
	case "M", "MB", "MIB":
		mult = 1 << 20
	case "G", "GB", "GIB":
		mult = 1 << 30
	default:
		return 0, fmt.Errorf("invalid byte size unit %q", s[unitStart:])
	}
	v, err := strconv.ParseInt(numPart, 10, 64)
	if err != nil || v < 0 || v > math.MaxInt64/mult {
		return 0, fmt.Errorf("invalid byte size")
	}
	return v * mult, nil
}

func printUsage(w io.Writer) error {
	_, err := fmt.Fprint(w, `Usage:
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
`)
	return err
}
