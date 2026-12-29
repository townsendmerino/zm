package zm

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

var crc32cTable = crc32.MakeTable(crc32.Castagnoli)

func checksumCRC32C(b []byte) uint32 {
	return crc32.Checksum(b, crc32cTable)
}

const zmpMagic = "ZMP1"

const (
	zmpOpCopy    byte = 1 // copy(srcOffset uvarint, length uvarint) from oldBytes
	zmpOpLiteral byte = 2 // literal(length uvarint, raw bytes...)
)

// ErrUnsafeSymlinkTarget indicates a symlink target contains raw newline bytes that cannot be safely emitted in a unified patch.
var ErrUnsafeSymlinkTarget = errors.New("zm: symlink target contains newline characters")

// CreatePatch encodes a compact, lossless, move-aware ZMP1 patch from oldBytes to newBytes
// protected by dual Castagnoli CRC-32C checksums over both base and target bytes.
func CreatePatch(oldBytes, newBytes []byte, opts ...Option) ([]byte, error) {
	cfg := defaultDiffConfig(opts)
	if cfg.maxMemory > 0 && int64(len(oldBytes))+int64(len(newBytes)) > cfg.maxMemory {
		return nil, ErrLimitExceeded
	}
	res := Diff(oldBytes, newBytes, opts...)
	if res.Err != nil {
		return nil, res.Err
	}

	// Build a lookup from moved NewStart..NewEnd lines back to OldStart..OldEnd for copy-from-old encoding!
	moveByNewStart := make(map[int]*MovedBlock, len(res.Moves))
	for i := range res.Moves {
		mv := &res.Moves[i]
		moveByNewStart[mv.NewStart] = mv
	}

	type patchOp struct {
		isCopy bool
		off    int
		len    int
		lit    []byte
	}
	var ops []patchOp
	appendCopy := func(off, length int) {
		if length <= 0 {
			return
		}
		if len(ops) > 0 && ops[len(ops)-1].isCopy && ops[len(ops)-1].off+ops[len(ops)-1].len == off {
			ops[len(ops)-1].len += length
			return
		}
		ops = append(ops, patchOp{isCopy: true, off: off, len: length})
	}
	appendLit := func(b []byte) {
		if len(b) == 0 {
			return
		}
		if len(ops) > 0 && !ops[len(ops)-1].isCopy {
			ops[len(ops)-1].lit = append(ops[len(ops)-1].lit, b...)
			return
		}
		ops = append(ops, patchOp{isCopy: false, lit: bytes.Clone(b)})
	}

	for _, sp := range res.Spans {
		switch sp.Kind {
		case OpEqual:
			rawEq := res.OldDoc.RangeBytes(sp.OldStart, sp.OldEnd)
			if len(rawEq) > 0 {
				appendCopy(res.OldDoc.lines[sp.OldStart].start, len(rawEq))
			}
		case OpDelete:
			// Omitted in target
		case OpInsert:
			ln := sp.NewStart
			for ln < sp.NewEnd {
				if mv, ok := moveByNewStart[ln]; ok && mv.NewEnd <= sp.NewEnd {
					// Encode moved block using its inner diff spans so unchanged lines inside a moved+edited
					// function are ALSO copied from oldBytes rather than re-transmitted as literals!
					for _, isp := range mv.InnerSpans {
						switch isp.Kind {
						case OpEqual:
							oLo := mv.OldStart + isp.OldStart
							oHi := mv.OldStart + isp.OldEnd
							sub := res.OldDoc.RangeBytes(oLo, oHi)
							if len(sub) > 0 {
								appendCopy(res.OldDoc.lines[oLo].start, len(sub))
							}
						case OpInsert:
							nLo := mv.NewStart + isp.NewStart
							nHi := mv.NewStart + isp.NewEnd
							appendLit(res.NewDoc.RangeBytes(nLo, nHi))
						}
					}
					ln = mv.NewEnd
					continue
				}
				appendLit(res.NewDoc.LineBytes(ln))
				ln++
			}
		}
	}

	var buf []byte
	buf = append(buf, zmpMagic...)
	var hdr [8]byte
	binary.LittleEndian.PutUint32(hdr[0:4], checksumCRC32C(oldBytes))
	binary.LittleEndian.PutUint32(hdr[4:8], checksumCRC32C(newBytes))
	buf = append(buf, hdr[:]...)
	buf = binary.AppendUvarint(buf, uint64(len(oldBytes)))
	buf = binary.AppendUvarint(buf, uint64(len(newBytes)))
	buf = binary.AppendUvarint(buf, uint64(len(ops)))

	for _, op := range ops {
		if op.isCopy {
			buf = append(buf, zmpOpCopy)
			buf = binary.AppendUvarint(buf, uint64(op.off))
			buf = binary.AppendUvarint(buf, uint64(op.len))
		} else {
			buf = append(buf, zmpOpLiteral)
			buf = binary.AppendUvarint(buf, uint64(len(op.lit)))
			buf = append(buf, op.lit...)
		}
	}
	return buf, nil
}

// ApplyPatch reconstructs newBytes from oldBytes and a ZMP1 patch, verifying both base and output CRC-32C checksums.
func ApplyPatch(oldBytes, patch []byte, opts ...Option) ([]byte, error) {
	cfg := defaultDiffConfig(opts)
	if len(patch) < 15 || string(patch[:4]) != zmpMagic {
		return nil, ErrCorruptPatch
	}
	wantOldCRC := binary.LittleEndian.Uint32(patch[4:8])
	wantNewCRC := binary.LittleEndian.Uint32(patch[8:12])
	pos := 12

	oldLen, n := binary.Uvarint(patch[pos:])
	if n <= 0 {
		return nil, ErrCorruptPatch
	}
	pos += n
	newLen, n := binary.Uvarint(patch[pos:])
	if n <= 0 {
		return nil, ErrCorruptPatch
	}
	pos += n
	numOps, n := binary.Uvarint(patch[pos:])
	if n <= 0 {
		return nil, ErrCorruptPatch
	}
	pos += n

	if uint64(len(oldBytes)) != oldLen || checksumCRC32C(oldBytes) != wantOldCRC {
		return nil, ErrBaseMismatch
	}
	if newLen > uint64(int(^uint(0)>>1)) {
		return nil, ErrLimitExceeded
	}
	if cfg.maxMemory > 0 && (int64(len(oldBytes))+int64(len(patch))+int64(newLen) > cfg.maxMemory || int64(newLen) > cfg.maxMemory) {
		return nil, ErrLimitExceeded
	}
	// Each encoded operation consumes at least 3 bytes in patch (1 op byte + >=2 uvarint bytes).
	if numOps > uint64(len(patch)-pos)/3 || (numOps == 0 && newLen > 0) || numOps > newLen+1 {
		return nil, ErrCorruptPatch
	}

	initCap := int(min(newLen, uint64(min(len(oldBytes)+len(patch), 4<<20))))
	out := make([]byte, 0, initCap)
	for range numOps {
		if pos >= len(patch) {
			return nil, ErrCorruptPatch
		}
		op := patch[pos]
		pos++
		switch op {
		case zmpOpCopy:
			off, n1 := binary.Uvarint(patch[pos:])
			if n1 <= 0 {
				return nil, ErrCorruptPatch
			}
			pos += n1
			length, n2 := binary.Uvarint(patch[pos:])
			if n2 <= 0 {
				return nil, ErrCorruptPatch
			}
			pos += n2
			if off > uint64(len(oldBytes)) || length > uint64(len(oldBytes))-off {
				return nil, ErrCorruptPatch
			}
			if uint64(len(out))+length > newLen {
				return nil, ErrCorruptPatch
			}
			out = append(out, oldBytes[int(off):int(off+length)]...)

		case zmpOpLiteral:
			length, n1 := binary.Uvarint(patch[pos:])
			if n1 <= 0 {
				return nil, ErrCorruptPatch
			}
			pos += n1
			if length > uint64(len(patch)-pos) || uint64(len(out))+length > newLen {
				return nil, ErrCorruptPatch
			}
			out = append(out, patch[pos:pos+int(length)]...)
			pos += int(length)

		default:
			return nil, ErrCorruptPatch
		}
	}

	if pos != len(patch) || uint64(len(out)) != newLen || checksumCRC32C(out) != wantNewCRC {
		return nil, ErrCorruptPatch
	}
	return out, nil
}

// --- Structural, Unified, & Summary Formatters ---

const (
	ansiReset   = "\x1b[0m"
	ansiRed     = "\x1b[31m"
	ansiGreen   = "\x1b[32m"
	ansiCyan    = "\x1b[36m"
	ansiMagenta = "\x1b[35m"
	ansiBold    = "\x1b[1m"
)

// Stats summarizes added, deleted, and moved line counts for a DiffResult.
type DiffStats struct {
	LinesAdded   int
	LinesDeleted int
	LinesMoved   int
	MoveBlocks   int
}

// Stats returns line-level change metrics separating true additions/deletions from relocated lines.
func (r *DiffResult) Stats() DiffStats {
	var st DiffStats
	st.MoveBlocks = len(r.Moves)
	for _, sp := range r.Spans {
		switch sp.Kind {
		case OpDelete:
			for ln := sp.OldStart; ln < sp.OldEnd; ln++ {
				if r.DelMoveByLn[ln] > 0 {
					st.LinesMoved++
				} else {
					st.LinesDeleted++
				}
			}
		case OpInsert:
			for ln := sp.NewStart; ln < sp.NewEnd; ln++ {
				if r.InsMoveByLn[ln] == 0 {
					st.LinesAdded++
				}
			}
		}
	}
	// Count inner edits inside moved+edited blocks:
	for _, mv := range r.Moves {
		if mv.Exact {
			continue
		}
		for _, isp := range mv.InnerSpans {
			switch isp.Kind {
			case OpDelete:
				st.LinesDeleted += isp.OldEnd - isp.OldStart
			case OpInsert:
				st.LinesAdded += isp.NewEnd - isp.NewStart
			}
		}
	}
	return st
}

// HasChanges reports whether OldDoc and NewDoc differ.
func (r *DiffResult) HasChanges() bool {
	return !bytes.Equal(r.OldDoc.raw, r.NewDoc.raw)
}

// FormatStructural writes a compact move- and token-aware diff where moved blocks are summarized
// once with only their inner edits (dramatically shrinking refactor diffs for humans and LLM agents).
func (r *DiffResult) FormatStructural(w io.Writer, oldName, newName string, opts ...Option) error {
	if !r.HasChanges() {
		return nil
	}
	cfg := defaultDiffConfig(opts)
	var b strings.Builder

	cBold, cRed, cGreen, cCyan, cMag, cRst := "", "", "", "", "", ""
	if cfg.color {
		cBold, cRed, cGreen, cCyan, cMag, cRst = ansiBold, ansiRed, ansiGreen, ansiCyan, ansiMagenta, ansiReset
	}

	st := r.Stats()
	fmt.Fprintf(&b, "%s--- %s%s\n%s+++ %s%s\n", cBold, oldName, cRst, cBold, newName, cRst)
	fmt.Fprintf(&b, "%s@@ summary: +%d -%d ~%d moved lines (%d moved blocks) @@%s\n",
		cCyan, st.LinesAdded, st.LinesDeleted, st.LinesMoved, st.MoveBlocks, cRst)

	// 1. Emit moved block summaries + inner diffs (if any):
	moveByID := make(map[int]*MovedBlock, len(r.Moves))
	for i := range r.Moves {
		mv := &r.Moves[i]
		moveByID[mv.ID] = mv
		label := "exact"
		if !mv.Exact {
			if mv.TrimExact {
				label = "re-indented"
			} else {
				label = fmt.Sprintf("edited, %.0f%% similar", mv.Similarity*100)
			}
		}
		fmt.Fprintf(&b, "%s~ [move #%d] lines %d..%d -> %d..%d (%d lines, %s)%s\n",
			cMag, mv.ID, mv.OldStart+1, mv.OldEnd, mv.NewStart+1, mv.NewEnd, mv.NewEnd-mv.NewStart, label, cRst)
		if !mv.Exact && !mv.TrimExact {
			for _, isp := range mv.InnerSpans {
				switch isp.Kind {
				case OpDelete:
					for k := isp.OldStart; k < isp.OldEnd; k++ {
						writeFormattedLine(&b, cRed, "  - ", r.OldDoc.LineBytes(mv.OldStart+k), cRst)
					}
				case OpInsert:
					for k := isp.NewStart; k < isp.NewEnd; k++ {
						writeFormattedLine(&b, cGreen, "  + ", r.NewDoc.LineBytes(mv.NewStart+k), cRst)
					}
				}
			}
		}
	}

	// 2. Emit non-move hunks with surrounding context:
	for idx, sp := range r.Spans {
		if sp.Kind == OpEqual {
			continue
		}
		if sp.Kind == OpDelete {
			hasUnmoved := false
			for ln := sp.OldStart; ln < sp.OldEnd; ln++ {
				if r.DelMoveByLn[ln] == 0 {
					hasUnmoved = true
					break
				}
			}
			if !hasUnmoved {
				continue
			}
			fmt.Fprintf(&b, "%s@@ -%d,%d +%d,0 @@%s\n", cCyan, sp.OldStart+1, sp.OldEnd-sp.OldStart, sp.NewStart+1, cRst)
			// Leading context from preceding OpEqual
			if idx > 0 && r.Spans[idx-1].Kind == OpEqual && cfg.contextLn > 0 {
				eq := r.Spans[idx-1]
				cStart := max(eq.OldStart, eq.OldEnd-cfg.contextLn)
				for ln := cStart; ln < eq.OldEnd; ln++ {
					writeFormattedLine(&b, "", " ", r.OldDoc.LineBytes(ln), "")
				}
			}
			for ln := sp.OldStart; ln < sp.OldEnd; ln++ {
				if mid := r.DelMoveByLn[ln]; mid > 0 {
					mv := moveByID[mid]
					fmt.Fprintf(&b, "%s~ [moved -> #%d lines %d..%d]%s\n", cMag, mid, mv.NewStart+1, mv.NewEnd, cRst)
					ln = mv.OldEnd - 1
					continue
				}
				writeFormattedLine(&b, cRed, "-", r.OldDoc.LineBytes(ln), cRst)
			}
		} else if sp.Kind == OpInsert {
			hasUnmoved := false
			for ln := sp.NewStart; ln < sp.NewEnd; ln++ {
				if r.InsMoveByLn[ln] == 0 {
					hasUnmoved = true
					break
				}
			}
			if !hasUnmoved {
				continue
			}
			fmt.Fprintf(&b, "%s@@ -%d,0 +%d,%d @@%s\n", cCyan, sp.OldStart+1, sp.NewStart+1, sp.NewEnd-sp.NewStart, cRst)
			for ln := sp.NewStart; ln < sp.NewEnd; ln++ {
				if mid := r.InsMoveByLn[ln]; mid > 0 {
					mv := moveByID[mid]
					fmt.Fprintf(&b, "%s~ [moved <- #%d lines %d..%d]%s\n", cMag, mid, mv.OldStart+1, mv.OldEnd, cRst)
					ln = mv.NewEnd - 1
					continue
				}
				writeFormattedLine(&b, cGreen, "+", r.NewDoc.LineBytes(ln), cRst)
			}
			if idx+1 < len(r.Spans) && r.Spans[idx+1].Kind == OpEqual && cfg.contextLn > 0 {
				eq := r.Spans[idx+1]
				cEnd := min(eq.NewEnd, eq.NewStart+cfg.contextLn)
				for ln := eq.NewStart; ln < cEnd; ln++ {
					writeFormattedLine(&b, "", " ", r.NewDoc.LineBytes(ln), "")
				}
			}
		}
	}

	_, err := io.WriteString(w, b.String())
	return err
}

// FormatUnified writes standard POSIX/GNU `diff -u` unified hunks compatible with `patch -p0`/`git apply`.
func (r *DiffResult) FormatUnified(w io.Writer, oldName, newName string, opts ...Option) error {
	if !r.HasChanges() {
		return nil
	}
	cfg := defaultDiffConfig(opts)
	ctx := cfg.contextLn

	// Group non-equal spans separated by <= 2*ctx equal lines into unified hunks:
	type hunkGroup struct {
		firstSpan int
		lastSpan  int
	}
	var groups []hunkGroup
	for i, sp := range r.Spans {
		if sp.Kind == OpEqual {
			continue
		}
		if len(groups) == 0 {
			groups = append(groups, hunkGroup{firstSpan: i, lastSpan: i})
			continue
		}
		prev := &groups[len(groups)-1]
		// Compute equal lines between prev.lastSpan and i:
		eqLines := 0
		for k := prev.lastSpan + 1; k < i; k++ {
			if r.Spans[k].Kind == OpEqual {
				eqLines += r.Spans[k].OldEnd - r.Spans[k].OldStart
			}
		}
		if eqLines <= 2*ctx {
			prev.lastSpan = i
		} else {
			groups = append(groups, hunkGroup{firstSpan: i, lastSpan: i})
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "--- %s\n+++ %s\n", formatGitHeaderPath(oldName), formatGitHeaderPath(newName))

	for _, g := range groups {
		fSp := r.Spans[g.firstSpan]
		lSp := r.Spans[g.lastSpan]
		oldLo := max(0, fSp.OldStart-ctx)
		newLo := max(0, fSp.NewStart-ctx)
		oldHi := min(r.OldDoc.NumLines(), lSp.OldEnd+ctx)
		newHi := min(r.NewDoc.NumLines(), lSp.NewEnd+ctx)

		oldCount := oldHi - oldLo
		newCount := newHi - newLo
		oldDisp := oldLo + 1
		if oldCount == 0 {
			oldDisp = oldLo
		}
		newDisp := newLo + 1
		if newCount == 0 {
			newDisp = newLo
		}
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", oldDisp, oldCount, newDisp, newCount)

		// Leading context:
		for ln := oldLo; ln < fSp.OldStart; ln++ {
			writeUnifiedLine(&b, ' ', r.OldDoc.LineBytes(ln))
		}
		for sIdx := g.firstSpan; sIdx <= g.lastSpan; sIdx++ {
			sp := r.Spans[sIdx]
			switch sp.Kind {
			case OpEqual:
				for ln := sp.OldStart; ln < sp.OldEnd; ln++ {
					writeUnifiedLine(&b, ' ', r.OldDoc.LineBytes(ln))
				}
			case OpDelete:
				for ln := sp.OldStart; ln < sp.OldEnd; ln++ {
					writeUnifiedLine(&b, '-', r.OldDoc.LineBytes(ln))
				}
			case OpInsert:
				for ln := sp.NewStart; ln < sp.NewEnd; ln++ {
					writeUnifiedLine(&b, '+', r.NewDoc.LineBytes(ln))
				}
			}
		}
		// Trailing context:
		for ln := lSp.OldEnd; ln < oldHi; ln++ {
			writeUnifiedLine(&b, ' ', r.OldDoc.LineBytes(ln))
		}
	}

	_, err := io.WriteString(w, b.String())
	return err
}

func writeFormattedLine(b *strings.Builder, color, prefix string, line []byte, reset string) {
	b.WriteString(color)
	b.WriteString(prefix)
	trimmedNL := bytes.TrimRight(line, "\r\n")
	b.Write(trimmedNL)
	b.WriteString(reset)
	b.WriteByte('\n')
}

func writeUnifiedLine(b *strings.Builder, sign byte, line []byte) {
	b.WriteByte(sign)
	hasNL := len(line) > 0 && line[len(line)-1] == '\n'
	b.Write(line)
	if !hasNL {
		b.WriteString("\n\\ No newline at end of file\n")
	}
}

// --- Multi-Core Directory & Cross-File Move Analyzer ---

// CrossFileMove records a structural block relocated from one file in oldDir to a different file in newDir.
type CrossFileMove struct {
	OldPath    string
	OldStart   int
	OldEnd     int
	NewPath    string
	NewStart   int
	NewEnd     int
	Exact      bool
	Similarity float64
}

// FileChangeKind categorizes a file entry in DirDiffResult.
type FileChangeKind uint8

const (
	FileModified FileChangeKind = iota
	FileAdded
	FileDeleted
	FileRenamed
	FileSymlinkChanged
	FileModeChanged
)

// FileDiffEntry represents one changed, added, deleted, renamed, mode-changed, or symlink-modified entry in a directory comparison.
type FileDiffEntry struct {
	Kind       FileChangeKind
	OldPath    string
	NewPath    string
	OldMode    string // "100644" or "100755"
	NewMode    string // "100644" or "100755"
	OldTarget  string // symlink target when Kind == FileSymlinkChanged
	NewTarget  string // symlink target when Kind == FileSymlinkChanged
	Similarity float64
	Diff       *DiffResult
}

// DirDiffResult summarizes all file changes, renames, symlinks, and cross-file function/block moves between two directories.
type DirDiffResult struct {
	Entries        []FileDiffEntry
	CrossFileMoves []CrossFileMove
}

type treeEntry struct {
	isSymlink  bool
	isExec     bool
	linkTarget string
	size       int64
}

func gitFileMode(isExec bool) string {
	if isExec {
		return "100755"
	}
	return "100644"
}

// DiffDir compares two directory trees in parallel, following root symlinks and detecting file renames,
// empty-file additions/deletions, symlink retargets, AND cross-file moved code blocks!
func DiffDir(oldDir, newDir string, opts ...Option) (*DirDiffResult, error) {
	cfg := defaultDiffConfig(opts)
	oldRoot, err := resolveDirRoot(oldDir)
	if err != nil {
		return nil, err
	}
	newRoot, err := resolveDirRoot(newDir)
	if err != nil {
		return nil, err
	}
	oldEntries, totalOldSize, err := walkTreeEntries(oldRoot)
	if err != nil {
		return nil, err
	}
	newEntries, totalNewSize, err := walkTreeEntries(newRoot)
	if err != nil {
		return nil, err
	}
	if cfg.maxMemory > 0 && totalOldSize+totalNewSize > cfg.maxMemory {
		return nil, ErrLimitExceeded
	}

	res := &DirDiffResult{}
	var deferredSymlinkAdds []FileDiffEntry
	var commonPaths, deletedPaths, addedPaths []string

	allPaths := make(map[string]struct{}, len(oldEntries)+len(newEntries))
	for p := range oldEntries {
		allPaths[p] = struct{}{}
	}
	for p := range newEntries {
		allPaths[p] = struct{}{}
	}
	sortedAll := make([]string, 0, len(allPaths))
	for p := range allPaths {
		sortedAll = append(sortedAll, p)
	}
	slices.Sort(sortedAll)

	for _, p := range sortedAll {
		oe, okO := oldEntries[p]
		ne, okN := newEntries[p]
		if (okO && oe.isSymlink) || (okN && ne.isSymlink) {
			if okO && okN && oe.isSymlink && ne.isSymlink {
				if oe.linkTarget != ne.linkTarget {
					res.Entries = append(res.Entries, FileDiffEntry{
						Kind:      FileSymlinkChanged,
						OldPath:   p,
						NewPath:   p,
						OldTarget: oe.linkTarget,
						NewTarget: ne.linkTarget,
					})
				}
			} else if okO && oe.isSymlink {
				res.Entries = append(res.Entries, FileDiffEntry{
					Kind:      FileSymlinkChanged,
					OldPath:   p,
					OldTarget: oe.linkTarget,
				})
				if okN && !ne.isSymlink {
					addedPaths = append(addedPaths, p)
				}
			} else if okN && ne.isSymlink {
				if okO && !oe.isSymlink {
					deletedPaths = append(deletedPaths, p)
				}
				deferredSymlinkAdds = append(deferredSymlinkAdds, FileDiffEntry{
					Kind:      FileSymlinkChanged,
					NewPath:   p,
					NewTarget: ne.linkTarget,
				})
			}
			continue
		}
		if okO && okN {
			commonPaths = append(commonPaths, p)
		} else if okO {
			deletedPaths = append(deletedPaths, p)
		} else {
			addedPaths = append(addedPaths, p)
		}
	}

	// 1. Diff common regular files in parallel:
	modEntries := make([]*FileDiffEntry, len(commonPaths))
	var wg sync.WaitGroup
	sem := make(chan struct{}, max(1, cfg.workers))
	var firstErr error
	var errMu sync.Mutex

	for idx, rel := range commonPaths {
		wg.Add(1)
		go func(i int, p string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			ob, err1 := os.ReadFile(filepath.Join(oldRoot, p))
			nb, err2 := os.ReadFile(filepath.Join(newRoot, p))
			if err1 != nil || err2 != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = cmp.Or(err1, err2)
				}
				errMu.Unlock()
				return
			}
			oMode := gitFileMode(oldEntries[p].isExec)
			nMode := gitFileMode(newEntries[p].isExec)
			if bytes.Equal(ob, nb) {
				if oMode != nMode {
					modEntries[i] = &FileDiffEntry{
						Kind:    FileModeChanged,
						OldPath: p,
						NewPath: p,
						OldMode: oMode,
						NewMode: nMode,
					}
				}
				return
			}
			dr := Diff(ob, nb, opts...)
			if dr.Err != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = dr.Err
				}
				errMu.Unlock()
				return
			}
			modEntries[i] = &FileDiffEntry{
				Kind:    FileModified,
				OldPath: p,
				NewPath: p,
				OldMode: oMode,
				NewMode: nMode,
				Diff:    dr,
			}
		}(idx, rel)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}

	for _, e := range modEntries {
		if e != nil {
			res.Entries = append(res.Entries, *e)
		}
	}

	// 2. Pair non-empty whole-file renames among deletedPaths <-> addedPaths using MinHash + Dice similarity!
	delDocs := make([]*Doc, len(deletedPaths))
	delCands := make([]blockCandidate, len(deletedPaths))
	delValid := make([]bool, len(deletedPaths))
	for i, p := range deletedPaths {
		b, err := os.ReadFile(filepath.Join(oldRoot, p))
		if err != nil {
			return nil, err
		}
		delDocs[i] = ScanDoc(b)
		if c, ok := buildCandidate(delDocs[i], 0, delDocs[i].NumLines(), 0); ok {
			delCands[i] = c
			delValid[i] = true
		}
	}

	addDocs := make([]*Doc, len(addedPaths))
	addCands := make([]blockCandidate, len(addedPaths))
	addValid := make([]bool, len(addedPaths))
	for i, p := range addedPaths {
		b, err := os.ReadFile(filepath.Join(newRoot, p))
		if err != nil {
			return nil, err
		}
		addDocs[i] = ScanDoc(b)
		if c, ok := buildCandidate(addDocs[i], 0, addDocs[i].NumLines(), 0); ok {
			addCands[i] = c
			addValid[i] = true
		}
	}

	usedDelFile := make([]bool, len(deletedPaths))
	usedAddFile := make([]bool, len(addedPaths))
	for di := range deletedPaths {
		if len(delDocs[di].raw) == 0 {
			continue // do not pair empty files as renames
		}
		bestAI := -1
		bestSim := 0.0
		for ai := range addedPaths {
			if usedAddFile[ai] || len(addDocs[ai].raw) == 0 {
				continue
			}
			if bytes.Equal(delDocs[di].raw, addDocs[ai].raw) {
				bestAI = ai
				bestSim = 1.0
				break
			}
			if delValid[di] && addValid[ai] {
				sim := diceSimilarity(delCands[di].shingles, addCands[ai].shingles)
				if sim >= cfg.minMoveSim && sim > bestSim {
					bestSim = sim
					bestAI = ai
				}
			}
		}
		if bestAI >= 0 {
			usedDelFile[di] = true
			usedAddFile[bestAI] = true
			dr := diffScannedDocs(delDocs[di], addDocs[bestAI], &cfg)
			res.Entries = append(res.Entries, FileDiffEntry{
				Kind:       FileRenamed,
				OldPath:    deletedPaths[di],
				NewPath:    addedPaths[bestAI],
				OldMode:    gitFileMode(oldEntries[deletedPaths[di]].isExec),
				NewMode:    gitFileMode(newEntries[addedPaths[bestAI]].isExec),
				Similarity: bestSim,
				Diff:       dr,
			})
		}
	}

	for di, p := range deletedPaths {
		if !usedDelFile[di] {
			res.Entries = append(res.Entries, FileDiffEntry{
				Kind:    FileDeleted,
				OldPath: p,
				OldMode: gitFileMode(oldEntries[p].isExec),
				Diff:    diffScannedDocs(delDocs[di], &Doc{}, &cfg),
			})
		}
	}
	for ai, p := range addedPaths {
		if !usedAddFile[ai] {
			res.Entries = append(res.Entries, FileDiffEntry{
				Kind:    FileAdded,
				NewPath: p,
				NewMode: gitFileMode(newEntries[p].isExec),
				Diff:    diffScannedDocs(&Doc{}, addDocs[ai], &cfg),
			})
		}
	}
	res.Entries = append(res.Entries, deferredSymlinkAdds...)

	// 3. Cross-File Moved Function/Block Detection across all unmatched deleted/inserted blocks!
	if cfg.detectMoves {
		type xfCand struct {
			path string
			cand blockCandidate
		}
		var xDels, xIns []xfCand
		for i := range res.Entries {
			ent := &res.Entries[i]
			if ent.Diff == nil {
				continue
			}
			for _, sp := range ent.Diff.Spans {
				if sp.Kind == OpDelete && ent.OldPath != "" {
					for _, sub := range splitStructuralSubBlocks(ent.Diff.OldDoc, sp.OldStart, sp.OldEnd, sp.OldStart) {
						if ent.Diff.DelMoveByLn[sub[0]] > 0 {
							continue // already paired intra-file
						}
						if c, ok := buildCandidate(ent.Diff.OldDoc, sub[0], sub[1], sub[2]); ok {
							xDels = append(xDels, xfCand{path: ent.OldPath, cand: c})
						}
					}
				} else if sp.Kind == OpInsert && ent.NewPath != "" {
					for _, sub := range splitStructuralSubBlocks(ent.Diff.NewDoc, sp.NewStart, sp.NewEnd, sp.OldStart) {
						if ent.Diff.InsMoveByLn[sub[0]] > 0 {
							continue // already paired intra-file
						}
						if c, ok := buildCandidate(ent.Diff.NewDoc, sub[0], sub[1], sub[2]); ok {
							xIns = append(xIns, xfCand{path: ent.NewPath, cand: c})
						}
					}
				}
			}
		}

		type xPair struct {
			d, i int
			sim  float64
		}
		var xPairs []xPair
		for di := range xDels {
			for ii := range xIns {
				if xDels[di].path == xIns[ii].path {
					continue
				}
				dc, ic := &xDels[di].cand, &xIns[ii].cand
				if dc.nonBlank == ic.nonBlank && dc.trimHash == ic.trimHash && checkTrimmedBlockEqual(dc.doc, dc.start, dc.end, ic.doc, ic.start, ic.end) {
					xPairs = append(xPairs, xPair{d: di, i: ii, sim: 1.0})
					continue
				}
				if minHashEstimate(&dc.sig, &ic.sig)+0.20 < cfg.minMoveSim {
					continue
				}
				if sim := diceSimilarity(dc.shingles, ic.shingles); sim >= cfg.minMoveSim {
					xPairs = append(xPairs, xPair{d: di, i: ii, sim: sim})
				}
			}
		}
		slices.SortFunc(xPairs, func(a, b xPair) int { return cmp.Compare(b.sim, a.sim) })
		uD := make([]bool, len(xDels))
		uI := make([]bool, len(xIns))
		for _, xp := range xPairs {
			if uD[xp.d] || uI[xp.i] {
				continue
			}
			uD[xp.d] = true
			uI[xp.i] = true
			dc, ic := xDels[xp.d].cand, xIns[xp.i].cand
			res.CrossFileMoves = append(res.CrossFileMoves, CrossFileMove{
				OldPath:    xDels[xp.d].path,
				OldStart:   dc.start,
				OldEnd:     dc.end,
				NewPath:    xIns[xp.i].path,
				NewStart:   ic.start,
				NewEnd:     ic.end,
				Exact:      bytes.Equal(dc.doc.RangeBytes(dc.start, dc.end), ic.doc.RangeBytes(ic.start, ic.end)),
				Similarity: xp.sim,
			})
		}
	}
	return res, nil
}

func formatGitHeaderPath(p string) string {
	if p == "/dev/null" {
		return p
	}
	needsQuote := false
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c < 0x20 || c >= 0x7F || c == '"' || c == '\\' {
			needsQuote = true
			break
		}
	}
	if !needsQuote {
		return p
	}
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch c {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if c < 0x20 || c >= 0x7F {
				fmt.Fprintf(&b, `\%03o`, c)
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func validateSafeSymlinkTarget(target string) error {
	if strings.ContainsAny(target, "\r\n") {
		return ErrUnsafeSymlinkTarget
	}
	return nil
}

// FormatUnified writes a git-apply-compatible multi-file unified diff for the entire directory comparison.
func (dr *DirDiffResult) FormatUnified(w io.Writer, opts ...Option) error {
	for _, ent := range dr.Entries {
		oMode := cmp.Or(ent.OldMode, "100644")
		nMode := cmp.Or(ent.NewMode, "100644")
		switch ent.Kind {
		case FileModeChanged:
			qa := formatGitHeaderPath("a/" + ent.OldPath)
			qb := formatGitHeaderPath("b/" + ent.NewPath)
			if _, err := fmt.Fprintf(w, "diff --git %s %s\nold mode %s\nnew mode %s\n", qa, qb, oMode, nMode); err != nil {
				return err
			}
		case FileModified:
			qa := formatGitHeaderPath("a/" + ent.OldPath)
			qb := formatGitHeaderPath("b/" + ent.NewPath)
			if _, err := fmt.Fprintf(w, "diff --git %s %s\n", qa, qb); err != nil {
				return err
			}
			if oMode != nMode {
				if _, err := fmt.Fprintf(w, "old mode %s\nnew mode %s\n", oMode, nMode); err != nil {
					return err
				}
			}
			if err := ent.Diff.FormatUnified(w, "a/"+ent.OldPath, "b/"+ent.NewPath, opts...); err != nil {
				return err
			}
		case FileAdded:
			qa := formatGitHeaderPath("a/" + ent.NewPath)
			qb := formatGitHeaderPath("b/" + ent.NewPath)
			if _, err := fmt.Fprintf(w, "diff --git %s %s\nnew file mode %s\n", qa, qb, nMode); err != nil {
				return err
			}
			if err := ent.Diff.FormatUnified(w, "/dev/null", "b/"+ent.NewPath, opts...); err != nil {
				return err
			}
		case FileDeleted:
			qa := formatGitHeaderPath("a/" + ent.OldPath)
			qb := formatGitHeaderPath("b/" + ent.OldPath)
			if _, err := fmt.Fprintf(w, "diff --git %s %s\ndeleted file mode %s\n", qa, qb, oMode); err != nil {
				return err
			}
			if err := ent.Diff.FormatUnified(w, "a/"+ent.OldPath, "/dev/null", opts...); err != nil {
				return err
			}
		case FileRenamed:
			qa := formatGitHeaderPath("a/" + ent.OldPath)
			qb := formatGitHeaderPath("b/" + ent.NewPath)
			qFrom := formatGitHeaderPath(ent.OldPath)
			qTo := formatGitHeaderPath(ent.NewPath)
			if _, err := fmt.Fprintf(w, "diff --git %s %s\n", qa, qb); err != nil {
				return err
			}
			if oMode != nMode {
				if _, err := fmt.Fprintf(w, "old mode %s\nnew mode %s\n", oMode, nMode); err != nil {
					return err
				}
			}
			if _, err := fmt.Fprintf(w, "similarity index %d%%\nrename from %s\nrename to %s\n",
				int(ent.Similarity*100), qFrom, qTo); err != nil {
				return err
			}
			if ent.Diff != nil && ent.Diff.HasChanges() {
				if err := ent.Diff.FormatUnified(w, "a/"+ent.OldPath, "b/"+ent.NewPath, opts...); err != nil {
					return err
				}
			}
		case FileSymlinkChanged:
			if err := validateSafeSymlinkTarget(ent.OldTarget); err != nil {
				return err
			}
			if err := validateSafeSymlinkTarget(ent.NewTarget); err != nil {
				return err
			}
			if ent.OldTarget != "" && ent.NewTarget != "" {
				qa := formatGitHeaderPath("a/" + ent.OldPath)
				qb := formatGitHeaderPath("b/" + ent.NewPath)
				if _, err := fmt.Fprintf(w, "diff --git %s %s\n--- %s\n+++ %s\n@@ -1 +1 @@\n-%s\n\\ No newline at end of file\n+%s\n\\ No newline at end of file\n",
					qa, qb, qa, qb, ent.OldTarget, ent.NewTarget); err != nil {
					return err
				}
			} else if ent.NewTarget != "" {
				qa := formatGitHeaderPath("a/" + ent.NewPath)
				qb := formatGitHeaderPath("b/" + ent.NewPath)
				if _, err := fmt.Fprintf(w, "diff --git %s %s\nnew file mode 120000\n--- /dev/null\n+++ %s\n@@ -0,0 +1 @@\n+%s\n\\ No newline at end of file\n",
					qa, qb, qb, ent.NewTarget); err != nil {
					return err
				}
			} else {
				qa := formatGitHeaderPath("a/" + ent.OldPath)
				qb := formatGitHeaderPath("b/" + ent.OldPath)
				if _, err := fmt.Fprintf(w, "diff --git %s %s\ndeleted file mode 120000\n--- %s\n+++ /dev/null\n@@ -1 +0,0 @@\n-%s\n\\ No newline at end of file\n",
					qa, qb, qa, ent.OldTarget); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// FormatStructural writes a compact move-, rename-, and symlink-annotated structural directory diff.
func (dr *DirDiffResult) FormatStructural(w io.Writer, opts ...Option) error {
	for _, xm := range dr.CrossFileMoves {
		if _, err := fmt.Fprintf(w, "~ [cross-file move] %s:%d..%d -> %s:%d..%d (%.0f%% similar)\n",
			xm.OldPath, xm.OldStart+1, xm.OldEnd, xm.NewPath, xm.NewStart+1, xm.NewEnd, xm.Similarity*100); err != nil {
			return err
		}
	}
	for _, ent := range dr.Entries {
		switch ent.Kind {
		case FileRenamed:
			if _, err := fmt.Fprintf(w, "~ [renamed %.0f%%] %s -> %s\n", ent.Similarity*100, ent.OldPath, ent.NewPath); err != nil {
				return err
			}
			if ent.Diff != nil && ent.Diff.HasChanges() {
				if err := ent.Diff.FormatStructural(w, "a/"+ent.OldPath, "b/"+ent.NewPath, opts...); err != nil {
					return err
				}
			}
		case FileAdded:
			if ent.Diff == nil || !ent.Diff.HasChanges() {
				if _, err := fmt.Fprintf(w, "+ [new empty file] b/%s\n", ent.NewPath); err != nil {
					return err
				}
			} else {
				if err := ent.Diff.FormatStructural(w, "/dev/null", "b/"+ent.NewPath, opts...); err != nil {
					return err
				}
			}
		case FileDeleted:
			if ent.Diff == nil || !ent.Diff.HasChanges() {
				if _, err := fmt.Fprintf(w, "- [deleted empty file] a/%s\n", ent.OldPath); err != nil {
					return err
				}
			} else {
				if err := ent.Diff.FormatStructural(w, "a/"+ent.OldPath, "/dev/null", opts...); err != nil {
					return err
				}
			}
		case FileSymlinkChanged:
			if _, err := fmt.Fprintf(w, "~ [symlink] %s: %q -> %q\n", cmp.Or(ent.NewPath, ent.OldPath), ent.OldTarget, ent.NewTarget); err != nil {
				return err
			}
		case FileModeChanged:
			if _, err := fmt.Fprintf(w, "~ [mode] %s: %s -> %s\n", ent.NewPath, ent.OldMode, ent.NewMode); err != nil {
				return err
			}
		case FileModified:
			if err := ent.Diff.FormatStructural(w, "a/"+ent.OldPath, "b/"+ent.NewPath, opts...); err != nil {
				return err
			}
		}
	}
	return nil
}

func resolveDirRoot(root string) (string, error) {
	fi, err := os.Stat(root)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return root, nil
	}
	lfi, lerr := os.Lstat(root)
	if lerr == nil && (lfi.Mode()&os.ModeSymlink) != 0 {
		resolved, rerr := filepath.EvalSymlinks(root)
		if rerr == nil {
			return resolved, nil
		}
	}
	return root, nil
}

func walkTreeEntries(root string) (map[string]treeEntry, int64, error) {
	entries := make(map[string]treeEntry)
	var totalBytes int64
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" && path != root {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		key := filepath.ToSlash(rel)
		if (d.Type() & fs.ModeSymlink) != 0 {
			tgt, rerr := os.Readlink(path)
			if rerr != nil {
				return rerr
			}
			entries[key] = treeEntry{isSymlink: true, linkTarget: tgt}
			return nil
		}
		if d.Type().IsRegular() {
			var sz int64
			var isExec bool
			if info, ierr := d.Info(); ierr == nil {
				sz = info.Size()
				isExec = (info.Mode().Perm() & 0o111) != 0
			}
			totalBytes += sz
			entries[key] = treeEntry{size: sz, isExec: isExec}
		}
		return nil
	})
	return entries, totalBytes, err
}
