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

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stdout)
		return 0
	}
	switch args[0] {
	case "-h", "--help", "help":
		printUsage(stdout)
		return 0
	case "-V", "--version", "version":
		fmt.Fprintf(stdout, "zm %s (%s, simd=%v)\n", resolvedVersion(), runtime.Version(), zm.SIMDEnabled())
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
		fmt.Fprintln(stderr, "usage: zm diff [-u] [--stat] [--color] [--exit-code] <old> <new>")
		return 2
	}

	oldPath, newPath := positional[0], positional[1]
	fi1, err1 := os.Stat(oldPath)
	fi2, err2 := os.Stat(newPath)
	if err1 != nil || err2 != nil {
		fmt.Fprintf(stderr, "zm diff: %v\n", cmp.Or(err1, err2))
		return 2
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
			fmt.Fprintf(stderr, "zm diff: %v\n", err)
			return 2
		}
		if len(dres.Entries) == 0 {
			return 0
		}
		hasDiff = true
		if statOnly {
			for _, ent := range dres.Entries {
				label := cmp.Or(ent.NewPath, ent.OldPath)
				if ent.Diff != nil {
					st := ent.Diff.Stats()
					if _, werr := fmt.Fprintf(bw, "%s: +%d -%d ~%d moved\n", label, st.LinesAdded, st.LinesDeleted, st.LinesMoved); werr != nil {
						fmt.Fprintf(stderr, "zm diff: %v\n", werr)
						return 2
					}
				} else if ent.Kind == zm.FileModeChanged {
					if _, werr := fmt.Fprintf(bw, "%s: mode %s -> %s\n", label, ent.OldMode, ent.NewMode); werr != nil {
						fmt.Fprintf(stderr, "zm diff: %v\n", werr)
						return 2
					}
				} else {
					if _, werr := fmt.Fprintf(bw, "%s: symlink %q -> %q\n", label, ent.OldTarget, ent.NewTarget); werr != nil {
						fmt.Fprintf(stderr, "zm diff: %v\n", werr)
						return 2
					}
				}
			}
		} else if unified {
			if err := dres.FormatUnified(bw, opts...); err != nil {
				fmt.Fprintf(stderr, "zm diff: %v\n", err)
				return 2
			}
		} else {
			if err := dres.FormatStructural(bw, opts...); err != nil {
				fmt.Fprintf(stderr, "zm diff: %v\n", err)
				return 2
			}
		}
	} else {
		ob, err := readBoundedFile(oldPath, maxMem)
		if err != nil {
			fmt.Fprintf(stderr, "zm diff: %v\n", err)
			return 2
		}
		nb, err := readBoundedFile(newPath, maxMem)
		if err != nil {
			fmt.Fprintf(stderr, "zm diff: %v\n", err)
			return 2
		}
		if maxMem > 0 && int64(len(ob))+int64(len(nb)) > maxMem {
			fmt.Fprintf(stderr, "zm diff: %v\n", zm.ErrLimitExceeded)
			return 2
		}
		res := zm.Diff(ob, nb, opts...)
		if res.Err != nil {
			fmt.Fprintf(stderr, "zm diff: %v\n", res.Err)
			return 2
		}
		if res.HasChanges() {
			hasDiff = true
			var ferr error
			if statOnly {
				st := res.Stats()
				_, ferr = fmt.Fprintf(bw, "+%d -%d ~%d moved (%d blocks)\n", st.LinesAdded, st.LinesDeleted, st.LinesMoved, st.MoveBlocks)
			} else if unified {
				ferr = res.FormatUnified(bw, oldPath, newPath, opts...)
			} else {
				ferr = res.FormatStructural(bw, oldPath, newPath, opts...)
			}
			if ferr != nil {
				fmt.Fprintf(stderr, "zm diff: %v\n", ferr)
				return 2
			}
		}
	}

	if err := bw.Flush(); err != nil {
		fmt.Fprintf(stderr, "zm diff: %v\n", err)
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
		if args[i] == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		switch args[i] {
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
			pos = append(pos, args[i])
		}
	}
	if len(pos) != 2 {
		fmt.Fprintln(stderr, "usage: zm create-patch <old> <new> [-o patch.zmp]")
		return 2
	}
	ob, err := readBoundedFile(pos[0], maxMem)
	if err != nil {
		fmt.Fprintf(stderr, "zm: %v\n", err)
		return 2
	}
	nb, err := readBoundedFile(pos[1], maxMem)
	if err != nil {
		fmt.Fprintf(stderr, "zm: %v\n", err)
		return 2
	}
	p, err := zm.CreatePatch(ob, nb, zm.WithMaxMemory(maxMem))
	if err != nil {
		fmt.Fprintf(stderr, "zm: %v\n", err)
		return 2
	}
	if outPath != "" {
		if err := writeFileAtomic(outPath, p); err != nil {
			fmt.Fprintf(stderr, "zm: %v\n", err)
			return 2
		}
		return 0
	}
	if _, err := stdout.Write(p); err != nil {
		fmt.Fprintf(stderr, "zm: %v\n", err)
		return 2
	}
	return 0
}

func runApply(args []string, stdout, stderr io.Writer) int {
	var outPath string
	var maxMem int64 = 1 << 30 // safe 1 GiB default ceiling on untrusted patches
	var pos []string
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		switch args[i] {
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
			pos = append(pos, args[i])
		}
	}
	if len(pos) != 2 {
		fmt.Fprintln(stderr, "usage: zm apply <old> <patch.zmp> [-o reconstructed]")
		return 2
	}
	ob, err := readBoundedFile(pos[0], maxMem)
	if err != nil {
		fmt.Fprintf(stderr, "zm: %v\n", err)
		return 2
	}
	pb, err := readBoundedFile(pos[1], maxMem)
	if err != nil {
		fmt.Fprintf(stderr, "zm: %v\n", err)
		return 2
	}
	out, err := zm.ApplyPatch(ob, pb, zm.WithMaxMemory(maxMem))
	if err != nil {
		fmt.Fprintf(stderr, "zm: %v\n", err)
		return 1
	}
	if outPath != "" {
		if err := writeFileAtomic(outPath, out); err != nil {
			fmt.Fprintf(stderr, "zm: %v\n", err)
			return 2
		}
		return 0
	}
	if _, err := stdout.Write(out); err != nil {
		fmt.Fprintf(stderr, "zm: %v\n", err)
		return 2
	}
	return 0
}

func runMerge(args []string, stdout, stderr io.Writer) int {
	var (
		writeOurs   bool
		forceStdout bool
		outPath     string
		noMoves     bool
		tokMerge    bool
		maxMem      int64
		labels      zm.MergeLabels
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
		case "--in-place", "--git-driver":
			writeOurs = true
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
			i++
			if labels.Ours == "" {
				labels.Ours = args[i]
			} else if labels.Base == "" {
				labels.Base = args[i]
			} else {
				labels.Theirs = args[i]
			}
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
		fmt.Fprintln(stderr, "usage: zm merge [--git-driver] [--token-merge] [-p] [-o out] <base> <ours> <theirs>")
		return 2
	}

	baseB, err := readBoundedFile(pos[0], maxMem)
	if err != nil {
		fmt.Fprintf(stderr, "zm merge: %v\n", err)
		return 2
	}
	oursB, err := readBoundedFile(pos[1], maxMem)
	if err != nil {
		fmt.Fprintf(stderr, "zm merge: %v\n", err)
		return 2
	}
	theirsB, err := readBoundedFile(pos[2], maxMem)
	if err != nil {
		fmt.Fprintf(stderr, "zm merge: %v\n", err)
		return 2
	}

	if labels.Ours == "" {
		labels.Ours = pos[1]
	}
	if labels.Theirs == "" {
		labels.Theirs = pos[2]
	}

	mres := zm.Merge3Labeled(baseB, oursB, theirsB, labels,
		zm.WithDetectMoves(!noMoves),
		zm.WithTokenMerge(tokMerge),
		zm.WithMaxMemory(maxMem),
	)
	if mres.Err != nil {
		fmt.Fprintf(stderr, "zm merge: %v\n", mres.Err)
		return 2
	}

	target := outPath
	if !forceStdout && writeOurs && target == "" {
		target = pos[1]
	}
	if target != "" {
		if err := writeFileAtomic(target, mres.Merged); err != nil {
			fmt.Fprintf(stderr, "zm merge: %v\n", err)
			return 2
		}
	} else {
		if _, err := stdout.Write(mres.Merged); err != nil {
			fmt.Fprintf(stderr, "zm merge: %v\n", err)
			return 2
		}
	}

	if mres.HasConflicts {
		return 1
	}
	return 0
}

func readBoundedFile(path string, maxMem int64) ([]byte, error) {
	if maxMem <= 0 {
		return os.ReadFile(path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Mode().IsRegular() && fi.Size() > maxMem {
		return nil, zm.ErrLimitExceeded
	}
	data, err := io.ReadAll(io.LimitReader(f, maxMem+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxMem {
		return nil, zm.ErrLimitExceeded
	}
	return data, nil
}

// writeFileAtomic follows any existing target symlink to its real path, writes data to a temporary sibling file
// respecting process umask on new files (or preserving existing permissions on overwrites), fsyncs, and renames atomically.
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
	// Build a unique sibling temp path using O_CREATE|O_EXCL with 0666 so the OS applies the active process umask!
	var tmp *os.File
	for attempt := range 64 {
		cand := filepath.Join(dir, fmt.Sprintf(".zm.tmp.%d.%d", os.Getpid(), attempt))
		f, err := os.OpenFile(cand, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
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
	if existed {
		if err := tmp.Chmod(existingMode); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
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
	mult := int64(1)
	upper := strings.ToUpper(s)
	switch {
	case strings.HasSuffix(upper, "GIB"), strings.HasSuffix(upper, "GB"), strings.HasSuffix(upper, "G"):
		mult = 1 << 30
		s = strings.TrimRight(s, "gGiIbB")
	case strings.HasSuffix(upper, "MIB"), strings.HasSuffix(upper, "MB"), strings.HasSuffix(upper, "M"):
		mult = 1 << 20
		s = strings.TrimRight(s, "mMiIbB")
	case strings.HasSuffix(upper, "KIB"), strings.HasSuffix(upper, "KB"), strings.HasSuffix(upper, "K"):
		mult = 1 << 10
		s = strings.TrimRight(s, "kKiIbB")
	case strings.HasSuffix(upper, "B"):
		s = strings.TrimRight(s, "bB")
	}
	v, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || v <= 0 || v > math.MaxInt64/mult {
		return 0, fmt.Errorf("invalid byte size")
	}
	return v * mult, nil
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, `Usage:
  zm diff [-u] [--stat] [--color] [--exit-code] <old> <new>
                                                  Move- & structure-aware file or directory diff
  zm create-patch <old> <new> [-o patch.zmp]      Create CRC-32C-verified move-copy ZMP1 patch
  zm apply <old> <patch.zmp> [-o new]             Apply and verify ZMP1 patch
  zm merge [--git-driver] [--token-merge] [-p] [-o out] <base> <ours> <theirs>
                                                  Move-aware conflict-free 3-way merge
                                                  (Git driver config: driver = zm merge --git-driver %O %A %B)
`)
}
