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
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"github.com/townsendmerino/zm/internal/simd"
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
	res := diffBytesForPatch(oldBytes, newBytes, &cfg)
	if res.Err != nil {
		return nil, res.Err
	}

	var moveByNewStart map[int]*MovedBlock
	if len(res.Moves) > 0 {
		moveByNewStart = make(map[int]*MovedBlock, len(res.Moves))
		for i := range res.Moves {
			mv := &res.Moves[i]
			moveByNewStart[mv.NewStart] = mv
		}
	}

	type patchOp struct {
		off    int
		len    int
		isCopy bool
	}
	ops := make([]patchOp, 0, len(res.Spans)+len(res.Moves)*2+2)
	totalLitBytes := 0

	appendCopy := func(off, length int) {
		if length <= 0 {
			return
		}
		if len(ops) > 0 && ops[len(ops)-1].isCopy && ops[len(ops)-1].off+ops[len(ops)-1].len == off {
			ops[len(ops)-1].len += length
			return
		}
		ops = append(ops, patchOp{off: off, len: length, isCopy: true})
	}
	appendLit := func(off, length int) {
		if length <= 0 {
			return
		}
		totalLitBytes += length
		if len(ops) > 0 && !ops[len(ops)-1].isCopy && ops[len(ops)-1].off+ops[len(ops)-1].len == off {
			ops[len(ops)-1].len += length
			return
		}
		ops = append(ops, patchOp{off: off, len: length, isCopy: false})
	}

	for _, sp := range res.Spans {
		switch sp.Kind {
		case OpEqual:
			rawEq := res.OldDoc.RangeBytes(sp.OldStart, sp.OldEnd)
			if len(rawEq) > 0 {
				appendCopy(res.OldDoc.lineStart(sp.OldStart), len(rawEq))
			}
		case OpDelete:
			// Omitted in target
		case OpInsert:
			ln := sp.NewStart
			for ln < sp.NewEnd {
				if mv, ok := moveByNewStart[ln]; ok && mv.NewEnd <= sp.NewEnd {
					for _, isp := range mv.InnerSpans {
						switch isp.Kind {
						case OpEqual:
							oLo := mv.OldStart + isp.OldStart
							oHi := mv.OldStart + isp.OldEnd
							sub := res.OldDoc.RangeBytes(oLo, oHi)
							if len(sub) > 0 {
								appendCopy(res.OldDoc.lineStart(oLo), len(sub))
							}
						case OpInsert:
							nLo := mv.NewStart + isp.NewStart
							nHi := mv.NewStart + isp.NewEnd
							sub := res.NewDoc.RangeBytes(nLo, nHi)
							if len(sub) > 0 {
								appendLit(res.NewDoc.lineStart(nLo), len(sub))
							}
						}
					}
					ln = mv.NewEnd
					continue
				}
				line := res.NewDoc.LineBytes(ln)
				appendLit(res.NewDoc.lineStart(ln), len(line))
				ln++
			}
		}
	}

	buf := make([]byte, 0, 42+len(ops)*21+totalLitBytes)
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
			buf = binary.AppendUvarint(buf, uint64(op.len))
			buf = append(buf, newBytes[op.off:op.off+op.len]...)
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
	if cfg.maxMemory > 0 && (uint64(newLen) > uint64(cfg.maxMemory) || uint64(len(oldBytes))+uint64(len(patch)) > uint64(cfg.maxMemory)-uint64(newLen)) {
		return nil, ErrLimitExceeded
	}
	if numOps > uint64(len(patch)-pos)/3 || (numOps == 0 && newLen > 0) || numOps > newLen+1 {
		return nil, ErrCorruptPatch
	}

	// Pass 1: Zero-allocation op-header bounds validation before allocating newLen bytes.
	scanPos := pos
	var sumLen uint64
	oldSize := uint64(len(oldBytes))
	for range numOps {
		if scanPos >= len(patch) {
			return nil, ErrCorruptPatch
		}
		op := patch[scanPos]
		scanPos++
		switch op {
		case zmpOpCopy:
			off, n1 := binary.Uvarint(patch[scanPos:])
			if n1 <= 0 {
				return nil, ErrCorruptPatch
			}
			scanPos += n1
			length, n2 := binary.Uvarint(patch[scanPos:])
			if n2 <= 0 {
				return nil, ErrCorruptPatch
			}
			scanPos += n2
			if off > oldSize || length > oldSize-off || length > newLen-sumLen {
				return nil, ErrCorruptPatch
			}
			sumLen += length
		case zmpOpLiteral:
			length, n1 := binary.Uvarint(patch[scanPos:])
			if n1 <= 0 {
				return nil, ErrCorruptPatch
			}
			scanPos += n1
			if length > uint64(len(patch)-scanPos) || length > newLen-sumLen {
				return nil, ErrCorruptPatch
			}
			scanPos += int(length)
			sumLen += length
		default:
			return nil, ErrCorruptPatch
		}
	}
	if scanPos != len(patch) || sumLen != newLen {
		return nil, ErrCorruptPatch
	}

	// Pass 2: Exact single-allocation reconstruction with L1-hot incremental CRC-32C verification.
	out := make([]byte, int(newLen))
	outPos := 0
	var runningCRC uint32
	for range numOps {
		op := patch[pos]
		pos++
		switch op {
		case zmpOpCopy:
			off, n1 := binary.Uvarint(patch[pos:])
			pos += n1
			length, n2 := binary.Uvarint(patch[pos:])
			pos += n2
			src := oldBytes[int(off):int(off+length)]
			copy(out[outPos:], src)
			outPos += len(src)
			runningCRC = crc32.Update(runningCRC, crc32cTable, src)
		case zmpOpLiteral:
			length, n1 := binary.Uvarint(patch[pos:])
			pos += n1
			src := patch[pos : pos+int(length)]
			pos += int(length)
			copy(out[outPos:], src)
			outPos += len(src)
			runningCRC = crc32.Update(runningCRC, crc32cTable, src)
		}
	}

	if runningCRC != wantNewCRC {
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

// DiffStats summarizes added, deleted, and moved line counts for a DiffResult.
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

// HasChanges reports in O(1) whether OldDoc and NewDoc differ.
func (r *DiffResult) HasChanges() bool {
	if r == nil {
		return false
	}
	if r.IsBinary {
		var ob, nb []byte
		if r.OldDoc != nil {
			ob = r.OldDoc.raw
		}
		if r.NewDoc != nil {
			nb = r.NewDoc.raw
		}
		return !bytes.Equal(ob, nb)
	}
	for _, sp := range r.Spans {
		if sp.Kind != OpEqual {
			return true
		}
	}
	return false
}

const streamFlushThreshold = 24 << 10

type streamWriter struct {
	w   io.Writer
	buf []byte
	err error
}

var streamBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 32<<10)
		return &b
	},
}

func acquireStreamWriter(w io.Writer) (*streamWriter, *[]byte) {
	bp := streamBufPool.Get().(*[]byte)
	return &streamWriter{w: w, buf: (*bp)[:0]}, bp
}

func releaseStreamWriter(sw *streamWriter, bp *[]byte) error {
	err := sw.flush()
	if cap(sw.buf) <= 128<<10 {
		*bp = sw.buf[:0]
		streamBufPool.Put(bp)
	}
	return err
}

func (sw *streamWriter) flush() error {
	if sw.err != nil {
		return sw.err
	}
	if len(sw.buf) > 0 {
		_, sw.err = sw.w.Write(sw.buf)
		sw.buf = sw.buf[:0]
	}
	return sw.err
}

func (sw *streamWriter) maybeFlush() {
	if len(sw.buf) >= streamFlushThreshold && sw.err == nil {
		_, sw.err = sw.w.Write(sw.buf)
		sw.buf = sw.buf[:0]
	}
}

func (sw *streamWriter) writeStr(s string) {
	if sw.err != nil || len(s) == 0 {
		return
	}
	sw.buf = append(sw.buf, s...)
}

func (sw *streamWriter) writeBytes(b []byte) {
	if sw.err != nil || len(b) == 0 {
		return
	}
	if len(sw.buf)+len(b) > cap(sw.buf) {
		if len(sw.buf) > 0 {
			if _, sw.err = sw.w.Write(sw.buf); sw.err != nil {
				return
			}
			sw.buf = sw.buf[:0]
		}
		if len(b) >= cap(sw.buf) {
			_, sw.err = sw.w.Write(b)
			return
		}
	}
	sw.buf = append(sw.buf, b...)
}

func (sw *streamWriter) writeByte(c byte) {
	if sw.err != nil {
		return
	}
	sw.buf = append(sw.buf, c)
}

func (sw *streamWriter) writeInt(v int) {
	if sw.err != nil {
		return
	}
	sw.buf = strconv.AppendInt(sw.buf, int64(v), 10)
}

func trimRightCRLF(line []byte) []byte {
	end := len(line)
	for end > 0 && (line[end-1] == '\n' || line[end-1] == '\r') {
		end--
	}
	return line[:end]
}

func sanitizeStructuralLabel(s string) string {
	clean := true
	for _, r := range s {
		if unicode.IsControl(r) {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if !unicode.IsControl(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func docHasMixedOrDistinctEOL(a, b *Doc) bool {
	hasCRLF, hasBareLF := false, false
	for _, d := range []*Doc{a, b} {
		if d == nil {
			continue
		}
		for i := range d.NumLines() {
			ln := d.LineBytes(i)
			if len(ln) > 0 && ln[len(ln)-1] == '\n' {
				if len(ln) >= 2 && ln[len(ln)-2] == '\r' {
					hasCRLF = true
				} else {
					hasBareLF = true
				}
				if hasCRLF && hasBareLF {
					return true
				}
			}
		}
	}
	return false
}

func (sw *streamWriter) writeFormattedLine(color, prefix string, line []byte, reset string) {
	sw.writeStr(color)
	sw.writeStr(prefix)
	sw.writeBytes(trimRightCRLF(line))
	sw.writeStr(reset)
	sw.writeByte('\n')
	sw.maybeFlush()
}

func (sw *streamWriter) writeStructuralChangeLine(color, prefix string, line []byte, reset string, showCRLF bool) {
	hasNL := len(line) > 0 && line[len(line)-1] == '\n'
	hasCR := (hasNL && len(line) >= 2 && line[len(line)-2] == '\r') || (!hasNL && len(line) > 0 && line[len(line)-1] == '\r')
	sw.writeStr(color)
	sw.writeStr(prefix)
	sw.writeBytes(trimRightCRLF(line))
	if hasCR && (showCRLF || !hasNL) {
		sw.writeStr(`\r`)
	}
	sw.writeStr(reset)
	sw.writeByte('\n')
	if !hasNL {
		sw.writeStr("\\ No newline at end of file\n")
	}
	sw.maybeFlush()
}

func (sw *streamWriter) writeUnifiedLine(sign byte, line []byte) {
	sw.writeByte(sign)
	hasNL := len(line) > 0 && line[len(line)-1] == '\n'
	sw.writeBytes(line)
	if !hasNL {
		sw.writeStr("\n\\ No newline at end of file\n")
	}
	sw.maybeFlush()
}

// FormatStructural writes a compact move- and token-aware diff where moved blocks are summarized
// once with only their inner edits.
func (r *DiffResult) FormatStructural(w io.Writer, oldName, newName string, opts ...Option) error {
	if !r.HasChanges() {
		return nil
	}
	cfg := defaultDiffConfig(opts)
	sw, bp := acquireStreamWriter(w)

	cBold, cRed, cGreen, cCyan, cMag, cRst := "", "", "", "", "", ""
	if cfg.color {
		cBold, cRed, cGreen, cCyan, cMag, cRst = ansiBold, ansiRed, ansiGreen, ansiCyan, ansiMagenta, ansiReset
	}

	if r.IsBinary {
		var oldLen, newLen int
		if r.OldDoc != nil {
			oldLen = len(r.OldDoc.raw)
		}
		if r.NewDoc != nil {
			newLen = len(r.NewDoc.raw)
		}
		sw.writeStr(cBold)
		sw.writeStr("binary files ")
		sw.writeStr(sanitizeStructuralLabel(oldName))
		sw.writeStr(" and ")
		sw.writeStr(sanitizeStructuralLabel(newName))
		sw.writeStr(" differ (")
		sw.writeInt(oldLen)
		sw.writeStr(" B -> ")
		sw.writeInt(newLen)
		sw.writeStr(" B)")
		sw.writeStr(cRst)
		sw.writeByte('\n')
		return releaseStreamWriter(sw, bp)
	}

	showCRLF := docHasMixedOrDistinctEOL(r.OldDoc, r.NewDoc)

	st := r.Stats()
	sw.writeStr(cBold)
	sw.writeStr("--- ")
	sw.writeStr(sanitizeStructuralLabel(oldName))
	sw.writeStr(cRst)
	sw.writeByte('\n')
	sw.writeStr(cBold)
	sw.writeStr("+++ ")
	sw.writeStr(sanitizeStructuralLabel(newName))
	sw.writeStr(cRst)
	sw.writeByte('\n')

	sw.writeStr(cCyan)
	sw.writeStr("@@ summary: +")
	sw.writeInt(st.LinesAdded)
	sw.writeStr(" -")
	sw.writeInt(st.LinesDeleted)
	sw.writeStr(" ~")
	sw.writeInt(st.LinesMoved)
	sw.writeStr(" moved lines (")
	sw.writeInt(st.MoveBlocks)
	sw.writeStr(" moved blocks) @@")
	sw.writeStr(cRst)
	sw.writeByte('\n')
	sw.maybeFlush()

	moveByID := make([]*MovedBlock, len(r.Moves)+1)
	for i := range r.Moves {
		mv := &r.Moves[i]
		if mv.ID >= 0 && mv.ID < len(moveByID) {
			moveByID[mv.ID] = mv
		}
		sw.writeStr(cMag)
		sw.writeStr("~ [move #")
		sw.writeInt(mv.ID)
		sw.writeStr("] lines ")
		sw.writeInt(mv.OldStart + 1)
		sw.writeStr("..")
		sw.writeInt(mv.OldEnd)
		sw.writeStr(" -> ")
		sw.writeInt(mv.NewStart + 1)
		sw.writeStr("..")
		sw.writeInt(mv.NewEnd)
		sw.writeStr(" (")
		sw.writeInt(mv.NewEnd - mv.NewStart)
		sw.writeStr(" lines, ")
		if mv.Exact {
			sw.writeStr("exact")
		} else if mv.TrimExact {
			sw.writeStr("re-indented")
		} else {
			sw.writeStr("edited, ")
			sw.buf = strconv.AppendFloat(sw.buf, mv.Similarity*100, 'f', 0, 64)
			sw.writeStr("% similar")
		}
		sw.writeByte(')')
		sw.writeStr(cRst)
		sw.writeByte('\n')
		sw.maybeFlush()

		if !mv.Exact && !mv.TrimExact {
			for _, isp := range mv.InnerSpans {
				switch isp.Kind {
				case OpDelete:
					for k := isp.OldStart; k < isp.OldEnd; k++ {
						sw.writeStructuralChangeLine(cRed, "  - ", r.OldDoc.LineBytes(mv.OldStart+k), cRst, showCRLF)
					}
				case OpInsert:
					for k := isp.NewStart; k < isp.NewEnd; k++ {
						sw.writeStructuralChangeLine(cGreen, "  + ", r.NewDoc.LineBytes(mv.NewStart+k), cRst, showCRLF)
					}
				}
			}
		}
	}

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
			sw.writeStr(cCyan)
			sw.writeStr("@@ -")
			sw.writeInt(sp.OldStart + 1)
			sw.writeByte(',')
			sw.writeInt(sp.OldEnd - sp.OldStart)
			sw.writeStr(" +")
			sw.writeInt(sp.NewStart + 1)
			sw.writeStr(",0 @@")
			sw.writeStr(cRst)
			sw.writeByte('\n')

			if idx > 0 && r.Spans[idx-1].Kind == OpEqual && cfg.contextLn > 0 {
				eq := r.Spans[idx-1]
				cStart := max(eq.OldStart, eq.OldEnd-cfg.contextLn)
				for ln := cStart; ln < eq.OldEnd; ln++ {
					sw.writeFormattedLine("", " ", r.OldDoc.LineBytes(ln), "")
				}
			}
			for ln := sp.OldStart; ln < sp.OldEnd; ln++ {
				if mid := r.DelMoveByLn[ln]; mid > 0 {
					mv := moveByID[mid]
					sw.writeStr(cMag)
					sw.writeStr("~ [moved -> #")
					sw.writeInt(mid)
					sw.writeStr(" lines ")
					sw.writeInt(mv.NewStart + 1)
					sw.writeStr("..")
					sw.writeInt(mv.NewEnd)
					sw.writeByte(']')
					sw.writeStr(cRst)
					sw.writeByte('\n')
					sw.maybeFlush()
					ln = mv.OldEnd - 1
					continue
				}
				sw.writeStructuralChangeLine(cRed, "-", r.OldDoc.LineBytes(ln), cRst, showCRLF)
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
			sw.writeStr(cCyan)
			sw.writeStr("@@ -")
			sw.writeInt(sp.OldStart + 1)
			sw.writeStr(",0 +")
			sw.writeInt(sp.NewStart + 1)
			sw.writeByte(',')
			sw.writeInt(sp.NewEnd - sp.NewStart)
			sw.writeStr(" @@")
			sw.writeStr(cRst)
			sw.writeByte('\n')

			for ln := sp.NewStart; ln < sp.NewEnd; ln++ {
				if mid := r.InsMoveByLn[ln]; mid > 0 {
					mv := moveByID[mid]
					sw.writeStr(cMag)
					sw.writeStr("~ [moved <- #")
					sw.writeInt(mid)
					sw.writeStr(" lines ")
					sw.writeInt(mv.OldStart + 1)
					sw.writeStr("..")
					sw.writeInt(mv.OldEnd)
					sw.writeByte(']')
					sw.writeStr(cRst)
					sw.writeByte('\n')
					sw.maybeFlush()
					ln = mv.NewEnd - 1
					continue
				}
				sw.writeStructuralChangeLine(cGreen, "+", r.NewDoc.LineBytes(ln), cRst, showCRLF)
			}
			if idx+1 < len(r.Spans) && r.Spans[idx+1].Kind == OpEqual && cfg.contextLn > 0 {
				eq := r.Spans[idx+1]
				cEnd := min(eq.NewEnd, eq.NewStart+cfg.contextLn)
				for ln := eq.NewStart; ln < cEnd; ln++ {
					sw.writeFormattedLine("", " ", r.NewDoc.LineBytes(ln), "")
				}
			}
		}
	}

	return releaseStreamWriter(sw, bp)
}

// FormatUnified writes standard POSIX/GNU `diff -u` unified hunks compatible with `patch -p0`/`git apply`.
func (r *DiffResult) FormatUnified(w io.Writer, oldName, newName string, opts ...Option) error {
	if !r.HasChanges() {
		return nil
	}
	if r.IsBinary {
		_, err := fmt.Fprintf(w, "Binary files %s and %s differ\n", formatGitHeaderPath(oldName), formatGitHeaderPath(newName))
		return err
	}
	cfg := defaultDiffConfig(opts)
	ctx := cfg.contextLn

	type hunkGroup struct {
		firstSpan int
		lastSpan  int
	}
	var stackGroups [32]hunkGroup
	groups := stackGroups[:0]
	for i, sp := range r.Spans {
		if sp.Kind == OpEqual {
			continue
		}
		if len(groups) == 0 {
			groups = append(groups, hunkGroup{firstSpan: i, lastSpan: i})
			continue
		}
		prev := &groups[len(groups)-1]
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

	sw, bp := acquireStreamWriter(w)
	sw.writeStr("--- ")
	sw.writeStr(formatGitHeaderPath(oldName))
	sw.writeStr("\n+++ ")
	sw.writeStr(formatGitHeaderPath(newName))
	sw.writeByte('\n')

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
		sw.writeStr("@@ -")
		sw.writeInt(oldDisp)
		sw.writeByte(',')
		sw.writeInt(oldCount)
		sw.writeStr(" +")
		sw.writeInt(newDisp)
		sw.writeByte(',')
		sw.writeInt(newCount)
		sw.writeStr(" @@\n")
		sw.maybeFlush()

		for ln := oldLo; ln < fSp.OldStart; ln++ {
			sw.writeUnifiedLine(' ', r.OldDoc.LineBytes(ln))
		}
		for sIdx := g.firstSpan; sIdx <= g.lastSpan; sIdx++ {
			sp := r.Spans[sIdx]
			switch sp.Kind {
			case OpEqual:
				for ln := sp.OldStart; ln < sp.OldEnd; ln++ {
					sw.writeUnifiedLine(' ', r.OldDoc.LineBytes(ln))
				}
			case OpDelete:
				for ln := sp.OldStart; ln < sp.OldEnd; ln++ {
					sw.writeUnifiedLine('-', r.OldDoc.LineBytes(ln))
				}
			case OpInsert:
				for ln := sp.NewStart; ln < sp.NewEnd; ln++ {
					sw.writeUnifiedLine('+', r.NewDoc.LineBytes(ln))
				}
			}
		}
		for ln := lSp.OldEnd; ln < oldHi; ln++ {
			sw.writeUnifiedLine(' ', r.OldDoc.LineBytes(ln))
		}
	}

	return releaseStreamWriter(sw, bp)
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
	OldMode    string
	NewMode    string
	OldTarget  string
	NewTarget  string
	Similarity float64
	IsBinary   bool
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

const dirStreamChunkSize = 64 << 10

var dirChunkPool = sync.Pool{
	New: func() any {
		return new([2][dirStreamChunkSize]byte)
	},
}

func readRegularFileExact(path string, sizeHint int64) ([]byte, error) {
	return readRegularFileBounded(path, sizeHint, 0)
}

func readRemainingBounded(r io.Reader, firstByte byte, maxExtra int64, enforceLimit bool) ([]byte, error) {
	if !enforceLimit {
		rest, err := io.ReadAll(r)
		if err != nil {
			return nil, err
		}
		out := make([]byte, 1+len(rest))
		out[0] = firstByte
		copy(out[1:], rest)
		return out, nil
	}
	if maxExtra < 1 {
		return nil, ErrLimitExceeded
	}
	rest, err := io.ReadAll(io.LimitReader(r, maxExtra))
	if err != nil {
		return nil, err
	}
	if int64(len(rest))+1 > maxExtra {
		return nil, ErrLimitExceeded
	}
	out := make([]byte, 1+len(rest))
	out[0] = firstByte
	copy(out[1:], rest)
	return out, nil
}

func readRegularFileBounded(path string, sizeHint, maxBytes int64) ([]byte, error) {
	return readRegularFileWithLimit(path, sizeHint, maxBytes, maxBytes > 0)
}

func readRegularFileWithLimit(path string, sizeHint, maxBytes int64, enforce bool) ([]byte, error) {
	if enforce && (maxBytes < 0 || sizeHint > maxBytes) {
		return nil, ErrLimitExceeded
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	if sizeHint <= 0 {
		var probe [1]byte
		n, rerr := f.Read(probe[:])
		if n == 0 && (rerr == io.EOF || rerr == nil) {
			return []byte{}, nil
		}
		if rerr != nil && rerr != io.EOF {
			return nil, rerr
		}
		return readRemainingBounded(f, probe[0], maxBytes, enforce)
	}

	if uint64(sizeHint) > uint64(int(^uint(0)>>1)) {
		return nil, ErrLimitExceeded
	}
	buf := make([]byte, int(sizeHint))
	n, err := io.ReadFull(f, buf)
	if err == io.ErrUnexpectedEOF || err == io.EOF {
		return buf[:n], nil
	}
	if err != nil {
		return nil, err
	}
	var extra [1]byte
	if en, _ := f.Read(extra[:]); en > 0 {
		tail, terr := readRemainingBounded(f, extra[0], maxBytes-sizeHint, enforce)
		if terr != nil {
			return nil, terr
		}
		buf = append(buf, tail...)
	}
	return buf, nil
}

// compareOrLoadLargePair compares same-size files > 64 KiB in 64 KiB chunks with 0 heap allocations
// when identical, materializing full buffers only on the first differing chunk.
func compareOrLoadLargePair(oldPath, newPath string, sz int64, chunks *[2][dirStreamChunkSize]byte) (ob, nb []byte, equal bool, err error) {
	return compareOrLoadLargePairBounded(oldPath, newPath, sz, 0, chunks)
}

func compareOrLoadLargePairBounded(oldPath, newPath string, sz, maxBytes int64, chunks *[2][dirStreamChunkSize]byte) (ob, nb []byte, equal bool, err error) {
	enforce := maxBytes > 0
	if maxBytes < 0 {
		return nil, nil, false, ErrLimitExceeded
	}
	if uint64(sz) > uint64(int(^uint(0)>>1)) || (enforce && sz*2 > maxBytes) {
		return nil, nil, false, ErrLimitExceeded
	}
	fOld, err := os.Open(oldPath)
	if err != nil {
		return nil, nil, false, err
	}
	defer fOld.Close()

	fNew, err := os.Open(newPath)
	if err != nil {
		return nil, nil, false, err
	}
	defer fNew.Close()

	var matched int64
	for {
		n1, e1 := io.ReadFull(fOld, chunks[0][:])
		n2, e2 := io.ReadFull(fNew, chunks[1][:])
		if n1 == n2 && bytes.Equal(chunks[0][:n1], chunks[1][:n2]) {
			matched += int64(n1)
			if enforce && matched*2 > maxBytes {
				return nil, nil, false, ErrLimitExceeded
			}
			if (e1 == io.EOF || e1 == io.ErrUnexpectedEOF) && (e2 == io.EOF || e2 == io.ErrUnexpectedEOF) {
				return nil, nil, true, nil
			}
			if e1 != nil && e1 != io.EOF && e1 != io.ErrUnexpectedEOF {
				return nil, nil, false, e1
			}
			if e2 != nil && e2 != io.EOF && e2 != io.ErrUnexpectedEOF {
				return nil, nil, false, e2
			}
			continue
		}
		if e1 != nil && e1 != io.EOF && e1 != io.ErrUnexpectedEOF {
			return nil, nil, false, e1
		}
		if e2 != nil && e2 != io.EOF && e2 != io.ErrUnexpectedEOF {
			return nil, nil, false, e2
		}

		// Mismatch found at `matched`: materialize both files cleanly, guarding against concurrent shrink/grow and 32-bit overflow.
		if uint64(matched)+uint64(max(n1, n2)) > uint64(int(^uint(0)>>1)) {
			return nil, nil, false, ErrLimitExceeded
		}
		end1 := int(matched) + n1
		end2 := int(matched) + n2
		alloc1 := max(int(sz), end1)
		alloc2 := max(int(sz), end2)
		if enforce && (int64(alloc1) > maxBytes || int64(alloc2) > maxBytes-int64(alloc1)) {
			return nil, nil, false, ErrLimitExceeded
		}
		ob = make([]byte, alloc1)
		nb = make([]byte, alloc2)
		var nr1, nr2 int
		if matched > 0 {
			var rerr error
			nr1, rerr = fOld.ReadAt(ob[:int(matched)], 0)
			if rerr != nil && rerr != io.EOF {
				return nil, nil, false, rerr
			}
			nr2, rerr = fNew.ReadAt(nb[:int(matched)], 0)
			if rerr != nil && rerr != io.EOF {
				return nil, nil, false, rerr
			}
		}
		if matched > 0 && nr1 < int(matched) {
			ob = ob[:nr1]
		} else {
			copy(ob[int(matched):end1], chunks[0][:n1])
			if end1 < len(ob) {
				rn, rerr := io.ReadFull(fOld, ob[end1:])
				if rerr != nil && rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
					return nil, nil, false, rerr
				}
				ob = ob[:end1+rn]
				if len(ob) == alloc1 && rerr == nil {
					var extra [1]byte
					if en, _ := fOld.Read(extra[:]); en > 0 {
						tail, terr := readRemainingBounded(fOld, extra[0], maxBytes-int64(len(ob)), enforce)
						if terr != nil {
							return nil, nil, false, terr
						}
						ob = append(ob, tail...)
					}
				}
			} else if n1 == dirStreamChunkSize && e1 == nil {
				var extra [1]byte
				if en, _ := fOld.Read(extra[:]); en > 0 {
					tail, terr := readRemainingBounded(fOld, extra[0], maxBytes-int64(len(ob)), enforce)
					if terr != nil {
						return nil, nil, false, terr
					}
					ob = append(ob, tail...)
				}
			}
		}

		remForNew := int64(0)
		if enforce {
			remForNew = maxBytes - int64(len(ob))
			if remForNew < int64(end2) {
				return nil, nil, false, ErrLimitExceeded
			}
		}
		if matched > 0 && nr2 < int(matched) {
			nb = nb[:nr2]
		} else {
			copy(nb[int(matched):end2], chunks[1][:n2])
			if end2 < len(nb) {
				rn, rerr := io.ReadFull(fNew, nb[end2:])
				if rerr != nil && rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
					return nil, nil, false, rerr
				}
				nb = nb[:end2+rn]
				if len(nb) == alloc2 && rerr == nil {
					var extra [1]byte
					if en, _ := fNew.Read(extra[:]); en > 0 {
						tail, terr := readRemainingBounded(fNew, extra[0], remForNew-int64(len(nb)), enforce)
						if terr != nil {
							return nil, nil, false, terr
						}
						nb = append(nb, tail...)
					}
				}
			} else if n2 == dirStreamChunkSize && e2 == nil {
				var extra [1]byte
				if en, _ := fNew.Read(extra[:]); en > 0 {
					tail, terr := readRemainingBounded(fNew, extra[0], remForNew-int64(len(nb)), enforce)
					if terr != nil {
						return nil, nil, false, terr
					}
					nb = append(nb, tail...)
				}
			}
		}
		return ob, nb, false, nil
	}
}

func buildSingleFileSubCands(doc *Doc, wholeCand *blockCandidate, wholeValid bool, arena *moveArena) []blockCandidate {
	if doc.NumLines() == 0 {
		return nil
	}
	var stackSubs [32][3]int
	subs := splitStructuralSubBlocks(doc, 0, doc.NumLines(), 0, stackSubs[:0])
	if len(subs) == 0 {
		return nil
	}
	if len(subs) == 1 && wholeValid {
		c := *wholeCand
		c.start = subs[0][0]
		c.end = subs[0][1]
		c.anchorOld = subs[0][2]
		return []blockCandidate{c}
	}
	out := make([]blockCandidate, 0, len(subs))
	for _, sub := range subs {
		if c, ok := buildCandidate(doc, sub[0], sub[1], sub[2], arena); ok {
			out = append(out, c)
		}
	}
	return out
}

// DiffDir compares two directory trees in parallel, following root symlinks and detecting file renames,
// empty-file additions/deletions, symlink retargets, AND cross-file moved code blocks.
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

	var (
		oldEntries, newEntries     map[string]treeEntry
		totalOldSize, totalNewSize int64
		walkErrOld, walkErrNew     error
		walkWg                     sync.WaitGroup
	)
	walkWg.Add(2)
	go func() {
		defer walkWg.Done()
		oldEntries, totalOldSize, walkErrOld = walkTreeEntries(oldRoot)
	}()
	go func() {
		defer walkWg.Done()
		newEntries, totalNewSize, walkErrNew = walkTreeEntries(newRoot)
	}()
	walkWg.Wait()
	if walkErrOld != nil || walkErrNew != nil {
		return nil, cmp.Or(walkErrOld, walkErrNew)
	}
	if cfg.maxMemory > 0 && (totalOldSize > cfg.maxMemory || totalNewSize > cfg.maxMemory-totalOldSize) {
		return nil, ErrLimitExceeded
	}
	var memUsed atomic.Int64
	chargeMem := func(n int64) bool {
		if cfg.maxMemory <= 0 || n <= 0 {
			return true
		}
		for {
			cur := memUsed.Load()
			if n > cfg.maxMemory-cur {
				return false
			}
			if memUsed.CompareAndSwap(cur, cur+n) {
				return true
			}
		}
	}
	remMemLimit := func() (int64, bool) {
		if cfg.maxMemory <= 0 {
			return 0, true
		}
		rem := cfg.maxMemory - memUsed.Load()
		if rem <= 0 {
			return -1, false
		}
		return rem, true
	}

	res := &DirDiffResult{}
	var deferredSymlinkAdds []FileDiffEntry
	var commonPaths, deletedPaths, addedPaths []string

	sortedAll := make([]string, 0, max(len(oldEntries), len(newEntries))+len(newEntries)/2)
	for p := range oldEntries {
		sortedAll = append(sortedAll, p)
	}
	for p := range newEntries {
		if _, dup := oldEntries[p]; !dup {
			sortedAll = append(sortedAll, p)
		}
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

	workers := max(1, cfg.workers)
	workerCfg := cfg
	workerCfg.keepUnpaired = cfg.detectMoves

	// 1. Diff common regular files across a fixed W-worker atomic pool:
	modEntries := make([]*FileDiffEntry, len(commonPaths))
	if len(commonPaths) > 0 {
		wCnt := min(workers, len(commonPaths))
		var nextIdx atomic.Int64
		var hasErr atomic.Bool
		var firstErr error
		var errMu sync.Mutex
		recordErr := func(e error) {
			errMu.Lock()
			if firstErr == nil {
				firstErr = e
				hasErr.Store(true)
			}
			errMu.Unlock()
		}

		var wg sync.WaitGroup
		wg.Add(wCnt)
		for range wCnt {
			go func() {
				defer wg.Done()
				var st histogramState
				chunks := dirChunkPool.Get().(*[2][dirStreamChunkSize]byte)
				defer dirChunkPool.Put(chunks)

				for !hasErr.Load() {
					i := int(nextIdx.Add(1) - 1)
					if i >= len(commonPaths) {
						return
					}
					p := commonPaths[i]
					oe := oldEntries[p]
					ne := newEntries[p]
					oMode := gitFileMode(oe.isExec)
					nMode := gitFileMode(ne.isExec)

					if oe.size == 0 && ne.size == 0 {
						if oMode != nMode {
							modEntries[i] = &FileDiffEntry{
								Kind:    FileModeChanged,
								OldPath: p,
								NewPath: p,
								OldMode: oMode,
								NewMode: nMode,
							}
						}
						continue
					}

					oldFull := filepath.Join(oldRoot, p)
					newFull := filepath.Join(newRoot, p)
					var ob, nb []byte
					remBytes, okRem := remMemLimit()
					if !okRem {
						recordErr(ErrLimitExceeded)
						return
					}
					if oe.size == ne.size && oe.size > dirStreamChunkSize {
						var eq bool
						var cerr error
						ob, nb, eq, cerr = compareOrLoadLargePairBounded(oldFull, newFull, oe.size, remBytes, chunks)
						if cerr != nil {
							recordErr(cerr)
							return
						}
						if eq {
							if oMode != nMode {
								modEntries[i] = &FileDiffEntry{
									Kind:    FileModeChanged,
									OldPath: p,
									NewPath: p,
									OldMode: oMode,
									NewMode: nMode,
								}
							}
							continue
						}
					} else {
						enforce := workerCfg.maxMemory > 0
						var err1, err2 error
						ob, err1 = readRegularFileWithLimit(oldFull, oe.size, remBytes, enforce)
						if err1 != nil {
							recordErr(err1)
							return
						}
						rem2 := remBytes - int64(len(ob))
						nb, err2 = readRegularFileWithLimit(newFull, ne.size, rem2, enforce)
						if err2 != nil {
							recordErr(err2)
							return
						}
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
							continue
						}
					}

					totalBytes := int64(len(ob)) + int64(len(nb))
					if !chargeMem(totalBytes) {
						recordErr(ErrLimitExceeded)
						return
					}
					maxLines := 0
					if workerCfg.maxMemory > 0 {
						remAfter := workerCfg.maxMemory - memUsed.Load()
						lines := remAfter / 16
						if lines <= 0 && totalBytes > 0 {
							recordErr(ErrLimitExceeded)
							return
						}
						if uint64(lines) <= uint64(math.MaxInt) {
							maxLines = int(lines)
						}
					}
					if _, isBin := isBinaryPairChanged(ob, nb); isBin {
						modEntries[i] = &FileDiffEntry{
							Kind:     FileModified,
							OldPath:  p,
							NewPath:  p,
							OldMode:  oMode,
							NewMode:  nMode,
							IsBinary: true,
							Diff: &DiffResult{
								OldDoc:     &Doc{raw: ob},
								NewDoc:     &Doc{raw: nb},
								IsBinary:   true,
								candsBuilt: true,
							},
						}
						continue
					}
					oldDoc, newDoc, prefLines, suffLines, ok := scanDocsAffix(ob, nb, maxLines)
					if !ok || !chargeMem(int64(oldDoc.NumLines()+newDoc.NumLines())*16) {
						recordErr(ErrLimitExceeded)
						return
					}
					dr := diffAffixScannedDocs(oldDoc, newDoc, prefLines, suffLines, &workerCfg, &st)
					if dr.Err != nil {
						recordErr(dr.Err)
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
				}
			}()
		}
		wg.Wait()
		if firstErr != nil {
			return nil, firstErr
		}
	}

	for _, e := range modEntries {
		if e != nil {
			res.Entries = append(res.Entries, *e)
		}
	}

	// 2. Parallel indexing of deletedPaths and addedPaths across W workers:
	type indexedSingleFile struct {
		doc      *Doc
		rawHash  uint64
		cand     blockCandidate
		valid    bool
		isBinary bool
		subCands []blockCandidate
	}
	delFiles := make([]indexedSingleFile, len(deletedPaths))
	addFiles := make([]indexedSingleFile, len(addedPaths))
	totalSingle := len(deletedPaths) + len(addedPaths)
	if totalSingle > 0 {
		wCnt := min(workers, totalSingle)
		var nextSingle atomic.Int64
		var hasErr atomic.Bool
		var firstErr error
		var errMu sync.Mutex

		var wg sync.WaitGroup
		wg.Add(wCnt)
		for range wCnt {
			go func() {
				defer wg.Done()
				var arena moveArena
				for !hasErr.Load() {
					idx := int(nextSingle.Add(1) - 1)
					if idx >= totalSingle {
						return
					}
					isDel := idx < len(deletedPaths)
					var root, p string
					var sz int64
					var slot *indexedSingleFile
					if isDel {
						p = deletedPaths[idx]
						root = oldRoot
						sz = oldEntries[p].size
						slot = &delFiles[idx]
					} else {
						ai := idx - len(deletedPaths)
						p = addedPaths[ai]
						root = newRoot
						sz = newEntries[p].size
						slot = &addFiles[ai]
					}
					enforceSingle := cfg.maxMemory > 0
					remSingle := int64(0)
					if enforceSingle {
						remSingle = cfg.maxMemory - memUsed.Load()
					}
					b, rerr := readRegularFileWithLimit(filepath.Join(root, p), sz, remSingle, enforceSingle)
					if rerr == nil && !chargeMem(int64(len(b))) {
						rerr = ErrLimitExceeded
					}
					if rerr != nil {
						errMu.Lock()
						if firstErr == nil {
							firstErr = rerr
							hasErr.Store(true)
						}
						errMu.Unlock()
						return
					}
					if IsBinary(b) {
						slot.doc = &Doc{raw: b}
						slot.isBinary = true
						if len(b) > 0 {
							slot.rawHash = simd.HashBytes64(b)
						}
						continue
					}
					maxLinesSingle := 0
					if cfg.maxMemory > 0 && len(b) > 0 {
						remLines := (cfg.maxMemory - memUsed.Load()) / 16
						if remLines <= 0 {
							errMu.Lock()
							if firstErr == nil {
								firstErr = ErrLimitExceeded
								hasErr.Store(true)
							}
							errMu.Unlock()
							return
						}
						if uint64(remLines) <= uint64(math.MaxInt) {
							maxLinesSingle = int(remLines)
						}
					}
					doc, okDoc := scanDocWithLimit(b, maxLinesSingle)
					if !okDoc || !chargeMem(int64(doc.NumLines())*16) {
						errMu.Lock()
						if firstErr == nil {
							firstErr = ErrLimitExceeded
							hasErr.Store(true)
						}
						errMu.Unlock()
						return
					}
					slot.doc = doc
					if len(b) > 0 {
						slot.rawHash = simd.HashBytes64(b)
						if c, ok := buildCandidate(doc, 0, doc.NumLines(), 0, &arena); ok {
							slot.cand = c
							slot.valid = true
						}
						if cfg.detectMoves {
							slot.subCands = buildSingleFileSubCands(doc, &slot.cand, slot.valid, &arena)
						}
					}
				}
			}()
		}
		wg.Wait()
		if firstErr != nil {
			return nil, firstErr
		}
	}

	// Pair non-empty whole-file renames: exact (sim == 1.0) first, then global (sim DESC, di ASC, ai ASC) fuzzy matching:
	usedDelFile := make([]bool, len(deletedPaths))
	usedAddFile := make([]bool, len(addedPaths))
	if len(deletedPaths) > 0 && len(addedPaths) > 0 {
		pairedAI := make([]int, len(deletedPaths))
		pairedSim := make([]float64, len(deletedPaths))
		for i := range pairedAI {
			pairedAI[i] = -1
		}

		addByRawHash := make(map[uint64][]int, len(addedPaths))
		for ai := range addedPaths {
			if len(addFiles[ai].doc.raw) > 0 {
				h := addFiles[ai].rawHash
				addByRawHash[h] = append(addByRawHash[h], ai)
			}
		}

		// Pass 1: exact byte-identical whole-file renames (works for both text and binary files).
		for di := range deletedPaths {
			df := &delFiles[di]
			if len(df.doc.raw) == 0 {
				continue
			}
			for _, ai := range addByRawHash[df.rawHash] {
				if !usedAddFile[ai] && bytes.Equal(df.doc.raw, addFiles[ai].doc.raw) {
					usedDelFile[di] = true
					usedAddFile[ai] = true
					pairedAI[di] = ai
					pairedSim[di] = 1.0
					break
				}
			}
		}

		// Pass 2: collect all fuzzy candidates across remaining non-binary valid files and sort globally.
		type renameCand struct {
			di  int
			ai  int
			sim float64
		}
		var fuzzyCands []renameCand

		if int64(len(deletedPaths))*int64(len(addedPaths)) >= 64 && minRequiredMinHashHits(cfg.minMoveSim) >= 1 {
			renameLSH := newMinHashLSHIndex(len(addedPaths), func(ai int) *blockCandidate {
				if usedAddFile[ai] || !addFiles[ai].valid || len(addFiles[ai].doc.raw) == 0 {
					return nil
				}
				return &addFiles[ai].cand
			})
			for di := range deletedPaths {
				if usedDelFile[di] {
					continue
				}
				df := &delFiles[di]
				if !df.valid || len(df.doc.raw) == 0 {
					continue
				}
				dc := &df.cand
				dc.ensureSig()
				renameLSH.curGen++
				gen := renameLSH.curGen
				renameLSH.touched = renameLSH.touched[:0]

				th := (dc.trimHash ^ (dc.trimHash >> 32) ^ (uint64(dc.nonBlank) * 0x9e3779b97f4a7c15)) & renameLSH.trimMask
				for nPos := renameLSH.trimHeads[th] - 1; nPos >= 0; nPos = renameLSH.trimNodes[nPos].next {
					ii := renameLSH.trimNodes[nPos].ii
					if renameLSH.hitGen[ii] != gen {
						renameLSH.hitGen[ii] = gen
						renameLSH.touched = append(renameLSH.touched, ii)
					}
				}
				for s := range minHashSlots {
					v := dc.sig[s]
					lh := ((v ^ (v >> 30)) + uint64(s)*0x9e3779b97f4a7c15) & renameLSH.lshMask
					for nPos := renameLSH.lshHeads[lh] - 1; nPos >= 0; nPos = renameLSH.lshNodes[nPos].next {
						nd := renameLSH.lshNodes[nPos]
						if nd.slot != uint8(s) || nd.val != v {
							continue
						}
						ii := nd.ii
						if renameLSH.hitGen[ii] != gen {
							renameLSH.hitGen[ii] = gen
							renameLSH.touched = append(renameLSH.touched, ii)
						}
					}
				}
				for _, ii32 := range renameLSH.touched {
					ai := int(ii32)
					if usedAddFile[ai] || !addFiles[ai].valid {
						continue
					}
					ac := &addFiles[ai].cand
					if !diceCardinalityPossible(len(dc.shingles), len(ac.shingles), cfg.minMoveSim) {
						continue
					}
					if sim := diceSimilarity(dc.shingles, ac.shingles); sim >= cfg.minMoveSim {
						fuzzyCands = append(fuzzyCands, renameCand{di: di, ai: ai, sim: sim})
					}
				}
			}
		} else {
			for di := range deletedPaths {
				if usedDelFile[di] {
					continue
				}
				df := &delFiles[di]
				if !df.valid || len(df.doc.raw) == 0 {
					continue
				}
				for ai := range addedPaths {
					if usedAddFile[ai] || len(addFiles[ai].doc.raw) == 0 || !addFiles[ai].valid {
						continue
					}
					if !diceCardinalityPossible(len(df.cand.shingles), len(addFiles[ai].cand.shingles), cfg.minMoveSim) {
						continue
					}
					if sim := diceSimilarity(df.cand.shingles, addFiles[ai].cand.shingles); sim >= cfg.minMoveSim {
						fuzzyCands = append(fuzzyCands, renameCand{di: di, ai: ai, sim: sim})
					}
				}
			}
		}

		if len(fuzzyCands) > 0 {
			slices.SortFunc(fuzzyCands, func(a, b renameCand) int {
				if c := cmp.Compare(b.sim, a.sim); c != 0 {
					return c
				}
				if c := cmp.Compare(a.di, b.di); c != 0 {
					return c
				}
				return cmp.Compare(a.ai, b.ai)
			})
			for _, fc := range fuzzyCands {
				if usedDelFile[fc.di] || usedAddFile[fc.ai] {
					continue
				}
				usedDelFile[fc.di] = true
				usedAddFile[fc.ai] = true
				pairedAI[fc.di] = fc.ai
				pairedSim[fc.di] = fc.sim
			}
		}

		var renameSt histogramState
		for di := range deletedPaths {
			bestAI := pairedAI[di]
			if bestAI < 0 {
				continue
			}
			df := &delFiles[di]
			af := &addFiles[bestAI]
			isBin := df.isBinary || af.isBinary
			var dr *DiffResult
			if isBin {
				dr = &DiffResult{
					OldDoc:     df.doc,
					NewDoc:     af.doc,
					IsBinary:   true,
					candsBuilt: true,
				}
			} else {
				dr = diffAffixScannedDocs(df.doc, af.doc, 0, 0, &workerCfg, &renameSt)
			}
			res.Entries = append(res.Entries, FileDiffEntry{
				Kind:       FileRenamed,
				OldPath:    deletedPaths[di],
				NewPath:    addedPaths[bestAI],
				OldMode:    gitFileMode(oldEntries[deletedPaths[di]].isExec),
				NewMode:    gitFileMode(newEntries[addedPaths[bestAI]].isExec),
				Similarity: pairedSim[di],
				IsBinary:   isBin,
				Diff:       dr,
			})
		}
	}

	for di, p := range deletedPaths {
		if !usedDelFile[di] {
			df := &delFiles[di]
			if df.isBinary {
				res.Entries = append(res.Entries, FileDiffEntry{
					Kind:     FileDeleted,
					OldPath:  p,
					OldMode:  gitFileMode(oldEntries[p].isExec),
					IsBinary: true,
					Diff: &DiffResult{
						OldDoc:     df.doc,
						NewDoc:     &Doc{},
						IsBinary:   true,
						candsBuilt: true,
					},
				})
				continue
			}
			doc := df.doc
			var spans []LineSpan
			if doc.NumLines() > 0 {
				spans = []LineSpan{{Kind: OpDelete, OldStart: 0, OldEnd: doc.NumLines(), NewStart: 0, NewEnd: 0}}
			}
			res.Entries = append(res.Entries, FileDiffEntry{
				Kind:    FileDeleted,
				OldPath: p,
				OldMode: gitFileMode(oldEntries[p].isExec),
				Diff: &DiffResult{
					OldDoc:       doc,
					NewDoc:       &Doc{},
					Spans:        spans,
					unmatchedDel: df.subCands,
					candsBuilt:   true,
				},
			})
		}
	}
	for ai, p := range addedPaths {
		if !usedAddFile[ai] {
			af := &addFiles[ai]
			if af.isBinary {
				res.Entries = append(res.Entries, FileDiffEntry{
					Kind:     FileAdded,
					NewPath:  p,
					NewMode:  gitFileMode(newEntries[p].isExec),
					IsBinary: true,
					Diff: &DiffResult{
						OldDoc:     &Doc{},
						NewDoc:     af.doc,
						IsBinary:   true,
						candsBuilt: true,
					},
				})
				continue
			}
			doc := af.doc
			var spans []LineSpan
			if doc.NumLines() > 0 {
				spans = []LineSpan{{Kind: OpInsert, OldStart: 0, OldEnd: 0, NewStart: 0, NewEnd: doc.NumLines()}}
			}
			res.Entries = append(res.Entries, FileDiffEntry{
				Kind:    FileAdded,
				NewPath: p,
				NewMode: gitFileMode(newEntries[p].isExec),
				Diff: &DiffResult{
					OldDoc:       &Doc{},
					NewDoc:       doc,
					Spans:        spans,
					unmatchedIns: af.subCands,
					candsBuilt:   true,
				},
			})
		}
	}
	res.Entries = append(res.Entries, deferredSymlinkAdds...)

	// 3. Cross-File Moved Function/Block Detection reusing already-built unmatched candidates:
	if cfg.detectMoves {
		type xfCand struct {
			path string
			cand blockCandidate
		}
		var xDels, xIns []xfCand
		var fallbackArena moveArena
		for i := range res.Entries {
			ent := &res.Entries[i]
			if ent.Diff == nil {
				continue
			}
			if ent.Diff.candsBuilt {
				if ent.OldPath != "" {
					for _, c := range ent.Diff.unmatchedDel {
						xDels = append(xDels, xfCand{path: ent.OldPath, cand: c})
					}
				}
				if ent.NewPath != "" {
					for _, c := range ent.Diff.unmatchedIns {
						xIns = append(xIns, xfCand{path: ent.NewPath, cand: c})
					}
				}
				continue
			}
			var subBuf [32][3]int
			for _, sp := range ent.Diff.Spans {
				if sp.Kind == OpDelete && ent.OldPath != "" {
					for _, sub := range splitStructuralSubBlocks(ent.Diff.OldDoc, sp.OldStart, sp.OldEnd, sp.OldStart, subBuf[:0]) {
						if ent.Diff.DelMoveByLn[sub[0]] > 0 {
							continue
						}
						if c, ok := buildCandidate(ent.Diff.OldDoc, sub[0], sub[1], sub[2], &fallbackArena); ok {
							xDels = append(xDels, xfCand{path: ent.OldPath, cand: c})
						}
					}
				} else if sp.Kind == OpInsert && ent.NewPath != "" {
					for _, sub := range splitStructuralSubBlocks(ent.Diff.NewDoc, sp.NewStart, sp.NewEnd, sp.OldStart, subBuf[:0]) {
						if ent.Diff.InsMoveByLn[sub[0]] > 0 {
							continue
						}
						if c, ok := buildCandidate(ent.Diff.NewDoc, sub[0], sub[1], sub[2], &fallbackArena); ok {
							xIns = append(xIns, xfCand{path: ent.NewPath, cand: c})
						}
					}
				}
			}
		}

		if len(xDels) > 0 && len(xIns) > 0 {
			type xPair struct {
				d, i int
				sim  float64
			}
			var xPairs []xPair
			minHits := minRequiredMinHashHits(cfg.minMoveSim)

			if int64(len(xDels))*int64(len(xIns)) >= 64 && minHits >= 1 {
				idx := newMinHashLSHIndex(len(xIns), func(ii int) *blockCandidate { return &xIns[ii].cand })
				for di := range xDels {
					dc := &xDels[di].cand
					idx.curGen++
					gen := idx.curGen
					idx.touched = idx.touched[:0]

					th := (dc.trimHash ^ (dc.trimHash >> 32) ^ (uint64(dc.nonBlank) * 0x9e3779b97f4a7c15)) & idx.trimMask
					for nPos := idx.trimHeads[th] - 1; nPos >= 0; nPos = idx.trimNodes[nPos].next {
						nd := idx.trimNodes[nPos]
						if nd.trimHash != dc.trimHash || int(nd.nonBlank) != dc.nonBlank {
							continue
						}
						ii := int(nd.ii)
						if xDels[di].path == xIns[ii].path {
							continue
						}
						ic := &xIns[ii].cand
						if checkTrimmedBlockEqual(dc.doc, dc.start, dc.end, ic.doc, ic.start, ic.end) {
							xPairs = append(xPairs, xPair{d: di, i: ii, sim: 1.0})
							idx.exactGen[ii] = gen
						}
					}

					dc.ensureSig()
					for s := range minHashSlots {
						v := dc.sig[s]
						lh := ((v ^ (v >> 30)) + uint64(s)*0x9e3779b97f4a7c15) & idx.lshMask
						for nPos := idx.lshHeads[lh] - 1; nPos >= 0; nPos = idx.lshNodes[nPos].next {
							nd := idx.lshNodes[nPos]
							if nd.slot != uint8(s) || nd.val != v {
								continue
							}
							ii := nd.ii
							if idx.hitGen[ii] != gen {
								idx.hitGen[ii] = gen
								idx.hitCount[ii] = 1
								idx.touched = append(idx.touched, ii)
							} else {
								idx.hitCount[ii]++
							}
						}
					}

					for _, ii32 := range idx.touched {
						ii := int(ii32)
						if idx.exactGen[ii] == gen || int(idx.hitCount[ii]) < minHits {
							continue
						}
						if xDels[di].path == xIns[ii].path {
							continue
						}
						ic := &xIns[ii].cand
						if !diceCardinalityPossible(len(dc.shingles), len(ic.shingles), cfg.minMoveSim) {
							continue
						}
						if sim := diceSimilarity(dc.shingles, ic.shingles); sim >= cfg.minMoveSim {
							xPairs = append(xPairs, xPair{d: di, i: ii, sim: sim})
						}
					}
				}
			} else {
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
						if !diceCardinalityPossible(len(dc.shingles), len(ic.shingles), cfg.minMoveSim) {
							continue
						}
						dc.ensureSig()
						ic.ensureSig()
						if minHashEstimate(&dc.sig, &ic.sig)+0.25 < diceToJaccardThreshold(cfg.minMoveSim) {
							continue
						}
						if sim := diceSimilarity(dc.shingles, ic.shingles); sim >= cfg.minMoveSim {
							xPairs = append(xPairs, xPair{d: di, i: ii, sim: sim})
						}
					}
				}
			}

			slices.SortFunc(xPairs, func(a, b xPair) int {
				if c := cmp.Compare(b.sim, a.sim); c != 0 {
					return c
				}
				if c := cmp.Compare(a.d, b.d); c != 0 {
					return c
				}
				return cmp.Compare(a.i, b.i)
			})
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
	}
	return res, nil
}

func formatGitHeaderPath(p string) string {
	if p == "/dev/null" || p == "" {
		return p
	}
	rawName := p
	if strings.HasPrefix(p, "a/") || strings.HasPrefix(p, "b/") {
		rawName = p[2:]
	}
	needsQuote := p[0] == ' ' || p[len(p)-1] == ' ' ||
		(len(rawName) > 0 && (rawName[0] == ' ' || rawName[len(rawName)-1] == ' '))
	for i := 0; !needsQuote && i < len(p); i++ {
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
				if _, err := fmt.Fprintf(w, "diff --git %s %s\nindex 0000000..0000000 120000\n--- %s\n+++ %s\n@@ -1 +1 @@\n-%s\n\\ No newline at end of file\n+%s\n\\ No newline at end of file\n",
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
	entries := make(map[string]treeEntry, 64)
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
			if sz > 0 {
				if totalBytes > math.MaxInt64-sz {
					totalBytes = math.MaxInt64
				} else {
					totalBytes += sz
				}
			}
			entries[key] = treeEntry{size: sz, isExec: isExec}
		}
		return nil
	})
	return entries, totalBytes, err
}
