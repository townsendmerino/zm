// Package zm implements a zero-dependency, SIMD-accelerated, move- and structure-aware
// source diff, CRC-32C-verified patch, cross-file refactor analyzer, and conflict-free 3-way merge engine.
package zm

import (
	"bytes"
	"errors"
	"math"
	"math/bits"

	"github.com/townsendmerino/zm/internal/simd"
)

var (
	// ErrCorruptPatch indicates a truncated, malformed, or checksum-mismatched ZMP1 patch.
	ErrCorruptPatch = errors.New("zm: corrupt or mismatched patch")
	// ErrBaseMismatch indicates the base input CRC-32C or size does not match the ZMP1 patch header.
	ErrBaseMismatch = errors.New("zm: base input checksum mismatch")
	// ErrLimitExceeded indicates an input or patch exceeded WithMaxMemory.
	ErrLimitExceeded = errors.New("zm: memory limit exceeded")
)

// SIMDEnabled reports whether hardware SIMD (ARM64 NEON or AMD64 AVX2) is active.
func SIMDEnabled() bool {
	return simd.SIMDEnabled()
}

// IsBinary reports whether b contains an embedded NUL ('\x00') byte.
func IsBinary(b []byte) bool {
	return bytes.IndexByte(b, 0) >= 0
}

// isBinaryPairChanged reports whether oldBytes != newBytes and either slice contains '\x00',
// scanning shared prefix/suffix bytes at most once.
func isBinaryPairChanged(oldBytes, newBytes []byte) (changed, binary bool) {
	p := simd.CommonPrefixBytes(oldBytes, newBytes)
	if p == len(oldBytes) && len(oldBytes) == len(newBytes) {
		return false, false
	}
	s := simd.CommonSuffixBytes(oldBytes[p:], newBytes[p:])
	if IsBinary(oldBytes[p:len(oldBytes)-s]) || IsBinary(newBytes[p:len(newBytes)-s]) {
		return true, true
	}
	if IsBinary(oldBytes[:p]) || IsBinary(oldBytes[len(oldBytes)-s:]) {
		return true, true
	}
	return true, false
}

// isBinaryRelative reports whether other contains '\x00' given that base contains no '\x00'.
func isBinaryRelative(base, other []byte) bool {
	p := simd.CommonPrefixBytes(base, other)
	s := simd.CommonSuffixBytes(base[p:], other[p:])
	return IsBinary(other[p : len(other)-s])
}

const (
	lineLenMask   uint32 = 0x0FFFFFFF
	lineFlagShift        = 28
)

const (
	lineFlagBlank uint8 = 1 << iota
	lineFlagBoilerplate
	lineFlagTopDecl
	lineFlagUncomputed
)

// lineInfo is 16 bytes and pointer-free (GC noscan), packing 4 line descriptors per 64-byte cache line.
type lineInfo struct {
	hashExact   uint64
	start       uint32
	lenAndFlags uint32
}

// Doc holds the SIMD-indexed line table over an immutable byte slice.
type Doc struct {
	raw        []byte
	lines      []lineInfo
	bigOffsets []int // populated only when len(raw) > MaxUint32 or any single line >= 256 MiB
}

// NumLines returns the number of lines in d.
func (d *Doc) NumLines() int { return len(d.lines) }

// ByteLen returns the total byte length of d.
func (d *Doc) ByteLen() int {
	if d == nil {
		return 0
	}
	return len(d.raw)
}

func (d *Doc) lineBounds(i int) (start, end int) {
	if d.bigOffsets != nil {
		return d.bigOffsets[i], d.bigOffsets[i+1]
	}
	ln := d.lines[i]
	s := int(ln.start)
	return s, s + int(ln.lenAndFlags&lineLenMask)
}

func (d *Doc) lineStart(i int) int {
	if d.bigOffsets != nil {
		return d.bigOffsets[i]
	}
	return int(d.lines[i].start)
}

func (d *Doc) lineLen(i int) int {
	if d.bigOffsets != nil {
		return d.bigOffsets[i+1] - d.bigOffsets[i]
	}
	return int(d.lines[i].lenAndFlags & lineLenMask)
}

func (d *Doc) lineFlags(i int) uint8 {
	return uint8(d.lines[i].lenAndFlags >> lineFlagShift)
}

func (d *Doc) subDoc(lo, hi int) *Doc {
	if d.bigOffsets != nil {
		return &Doc{raw: d.raw, lines: d.lines[lo:hi], bigOffsets: d.bigOffsets[lo : hi+1]}
	}
	return &Doc{raw: d.raw, lines: d.lines[lo:hi]}
}

// LineBytes returns the exact raw slice (including trailing '\n' if present) for line i.
func (d *Doc) LineBytes(i int) []byte {
	if d.bigOffsets != nil {
		return d.raw[d.bigOffsets[i]:d.bigOffsets[i+1]]
	}
	ln := d.lines[i]
	s := int(ln.start)
	return d.raw[s : s+int(ln.lenAndFlags&lineLenMask)]
}

// LineTrimmed returns the trimmed content (without leading/trailing whitespace or newline) for line i.
func (d *Doc) LineTrimmed(i int) []byte {
	line := d.LineBytes(i)
	ts := 0
	n := len(line)
	for ts < n && (line[ts] == ' ' || line[ts] == '\t') {
		ts++
	}
	te := n
	for te > ts {
		c := line[te-1]
		if c == '\n' || c == '\r' || c == ' ' || c == '\t' {
			te--
		} else {
			break
		}
	}
	return line[ts:te]
}

// RangeBytes returns the contiguous raw slice covering lines [lo, hi).
func (d *Doc) RangeBytes(lo, hi int) []byte {
	if lo >= hi || lo >= len(d.lines) {
		return nil
	}
	if d.bigOffsets != nil {
		return d.raw[d.bigOffsets[lo]:d.bigOffsets[hi]]
	}
	s := int(d.lines[lo].start)
	last := d.lines[hi-1]
	e := int(last.start) + int(last.lenAndFlags&lineLenMask)
	return d.raw[s:e]
}

// ensureRangeMeta populates hashExact and structural flags for any lazy affix lines in [lo, hi).
func (d *Doc) ensureRangeMeta(lo, hi int) {
	if lo < 0 {
		lo = 0
	}
	if hi > len(d.lines) {
		hi = len(d.lines)
	}
	const uncompMask = uint32(lineFlagUncomputed) << lineFlagShift
	for i := lo; i < hi; i++ {
		lf := d.lines[i].lenAndFlags
		if (lf & uncompMask) == 0 {
			continue
		}
		line := d.LineBytes(i)
		flags := classifyLineFlags(line)
		d.lines[i].hashExact = simd.HashBytes64(line)
		d.lines[i].lenAndFlags = (lf & lineLenMask) | (uint32(flags) << lineFlagShift)
	}
}

func trimLineAndIndent(line []byte) (trim []byte, indent uint16) {
	ts := 0
	n := len(line)
	for ts < n {
		c := line[ts]
		if c == ' ' {
			if indent < 65530 {
				indent++
			}
			ts++
		} else if c == '\t' {
			if indent < 65530 {
				indent += 4
			}
			ts++
		} else {
			break
		}
	}
	te := n
	for te > ts {
		c := line[te-1]
		if c == '\n' || c == '\r' || c == ' ' || c == '\t' {
			te--
		} else {
			break
		}
	}
	return line[ts:te], indent
}

func classifyLineFlags(line []byte) uint8 {
	trim, indent := trimLineAndIndent(line)
	if len(trim) == 0 {
		return lineFlagBlank | lineFlagBoilerplate
	}
	var flags uint8
	if isBoilerplateTrim(trim) {
		flags |= lineFlagBoilerplate
	}
	if indent == 0 && isTopLevelDecl(trim) {
		flags |= lineFlagTopDecl
	}
	return flags
}

type docBuilder struct {
	raw        []byte
	lines      []lineInfo
	bigOffsets []int
}

func newDocBuilder(raw []byte, estLines int) docBuilder {
	var big []int
	if uint64(len(raw)) > math.MaxUint32 {
		big = make([]int, 1, estLines+1)
		big[0] = 0
	}
	return docBuilder{
		raw:        raw,
		lines:      make([]lineInfo, 0, estLines),
		bigOffsets: big,
	}
}

func (b *docBuilder) promoteToBig(curStart int) {
	if b.bigOffsets != nil {
		return
	}
	big := make([]int, len(b.lines)+1, cap(b.lines)+1)
	for idx, ln := range b.lines {
		big[idx] = int(ln.start)
	}
	big[len(b.lines)] = curStart
	b.bigOffsets = big
}

func (b *docBuilder) appendFull(start, end int) {
	line := b.raw[start:end]
	flags := classifyLineFlags(line)
	h := simd.HashBytes64(line)
	lineLen := end - start
	if b.bigOffsets == nil && lineLen >= int(lineLenMask) {
		b.promoteToBig(start)
	}
	if b.bigOffsets != nil {
		b.bigOffsets = append(b.bigOffsets, end)
		b.lines = append(b.lines, lineInfo{
			hashExact:   h,
			lenAndFlags: lineLenMask | (uint32(flags) << lineFlagShift),
		})
		return
	}
	b.lines = append(b.lines, lineInfo{
		hashExact:   h,
		start:       uint32(start),
		lenAndFlags: uint32(lineLen) | (uint32(flags) << lineFlagShift),
	})
}

func (b *docBuilder) appendUncomputed(start, end int) {
	lineLen := end - start
	if b.bigOffsets == nil && lineLen >= int(lineLenMask) {
		b.promoteToBig(start)
	}
	if b.bigOffsets != nil {
		b.bigOffsets = append(b.bigOffsets, end)
		b.lines = append(b.lines, lineInfo{
			lenAndFlags: lineLenMask | (uint32(lineFlagUncomputed) << lineFlagShift),
		})
		return
	}
	b.lines = append(b.lines, lineInfo{
		start:       uint32(start),
		lenAndFlags: uint32(lineLen) | (uint32(lineFlagUncomputed) << lineFlagShift),
	})
}

func (b *docBuilder) scanRange(lo, hi int, full bool, maxLines int) bool {
	if lo >= hi {
		return true
	}
	raw := b.raw
	lineStart := lo
	i := lo
	for i+64 <= hi {
		nls := simd.NewlineMask64((*[64]byte)(raw[i : i+64]))
		for nls != 0 {
			bit := bits.TrailingZeros64(nls)
			end := i + bit + 1
			if full {
				b.appendFull(lineStart, end)
			} else {
				b.appendUncomputed(lineStart, end)
			}
			lineStart = end
			nls &= nls - 1
		}
		if maxLines > 0 && len(b.lines) > maxLines {
			return false
		}
		i += 64
	}
	if i < hi {
		nls := simd.NewlineMaskTail(raw[i:hi])
		for nls != 0 {
			bit := bits.TrailingZeros64(nls)
			end := i + bit + 1
			if full {
				b.appendFull(lineStart, end)
			} else {
				b.appendUncomputed(lineStart, end)
			}
			lineStart = end
			nls &= nls - 1
		}
	}
	if lineStart < hi {
		if full {
			b.appendFull(lineStart, hi)
		} else {
			b.appendUncomputed(lineStart, hi)
		}
	}
	return maxLines <= 0 || len(b.lines) <= maxLines
}

func (b *docBuilder) finish() *Doc {
	return &Doc{raw: b.raw, lines: b.lines, bigOffsets: b.bigOffsets}
}

// ScanDoc indexes raw into a line and structural metadata table using 64-byte SIMD newline bitmasks.
func ScanDoc(raw []byte) *Doc {
	if len(raw) == 0 {
		return &Doc{raw: raw}
	}
	b := newDocBuilder(raw, max(16, len(raw)/36))
	b.scanRange(0, len(raw), true, 0)
	return b.finish()
}

func scanDocWithLimit(raw []byte, maxLines int) (*Doc, bool) {
	if len(raw) == 0 {
		return &Doc{raw: raw}, true
	}
	b := newDocBuilder(raw, min(max(16, len(raw)/36), max(16, maxLines+1)))
	if !b.scanRange(0, len(raw), true, maxLines) {
		return nil, false
	}
	return b.finish(), true
}

// computeAffixLineBounds finds exact complete-line byte boundaries shared at the start and end of a and b.
func computeAffixLineBounds(a, b []byte) (prefBytes, suffBytes int) {
	if len(a) == 0 || len(b) == 0 {
		return 0, 0
	}
	rawPref := simd.CommonPrefixBytes(a, b)
	if rawPref == len(a) && len(a) == len(b) {
		return len(a), 0
	}
	if rawPref > 0 {
		if nl := bytes.LastIndexByte(a[:rawPref], '\n'); nl >= 0 {
			prefBytes = nl + 1
		}
	}
	rawSuff := simd.CommonSuffixBytes(a[prefBytes:], b[prefBytes:])
	if rawSuff > 0 {
		aStart := len(a) - rawSuff
		bStart := len(b) - rawSuff
		aAligned := aStart == 0 || a[aStart-1] == '\n'
		bAligned := bStart == 0 || b[bStart-1] == '\n'
		if aAligned && bAligned {
			suffBytes = rawSuff
		} else if nl := bytes.IndexByte(a[aStart:], '\n'); nl >= 0 && nl+1 < rawSuff {
			suffBytes = rawSuff - (nl + 1)
		}
	}
	return prefBytes, suffBytes
}

// scanDocsAffix indexes oldBytes and newBytes in 3 zones: shared prefix and suffix scan newline offsets once
// with lineFlagUncomputed, while only the changed middle computes line hashes and structural flags.
func scanDocsAffix(oldBytes, newBytes []byte, maxTotalLines int) (oldDoc, newDoc *Doc, prefLines, suffLines int, ok bool) {
	if len(oldBytes) == 0 && len(newBytes) == 0 {
		return &Doc{raw: oldBytes}, &Doc{raw: newBytes}, 0, 0, true
	}
	if uint64(len(oldBytes)) >= uint64(lineLenMask) || uint64(len(newBytes)) >= uint64(lineLenMask) {
		od, ok1 := scanDocWithLimit(oldBytes, maxTotalLines)
		if !ok1 {
			return nil, nil, 0, 0, false
		}
		rem := 0
		if maxTotalLines > 0 {
			rem = max(1, maxTotalLines-od.NumLines())
			if od.NumLines() >= maxTotalLines {
				return nil, nil, 0, 0, false
			}
		}
		nd, ok2 := scanDocWithLimit(newBytes, rem)
		if !ok2 {
			return nil, nil, 0, 0, false
		}
		return od, nd, 0, 0, true
	}

	prefBytes, suffBytes := computeAffixLineBounds(oldBytes, newBytes)

	// Fast path: 100% byte-identical inputs.
	if prefBytes == len(oldBytes) && len(oldBytes) == len(newBytes) {
		perDocLim := 0
		if maxTotalLines > 0 {
			perDocLim = maxTotalLines / 2
			if perDocLim == 0 {
				return nil, nil, 0, 0, false
			}
		}
		ob := newDocBuilder(oldBytes, min(max(16, len(oldBytes)/36), max(16, perDocLim+1)))
		if !ob.scanRange(0, len(oldBytes), false, perDocLim) {
			return nil, nil, 0, 0, false
		}
		nLines := len(ob.lines)
		newLines := make([]lineInfo, nLines)
		copy(newLines, ob.lines)
		return ob.finish(), &Doc{raw: newBytes, lines: newLines}, nLines, 0, true
	}

	estOld := max(16, len(oldBytes)/36)
	estNew := max(16, len(newBytes)/36)
	if maxTotalLines > 0 {
		estOld = min(estOld, max(16, maxTotalLines+1))
		estNew = min(estNew, max(16, maxTotalLines+1))
	}
	ob := newDocBuilder(oldBytes, estOld)
	if prefBytes > 0 {
		if !ob.scanRange(0, prefBytes, false, maxTotalLines) {
			return nil, nil, 0, 0, false
		}
	}
	prefLines = len(ob.lines)

	oldMidEnd := len(oldBytes) - suffBytes
	if oldMidEnd > prefBytes {
		if !ob.scanRange(prefBytes, oldMidEnd, true, maxTotalLines) {
			return nil, nil, 0, 0, false
		}
	}
	oldSuffLineStart := len(ob.lines)
	if suffBytes > 0 {
		if !ob.scanRange(oldMidEnd, len(oldBytes), false, maxTotalLines) {
			return nil, nil, 0, 0, false
		}
	}
	suffLines = len(ob.lines) - oldSuffLineStart
	if maxTotalLines > 0 && len(ob.lines)+prefLines+suffLines > maxTotalLines {
		return nil, nil, 0, 0, false
	}

	nb := newDocBuilder(newBytes, max(estNew, prefLines+suffLines+4))
	if prefLines > 0 {
		nb.lines = append(nb.lines, ob.lines[:prefLines]...)
	}
	newMidEnd := len(newBytes) - suffBytes
	newLim := 0
	if maxTotalLines > 0 {
		newLim = maxTotalLines - len(ob.lines) - suffLines
		if newLim < prefLines || (newMidEnd > prefBytes && newLim <= prefLines) {
			return nil, nil, 0, 0, false
		}
	}
	if newMidEnd > prefBytes {
		if !nb.scanRange(prefBytes, newMidEnd, true, newLim) {
			return nil, nil, 0, 0, false
		}
	}
	if suffLines > 0 {
		delta := len(newBytes) - len(oldBytes)
		srcSuff := ob.lines[oldSuffLineStart:]
		for _, ln := range srcSuff {
			ln.start = uint32(int(ln.start) + delta)
			nb.lines = append(nb.lines, ln)
		}
	}
	if maxTotalLines > 0 && len(ob.lines)+len(nb.lines) > maxTotalLines {
		return nil, nil, 0, 0, false
	}
	return ob.finish(), nb.finish(), prefLines, suffLines, true
}

// scanDocFromBase builds a fully populated Doc for raw by sharing unchanged prefix and suffix lineInfos
// directly from an already-scanned non-binary baseDoc, checking only the changed middle for '\x00' binary bytes.
func scanDocFromBase(baseDoc *Doc, raw []byte, maxLines int) (doc *Doc, prefLines, suffLines int, isBin, ok bool) {
	if len(raw) == 0 {
		return &Doc{raw: raw}, 0, 0, false, true
	}
	if len(baseDoc.raw) == 0 || baseDoc.bigOffsets != nil || uint64(len(raw)) >= uint64(lineLenMask) {
		if IsBinary(raw) {
			return nil, 0, 0, true, true
		}
		d, ok1 := scanDocWithLimit(raw, maxLines)
		return d, 0, 0, false, ok1
	}

	prefBytes, suffBytes := computeAffixLineBounds(baseDoc.raw, raw)
	if IsBinary(raw[prefBytes : len(raw)-suffBytes]) {
		return nil, 0, 0, true, true
	}
	if prefBytes > 0 {
		if prefBytes == len(baseDoc.raw) {
			prefLines = len(baseDoc.lines)
		} else {
			prefLines = findLineByStart(baseDoc.lines, uint32(prefBytes))
		}
	}
	var suffIdx int
	if suffBytes > 0 {
		baseSuffStart := uint32(len(baseDoc.raw) - suffBytes)
		suffIdx = findLineByStart(baseDoc.lines[prefLines:], baseSuffStart) + prefLines
		suffLines = len(baseDoc.lines) - suffIdx
	}

	if maxLines > 0 && prefLines+suffLines > maxLines {
		return nil, 0, 0, false, false
	}
	midBytes := len(raw) - prefBytes - suffBytes
	estTotal := prefLines + suffLines + max(2, midBytes/36+2)
	if maxLines > 0 {
		estTotal = min(estTotal, max(16, maxLines+1))
	}
	b := newDocBuilder(raw, estTotal)
	if prefLines > 0 {
		b.lines = append(b.lines, baseDoc.lines[:prefLines]...)
	}
	midLim := 0
	if maxLines > 0 {
		midLim = maxLines - suffLines
		if midBytes > 0 && midLim <= prefLines {
			return nil, 0, 0, false, false
		}
	}
	if midBytes > 0 {
		if !b.scanRange(prefBytes, len(raw)-suffBytes, true, midLim) {
			return nil, 0, 0, false, false
		}
	}
	if suffLines > 0 {
		delta := len(raw) - len(baseDoc.raw)
		for _, ln := range baseDoc.lines[suffIdx:] {
			ln.start = uint32(int(ln.start) + delta)
			b.lines = append(b.lines, ln)
		}
	}
	if maxLines > 0 && len(b.lines) > maxLines {
		return nil, 0, 0, false, false
	}
	return b.finish(), prefLines, suffLines, false, true
}

func findLineByStart(lines []lineInfo, target uint32) int {
	lo, hi := 0, len(lines)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if lines[mid].start < target {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

func isBoilerplateTrim(t []byte) bool {
	n := len(t)
	if n == 0 || n > 10 {
		return false
	}
	if n <= 3 {
		switch string(t) {
		case "{", "}", "};", "},", ")", ");", "),", "]", "];", "],", "//", "#":
			return true
		}
		return false
	}
	switch string(t) {
	case "else {", "} else {", "return", "return nil", "return err", "break", "continue":
		return true
	}
	return false
}

var topDeclPrefixes = [][]byte{
	[]byte("func "),
	[]byte("type "),
	[]byte("const "),
	[]byte("var "),
	[]byte("fn "),
	[]byte("pub fn "),
	[]byte("pub async fn "),
	[]byte("pub struct "),
	[]byte("pub enum "),
	[]byte("pub(crate) fn "),
	[]byte("pub(crate) async fn "),
	[]byte("pub(crate) struct "),
	[]byte("pub(crate) enum "),
	[]byte("pub(super) fn "),
	[]byte("pub(super) async fn "),
	[]byte("struct "),
	[]byte("enum "),
	[]byte("impl "),
	[]byte("impl<"),
	[]byte("trait "),
	[]byte("def "),
	[]byte("async def "),
	[]byte("class "),
	[]byte("function "),
	[]byte("async function "),
	[]byte("export function "),
	[]byte("export async function "),
	[]byte("export class "),
	[]byte("export interface "),
	[]byte("export type "),
	[]byte("export const "),
	[]byte("interface "),
}

func isTopLevelDecl(trim []byte) bool {
	if len(trim) < 3 {
		return false
	}
	switch trim[0] {
	case 'f':
		return bytes.HasPrefix(trim, []byte("func ")) ||
			bytes.HasPrefix(trim, []byte("fn ")) ||
			bytes.HasPrefix(trim, []byte("function "))
	case 't':
		return bytes.HasPrefix(trim, []byte("type ")) ||
			bytes.HasPrefix(trim, []byte("trait "))
	case 'c':
		return bytes.HasPrefix(trim, []byte("const ")) ||
			bytes.HasPrefix(trim, []byte("class "))
	case 'v':
		return bytes.HasPrefix(trim, []byte("var "))
	case 'p':
		if bytes.HasPrefix(trim, []byte("pub ")) {
			rest := trim[4:]
			return bytes.HasPrefix(rest, []byte("fn ")) ||
				bytes.HasPrefix(rest, []byte("async fn ")) ||
				bytes.HasPrefix(rest, []byte("struct ")) ||
				bytes.HasPrefix(rest, []byte("enum "))
		}
		if bytes.HasPrefix(trim, []byte("pub(crate) ")) {
			rest := trim[11:]
			return bytes.HasPrefix(rest, []byte("fn ")) ||
				bytes.HasPrefix(rest, []byte("async fn ")) ||
				bytes.HasPrefix(rest, []byte("struct ")) ||
				bytes.HasPrefix(rest, []byte("enum "))
		}
		if bytes.HasPrefix(trim, []byte("pub(super) ")) {
			rest := trim[11:]
			return bytes.HasPrefix(rest, []byte("fn ")) ||
				bytes.HasPrefix(rest, []byte("async fn "))
		}
		return false
	case 's':
		return bytes.HasPrefix(trim, []byte("struct "))
	case 'e':
		if bytes.HasPrefix(trim, []byte("enum ")) {
			return true
		}
		if !bytes.HasPrefix(trim, []byte("export ")) {
			return false
		}
		rest := trim[7:]
		return bytes.HasPrefix(rest, []byte("function ")) ||
			bytes.HasPrefix(rest, []byte("async function ")) ||
			bytes.HasPrefix(rest, []byte("class ")) ||
			bytes.HasPrefix(rest, []byte("interface ")) ||
			bytes.HasPrefix(rest, []byte("type ")) ||
			bytes.HasPrefix(rest, []byte("const "))
	case 'i':
		return bytes.HasPrefix(trim, []byte("impl ")) ||
			bytes.HasPrefix(trim, []byte("impl<")) ||
			bytes.HasPrefix(trim, []byte("interface "))
	case 'd':
		return bytes.HasPrefix(trim, []byte("def "))
	case 'a':
		return bytes.HasPrefix(trim, []byte("async def ")) ||
			bytes.HasPrefix(trim, []byte("async function "))
	default:
		return false
	}
}

// TokenKind classifies a lexical sub-line token for intra-line token diffing and 3-way token merging.
type TokenKind uint8

const (
	TokenWS TokenKind = iota
	TokenWord
	TokenString
	TokenPunct
)

// Token represents a zero-allocation sub-slice of a source line.
type Token struct {
	Raw  []byte
	Hash uint64
	Kind TokenKind
}

var byteHashLUT = func() [256]uint64 {
	var lut [256]uint64
	var b [1]byte
	for i := range 256 {
		b[0] = byte(i)
		lut[i] = simd.HashBytes64Fixed(b[:])
	}
	return lut
}()

func hashFixedTokenBytes(b []byte) uint64 {
	if len(b) == 1 {
		return byteHashLUT[b[0]]
	}
	return simd.HashBytes64Fixed(b)
}

func isTwoCharOp(a, b byte) bool {
	if b == '=' {
		return a == '=' || a == '!' || a == '<' || a == '>' || a == ':' || a == '+' || a == '-' || a == '*' || a == '/'
	}
	if b == '>' {
		return a == '-' || a == '=' || a == '>'
	}
	return (a == '&' && b == '&') ||
		(a == '|' && b == '|') ||
		(a == '<' && b == '<') ||
		(a == ':' && b == ':') ||
		(a == '/' && (b == '/' || b == '*')) ||
		(a == '*' && b == '/')
}

// TokenizeLine splits a single line into lexical tokens (whitespace, words/numbers, string literals,
// multi-char operators, and punctuation), preserving 100% lossless concatenation (`join(tokens) == line`).
func TokenizeLine(line []byte, dst []Token) []Token {
	dst = dst[:0]
	i := 0
	n := len(line)
	for i < n {
		c := line[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			start := i
			i++
			for i < n && (line[i] == ' ' || line[i] == '\t' || line[i] == '\r' || line[i] == '\n') {
				i++
			}
			raw := line[start:i]
			dst = append(dst, Token{Raw: raw, Hash: hashFixedTokenBytes(raw), Kind: TokenWS})
			continue
		}
		if isWordByte(c) {
			start := i
			i++
			for i < n && isWordByte(line[i]) {
				i++
			}
			raw := line[start:i]
			dst = append(dst, Token{Raw: raw, Hash: hashFixedTokenBytes(raw), Kind: TokenWord})
			continue
		}
		if c == '"' || c == '\'' || c == '`' {
			quote := c
			start := i
			i++
			for i < n {
				if quote != '`' && line[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if line[i] == quote {
					i++
					break
				}
				if line[i] == '\n' {
					break
				}
				i++
			}
			raw := line[start:i]
			dst = append(dst, Token{Raw: raw, Hash: simd.HashBytes64Fixed(raw), Kind: TokenString})
			continue
		}
		if i+1 < n && isTwoCharOp(c, line[i+1]) {
			raw := line[i : i+2]
			dst = append(dst, Token{Raw: raw, Hash: simd.HashBytes64Fixed(raw), Kind: TokenPunct})
			i += 2
			continue
		}
		raw := line[i : i+1]
		dst = append(dst, Token{Raw: raw, Hash: byteHashLUT[c], Kind: TokenPunct})
		i++
	}
	return dst
}

// appendLineNonWSTokenHashes appends lexical non-whitespace token hashes for line directly into dst
// without allocating Token structs or hashing whitespace runs.
func appendLineNonWSTokenHashes(line []byte, dst []uint64) []uint64 {
	i := 0
	n := len(line)
	for i < n {
		c := line[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			for i < n && (line[i] == ' ' || line[i] == '\t' || line[i] == '\r' || line[i] == '\n') {
				i++
			}
			continue
		}
		if isWordByte(c) {
			start := i
			i++
			for i < n && isWordByte(line[i]) {
				i++
			}
			dst = append(dst, hashFixedTokenBytes(line[start:i]))
			continue
		}
		if c == '"' || c == '\'' || c == '`' {
			quote := c
			start := i
			i++
			for i < n {
				if quote != '`' && line[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if line[i] == quote {
					i++
					break
				}
				if line[i] == '\n' {
					break
				}
				i++
			}
			dst = append(dst, simd.HashBytes64Fixed(line[start:i]))
			continue
		}
		if i+1 < n && isTwoCharOp(c, line[i+1]) {
			dst = append(dst, simd.HashBytes64Fixed(line[i:i+2]))
			i += 2
			continue
		}
		dst = append(dst, byteHashLUT[c])
		i++
	}
	return dst
}

func isWordByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c >= 0x80
}
