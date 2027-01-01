package zm

import (
	"bytes"
	"cmp"
	"fmt"
	"math/bits"
	"slices"

	"github.com/townsendmerino/zm/internal/simd"
)

// MergeLabels customizes Git conflict marker headers when conflicts occur.
type MergeLabels struct {
	Base   string
	Ours   string
	Theirs string
}

// MergeResult contains the merged output bytes and conflict/refactor resolution telemetry.
type MergeResult struct {
	Merged           []byte
	HasConflicts     bool
	Conflicts        int
	MovesTransported int
	TokensMerged     int
	IsBinary         bool
	Err              error
}

// Merge3 performs a move- and structure-aware 3-way merge of ours and theirs relative to base.
func Merge3(base, ours, theirs []byte, opts ...Option) *MergeResult {
	return Merge3Labeled(base, ours, theirs, MergeLabels{Base: "base", Ours: "ours", Theirs: "theirs"}, opts...)
}

// Merge3Labeled is like Merge3 with custom Git conflict marker labels (for `git merge` custom drivers).
func Merge3Labeled(base, ours, theirs []byte, labels MergeLabels, opts ...Option) *MergeResult {
	if labels.Ours == "" {
		labels.Ours = "ours"
	}
	if labels.Theirs == "" {
		labels.Theirs = "theirs"
	}
	cfg := defaultDiffConfig(opts)
	totalBytes := int64(len(base)) + int64(len(ours)) + int64(len(theirs))
	maxLines, exceeded := computeLineBudget(totalBytes, cfg.maxMemory)
	if exceeded {
		return &MergeResult{Err: ErrLimitExceeded}
	}
	eol := detectDominantEOL(base, ours, theirs)
	return merge3Core(base, ours, theirs, labels, eol, &cfg, cfg.detectMoves, maxLines)
}

func detectDominantEOL(base, ours, theirs []byte) string {
	for _, b := range [][]byte{base, ours, theirs} {
		nl := bytes.IndexByte(b, '\n')
		if nl > 0 && b[nl-1] == '\r' {
			return "\r\n"
		}
		if nl >= 0 {
			return "\n"
		}
	}
	return "\n"
}

type hunkSplice struct {
	newLo   int
	newHi   int
	repl    []byte
	preConf int
}

// baseEdit represents a single maximal changed region replacing baseDoc lines [baseLo, baseHi) with repl.
type baseEdit struct {
	baseLo    int
	baseHi    int
	newLo     int
	newHi     int
	doc       *Doc
	repl      []byte
	splices   []hunkSplice
	preConf   int
	replDirty bool
	wasMoved  bool
}

func (e *baseEdit) addSplice(sp hunkSplice) {
	e.splices = append(e.splices, sp)
	e.preConf += sp.preConf
	e.replDirty = true
	e.wasMoved = true
}

func (e *baseEdit) materializeRepl() {
	if !e.replDirty {
		return
	}
	e.replDirty = false
	if len(e.splices) == 0 {
		return
	}
	if len(e.splices) > 1 {
		slices.SortFunc(e.splices, func(a, b hunkSplice) int {
			if c := cmp.Compare(a.newLo, b.newLo); c != 0 {
				return c
			}
			return cmp.Compare(a.newHi, b.newHi)
		})
	}
	estCap := len(e.doc.RangeBytes(e.newLo, e.newHi))
	for _, s := range e.splices {
		estCap += len(s.repl) - len(e.doc.RangeBytes(s.newLo, s.newHi))
	}
	if estCap < 0 {
		estCap = 0
	}
	out := make([]byte, 0, estCap)
	cur := e.newLo
	for _, s := range e.splices {
		if s.newLo > cur {
			out = append(out, e.doc.RangeBytes(cur, s.newLo)...)
		}
		out = append(out, s.repl...)
		if s.newHi > cur {
			cur = s.newHi
		}
	}
	if cur < e.newHi {
		out = append(out, e.doc.RangeBytes(cur, e.newHi)...)
	}
	e.repl = out
}

func merge3Core(base, ours, theirs []byte, labels MergeLabels, eol string, cfg *diffConfig, allowMoveTransport bool, maxTotalLines int) *MergeResult {
	if bytes.Equal(ours, theirs) {
		return &MergeResult{Merged: bytes.Clone(ours)}
	}
	if bytes.Equal(base, ours) {
		return &MergeResult{Merged: bytes.Clone(theirs)}
	}
	if bytes.Equal(base, theirs) {
		return &MergeResult{Merged: bytes.Clone(ours)}
	}
	if IsBinary(base) {
		return &MergeResult{
			Merged:       bytes.Clone(ours),
			HasConflicts: true,
			Conflicts:    1,
			IsBinary:     true,
		}
	}

	baseDoc, ok := scanDocWithLimit(base, maxTotalLines)
	if !ok {
		return &MergeResult{Err: ErrLimitExceeded}
	}
	rem1 := 0
	if maxTotalLines > 0 {
		rem1 = maxTotalLines - baseDoc.NumLines()
		if rem1 <= 0 && len(ours) > 0 {
			return &MergeResult{Err: ErrLimitExceeded}
		}
	}
	oursDoc, prefO, suffO, binO, ok := scanDocFromBase(baseDoc, ours, rem1)
	if binO {
		return &MergeResult{
			Merged:       bytes.Clone(ours),
			HasConflicts: true,
			Conflicts:    1,
			IsBinary:     true,
		}
	}
	if !ok {
		return &MergeResult{Err: ErrLimitExceeded}
	}
	rem2 := 0
	if maxTotalLines > 0 {
		rem2 = rem1 - oursDoc.NumLines()
		if rem2 <= 0 && len(theirs) > 0 {
			return &MergeResult{Err: ErrLimitExceeded}
		}
	}
	theirsDoc, prefT, suffT, binT, ok := scanDocFromBase(baseDoc, theirs, rem2)
	if binT {
		return &MergeResult{
			Merged:       bytes.Clone(ours),
			HasConflicts: true,
			Conflicts:    1,
			IsBinary:     true,
		}
	}
	if !ok {
		return &MergeResult{Err: ErrLimitExceeded}
	}

	var st histogramState
	diffCfg := *cfg
	diffCfg.detectMoves = allowMoveTransport
	dOurs := diffAffixScannedDocs(baseDoc, oursDoc, prefO, suffO, &diffCfg, &st)
	dTheirs := diffAffixScannedDocs(baseDoc, theirsDoc, prefT, suffT, &diffCfg, &st)

	editsO := extractBaseEdits(oursDoc, dOurs.Spans)
	editsT := extractBaseEdits(theirsDoc, dTheirs.Spans)
	origEditsO := editsO
	origEditsT := editsT

	transported := 0
	if allowMoveTransport && (len(dOurs.Moves) > 0 || len(dTheirs.Moves) > 0) {
		origEditsO = slices.Clone(editsO)
		origEditsT = slices.Clone(editsT)
		editsO, editsT, transported = transportMovedEdits(
			baseDoc, oursDoc, theirsDoc,
			dOurs, dTheirs,
			editsO, editsT, origEditsO, origEditsT,
			labels, eol, cfg, &st,
		)
	}

	res := sweepMergeEdits(baseDoc, oursDoc, theirsDoc, editsO, editsT, origEditsO, origEditsT, transported, labels, eol, cfg, true)
	return res
}

// merge3SubDocs merges an already-indexed moved block (subBase -> subMover with mv.InnerSpans) against otherInPlace.
func merge3SubDocs(
	subBase, subMover *Doc,
	moverSpans []LineSpan,
	baseBlock, moverBlock, otherInPlace []byte,
	moverIsOurs bool,
	labels MergeLabels,
	eol string,
	cfg *diffConfig,
	st *histogramState,
) *MergeResult {
	if bytes.Equal(moverBlock, otherInPlace) {
		return &MergeResult{Merged: otherInPlace}
	}
	if bytes.Equal(baseBlock, otherInPlace) {
		return &MergeResult{Merged: moverBlock}
	}
	subOther := ScanDoc(otherInPlace)
	otherSpans := diffDocsHistogramAffix(subBase, subOther, 0, 0, st)
	editsMover := extractBaseEdits(subMover, moverSpans)
	editsOther := extractBaseEdits(subOther, otherSpans)
	if moverIsOurs {
		return sweepMergeEdits(subBase, subMover, subOther, editsMover, editsOther, nil, nil, 0, labels, eol, cfg, false)
	}
	return sweepMergeEdits(subBase, subOther, subMover, editsOther, editsMover, nil, nil, 0, labels, eol, cfg, false)
}

func extractBaseEdits(newDoc *Doc, spans []LineSpan) []baseEdit {
	var edits []baseEdit
	i := 0
	for i < len(spans) {
		sp := spans[i]
		if sp.Kind == OpEqual {
			i++
			continue
		}
		bLo, bHi := sp.OldStart, sp.OldEnd
		nLo, nHi := sp.NewStart, sp.NewEnd
		i++
		for i < len(spans) && spans[i].Kind != OpEqual {
			if spans[i].OldEnd > bHi {
				bHi = spans[i].OldEnd
			}
			if spans[i].NewEnd > nHi {
				nHi = spans[i].NewEnd
			}
			i++
		}
		edits = append(edits, baseEdit{
			baseLo: bLo,
			baseHi: bHi,
			newLo:  nLo,
			newHi:  nHi,
			doc:    newDoc,
			repl:   newDoc.RangeBytes(nLo, nHi),
		})
	}
	return edits
}

type declIdentity struct {
	recv []byte
	name []byte
	ord  int
}

func (a declIdentity) equal(b declIdentity) bool {
	return a.ord == b.ord && bytes.Equal(a.recv, b.recv) && bytes.Equal(a.name, b.name)
}

func (a declIdentity) sameSymbol(b declIdentity) bool {
	return bytes.Equal(a.recv, b.recv) && bytes.Equal(a.name, b.name)
}

func (a declIdentity) empty() bool {
	return len(a.name) == 0 && len(a.recv) == 0
}

type declKind uint8

const (
	declKindSingleLine declKind = iota
	declKindBrace
	declKindParenGroup
	declKindIndent
)

type lexMode uint8

const (
	lexNormal lexMode = iota
	lexBlockComment
	lexRawBacktick
	lexTripleDQ
	lexTripleSQ
)

const declArenaOffsetBit uint32 = 0x80000000

const (
	declFlagUnclosed uint8 = 1 << iota
	declFlagHasKeywordPrefix
)

// declSpan is 44 bytes and 100% pointer-free (GC noscan).
type declSpan struct {
	attachByte  uint32
	declByte    uint32
	endByte     uint32
	attachLine  int32
	declLine    int32
	endLine     int32
	nameOff     uint32
	recvOff     uint32
	nameLen     uint16
	recvLen     uint16
	miniHash    uint16
	headerLines uint8
	kind        declKind
	flags       uint8
	_           uint8
}

func (d *declSpan) isUnclosed() bool        { return (d.flags & declFlagUnclosed) != 0 }
func (d *declSpan) setUnclosed(v bool)      { setFlag(&d.flags, declFlagUnclosed, v) }
func (d *declSpan) hasKeywordPrefix() bool  { return (d.flags & declFlagHasKeywordPrefix) != 0 }
func (d *declSpan) setKeywordPrefix(v bool) { setFlag(&d.flags, declFlagHasKeywordPrefix, v) }
func (d *declSpan) isEmptyID() bool         { return d.nameLen == 0 && d.recvLen == 0 }
func (d *declSpan) headerEndLine() int      { return int(d.declLine) + int(d.headerLines) }

func (d *declSpan) setHeaderEndLine(endLn int) {
	delta := endLn - int(d.declLine)
	if delta <= 0 {
		d.headerLines = 1
	} else if delta > 255 {
		d.headerLines = 255
	} else {
		d.headerLines = uint8(delta)
	}
}

func setFlag(dst *uint8, bit uint8, on bool) {
	if on {
		*dst |= bit
	} else {
		*dst &^= bit
	}
}

type unchangedBaseChunk struct {
	baseLo     int
	baseHi     int
	targetByte int
}

type declTable struct {
	raw      []byte
	decls    []declSpan
	arena    []byte
	multiLex bool
}

func (t *declTable) spanIdentity(idx int) declIdentity {
	d := &t.decls[idx]
	if d.nameLen == 0 && d.recvLen == 0 {
		return declIdentity{}
	}
	return declIdentity{
		recv: t.resolveSlice(d.recvOff, d.recvLen),
		name: t.resolveSlice(d.nameOff, d.nameLen),
	}
}

func (t *declTable) resolveSlice(off uint32, length uint16) []byte {
	if length == 0 {
		return nil
	}
	if (off & declArenaOffsetBit) != 0 {
		aOff := int(off &^ declArenaOffsetBit)
		return t.arena[aOff : aOff+int(length)]
	}
	rOff := int(off)
	return t.raw[rOff : rOff+int(length)]
}

func (t *declTable) encodeIdentSlice(b []byte) (off uint32, length uint16) {
	if len(b) == 0 {
		return 0, 0
	}
	if len(b) > 65535 {
		b = b[:65535]
	}
	aOff := len(t.arena)
	t.arena = append(t.arena, b...)
	return uint32(aOff) | declArenaOffsetBit, uint16(len(b))
}

func computeDeclMiniHash(id declIdentity) uint16 {
	n := len(id.name)
	if n == 0 && len(id.recv) == 0 {
		return 0
	}
	h := uint32(n)*2654435761 ^ uint32(len(id.recv))*2246822519
	if n > 0 {
		h ^= uint32(id.name[0])<<7 ^ uint32(id.name[n>>1])<<13 ^ uint32(id.name[n-1])<<19
		if n >= 2 {
			h ^= uint32(id.name[n-2]) << 24
		}
	}
	if r := len(id.recv); r > 0 {
		h ^= uint32(id.recv[0])<<5 ^ uint32(id.recv[r-1])<<17
	}
	return uint16((h ^ (h >> 16)) & 0x0FFF)
}

func (t *declTable) storeSpanID(d *declSpan, id declIdentity) {
	d.miniHash = computeDeclMiniHash(id)
	encodeOne := func(s []byte) (uint32, uint16) {
		if len(s) == 0 {
			return 0, 0
		}
		if len(s) > 65535 {
			s = s[:65535]
		}
		if len(t.raw) > 0 {
			idx := cap(t.raw) - cap(s)
			if idx >= 0 && uint64(idx) < uint64(declArenaOffsetBit) && idx+len(s) <= len(t.raw) && &t.raw[idx] == &s[0] {
				return uint32(idx), uint16(len(s))
			}
		}
		return t.encodeIdentSlice(s)
	}
	d.recvOff, d.recvLen = encodeOne(id.recv)
	d.nameOff, d.nameLen = encodeOne(id.name)
}

func (d *Doc) isFullTopDoc() bool {
	return d != nil && d.NumLines() > 0 && d.lineStart(0) == 0 &&
		d.lineStart(d.NumLines()-1)+d.lineLen(d.NumLines()-1) == len(d.raw)
}

func (d *Doc) getDeclTable() *declTable {
	if d == nil {
		return &declTable{}
	}
	if tbl := d.declTbl.Load(); tbl != nil {
		return tbl
	}
	var tbl *declTable
	if d.NumLines() == 0 {
		tbl = &declTable{raw: d.raw}
	} else if d.isFullTopDoc() {
		tbl = buildDeclTable(d.raw, d, true)
	} else {
		tbl = buildDeclTable(d.RangeBytes(0, d.NumLines()), nil, true)
	}
	if d.declTbl.CompareAndSwap(nil, tbl) {
		return tbl
	}
	return d.declTbl.Load()
}

func sideEditsHaveNoMultilineDelims(baseDoc, sideDoc *Doc, origEdits []baseEdit) bool {
	for _, e := range origEdits {
		if e.baseLo > 0 {
			prev := baseDoc.LineBytes(e.baseLo - 1)
			if len(prev) == 0 || prev[len(prev)-1] != '\n' {
				return false
			}
		}
		for ln := e.newLo; ln < e.newHi; ln++ {
			rawLn := sideDoc.LineBytes(ln)
			if len(rawLn) == 0 || rawLn[len(rawLn)-1] != '\n' || !lineHasNoMultilineDelims(rawLn) {
				return false
			}
		}
	}
	return true
}

func (d *Doc) getDeclTableFromBase(baseDoc *Doc, origEdits []baseEdit) *declTable {
	if d == nil {
		return &declTable{}
	}
	if tbl := d.declTbl.Load(); tbl != nil {
		return tbl
	}
	if !d.isFullTopDoc() || !baseDoc.isFullTopDoc() {
		return d.getDeclTable()
	}
	baseTbl := baseDoc.getDeclTable()
	if baseTbl.multiLex || !sideEditsHaveNoMultilineDelims(baseDoc, d, origEdits) {
		return d.getDeclTable()
	}
	var stackChunks [64]unchangedBaseChunk
	var chunks []unchangedBaseChunk
	if len(origEdits)+1 <= len(stackChunks) {
		chunks = stackChunks[:0]
	} else {
		chunks = make([]unchangedBaseChunk, 0, len(origEdits)+1)
	}
	bCur, nCur := 0, 0
	for _, e := range origEdits {
		if e.baseLo-bCur >= 32 && e.newLo-nCur == e.baseLo-bCur {
			chunks = append(chunks, unchangedBaseChunk{
				baseLo:     bCur,
				baseHi:     e.baseLo,
				targetByte: d.lineStart(nCur),
			})
		}
		bCur = e.baseHi
		nCur = e.newHi
	}
	if baseDoc.NumLines()-bCur >= 32 && d.NumLines()-nCur == baseDoc.NumLines()-bCur {
		chunks = append(chunks, unchangedBaseChunk{
			baseLo:     bCur,
			baseHi:     baseDoc.NumLines(),
			targetByte: d.lineStart(nCur),
		})
	}
	tbl := buildDeclTableWithBase(d.raw, d, false, baseDoc, baseTbl, chunks)
	if d.declTbl.CompareAndSwap(nil, tbl) {
		return tbl
	}
	return d.declTbl.Load()
}

func makeDeclKey(id declIdentity, buf []byte) string {
	b := buf[:0]
	b = append(b, id.recv...)
	b = append(b, 0)
	b = append(b, id.name...)
	return string(b)
}

func canSafelyTransportMove(oldDoc *Doc, oLo, oHi int, newDoc *Doc, nLo, nHi int, mv *MovedBlock) bool {
	if rangeCrossesDeclBoundary(oldDoc, oLo, oHi) || rangeCrossesDeclBoundary(newDoc, nLo, nHi) {
		return false
	}
	var stackOld, stackNew [4]declIdentity
	oldDecls := extractBlockDeclIdentities(oldDoc, oLo, oHi, stackOld[:0])
	newDecls := extractBlockDeclIdentities(newDoc, nLo, nHi, stackNew[:0])
	if len(oldDecls) > 0 || len(newDecls) > 0 {
		return slices.EqualFunc(oldDecls, newDecls, declIdentity.sameSymbol)
	}
	oldEnc := enclosingDeclForDocRange(oldDoc, oLo, oHi)
	newEnc := enclosingDeclForDocRange(newDoc, nLo, nHi)
	if !oldEnc.sameSymbol(newEnc) {
		return false
	}
	if mv.Exact || mv.TrimExact {
		return true
	}
	return mv.Similarity >= 0.88
}

func extractBlockDeclIdentities(doc *Doc, lo, hi int, dst []declIdentity) []declIdentity {
	tbl := doc.getDeclTable()
	idx := tbl.firstDeclOverlappingLines(lo, hi)
	for i := idx; i < len(tbl.decls); i++ {
		d := &tbl.decls[i]
		if int(d.attachLine) >= hi {
			break
		}
		if int(d.declLine) >= lo && int(d.declLine) < hi && !d.isEmptyID() {
			dst = append(dst, tbl.spanIdentity(i))
		}
	}
	return dst
}

func enclosingDeclForDocRange(doc *Doc, lo, hi int) declIdentity {
	if doc.NumLines() == 0 {
		return declIdentity{}
	}
	for lo < hi && lo < doc.NumLines() {
		doc.ensureRangeMeta(lo, lo+1)
		if (doc.lineFlags(lo) & lineFlagBlank) == 0 {
			break
		}
		lo++
	}
	if lo >= doc.NumLines() {
		lo = doc.NumLines() - 1
	}
	tbl := doc.getDeclTable()
	if idx := tbl.declIndexAtOffset(doc.lineStart(lo)); idx >= 0 {
		return tbl.spanIdentity(idx)
	}
	return declIdentity{}
}

// rangeCrossesDeclBoundary reports whether [lo, hi) straddles a top-level declaration boundary
// (spanning multiple declarations, starting mid-decorator/comment or before a declaration's attached
// metadata, slicing partway through an open declaration body, or spilling out into file scope).
func rangeCrossesDeclBoundary(doc *Doc, lo, hi int) bool {
	n := doc.NumLines()
	if lo < 0 {
		lo = 0
	}
	if hi > n {
		hi = n
	}
	lo, hi = trimDocBlankBounds(doc, lo, hi)
	if lo >= hi {
		return false
	}

	tbl := doc.getDeclTable()
	firstIdx := tbl.firstDeclOverlappingLines(lo, hi)
	matchIdx := -1
	for i := firstIdx; i < len(tbl.decls); i++ {
		d := &tbl.decls[i]
		if int(d.attachLine) >= hi {
			break
		}
		if int(d.endLine) <= lo {
			continue
		}
		if matchIdx >= 0 {
			return true // overlaps >= 2 top-level declarations
		}
		matchIdx = i
	}

	if matchIdx < 0 {
		return false // entirely at file scope
	}

	d := &tbl.decls[matchIdx]

	// Case 1: interior sub-block strictly inside d's body.
	if lo >= d.headerEndLine() {
		switch d.kind {
		case declKindBrace, declKindParenGroup:
			if d.isUnclosed() {
				return hi > int(d.endLine)
			}
			return hi >= int(d.endLine) // hi must stop before the closing '}' / ')' line at d.endLine-1
		case declKindIndent:
			return hi > int(d.endLine)
		default:
			return true
		}
	}

	// Case 2: complete top-level declaration (with or without attached column-0 comments/decorators).
	if lo < int(d.attachLine) || lo > int(d.declLine) || hi != int(d.endLine) || d.isUnclosed() {
		return true
	}
	if lo > int(d.attachLine) && lo < int(d.declLine) {
		// Ensure lo does not slice into the middle of an indented multi-line @decorator(...) or /* ... */ block comment.
		trim, indent := trimLineAndIndent(doc.LineBytes(lo))
		if indent != 0 || !isDocCommentPrefix(trim) || (len(trim) > 0 && trim[0] == '*' && !bytes.HasPrefix(trim, []byte("/*"))) {
			return true
		}
		// Verify preceding lines [d.attachLine, lo) do not leave an unclosed multi-line @decorator( or /* block comment open into lo.
		if attachPrefixLeavesOpenConstruct(doc, int(d.attachLine), lo) {
			return true
		}
	}
	return false
}

func attachPrefixLeavesOpenConstruct(doc *Doc, attachLine, cutLine int) bool {
	var scratch [256]byte
	mode := lexNormal
	decDepth := 0
	for i := attachLine; i < cutLine; i++ {
		line := doc.LineBytes(i)
		trim, indent := trimLineAndIndent(line)
		var code []byte
		mode, code, _, _ = scanLineLex(line, mode, true, scratch[:0])
		if decDepth > 0 || (indent == 0 && (bytes.HasPrefix(trim, []byte("@")) || bytes.HasPrefix(trim, []byte("#[")))) {
			decDepth = updateBracketBalance(code, decDepth)
		}
	}
	return mode != lexNormal || decDepth > 0
}

func updateBracketBalance(code []byte, depth int) int {
	for _, c := range code {
		switch c {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth > 0 {
				depth--
			}
		}
	}
	return depth
}

func parseGoReceiverType(parenGroup []byte) []byte {
	inner := parenGroup
	if len(inner) >= 2 && inner[0] == '(' && inner[len(inner)-1] == ')' {
		inner = inner[1 : len(inner)-1]
	}
	inner = bytes.TrimSpace(inner)
	// Strip generic type arguments on receiver type (e.g. `s *Store[K, V]` -> `s *Store`).
	if len(inner) > 0 && inner[len(inner)-1] == ']' {
		depth := 1
		k := len(inner) - 2
		for k >= 0 && depth > 0 {
			if inner[k] == ']' {
				depth++
			} else if inner[k] == '[' {
				depth--
			}
			k--
		}
		if depth == 0 {
			inner = bytes.TrimSpace(inner[:k+1])
		}
	}
	end := len(inner)
	for end > 0 && !isWordByte(inner[end-1]) {
		end--
	}
	start := end
	for start > 0 && isWordByte(inner[start-1]) {
		start--
	}
	return inner[start:end]
}

func isParenGroupDecl(codeTrim []byte) (string, bool) {
	for _, kw := range []string{"var", "const", "type", "import"} {
		if len(codeTrim) > len(kw) && bytes.HasPrefix(codeTrim, []byte(kw)) {
			after := codeTrim[len(kw):]
			if after[0] != ' ' && after[0] != '\t' {
				continue
			}
			rest := bytes.TrimLeft(after, " \t")
			if len(rest) > 0 && rest[0] == '(' {
				return kw, true
			}
		}
	}
	return "", false
}

func parseDeclIdentity(trim []byte) declIdentity {
	if isCleanZeroCopyCode(trim) {
		return parseDeclIdentityZeroCopy(trim)
	}
	var scratch [256]byte
	_, code, _, _ := scanLineLex(trim, lexNormal, isPythonHeaderPrefix(trim), scratch[:0])
	return parseDeclIdentityFromCode(code, false)
}

func isCleanZeroCopyCode(b []byte) bool {
	for _, c := range b {
		if c == '/' || c == '#' || c == '"' || c == '\'' || c == '`' || c == '\r' || c == '\n' {
			return false
		}
	}
	return true
}

func cloneOrSlice(b []byte, zeroCopy bool) []byte {
	if len(b) == 0 {
		return nil
	}
	if zeroCopy {
		return b
	}
	return bytes.Clone(b)
}

func parseDeclIdentityZeroCopy(code []byte) declIdentity {
	return parseDeclIdentityCore(code, true)
}

func parseDeclIdentityFromCode(code []byte, zeroCopy bool) declIdentity {
	return parseDeclIdentityCore(code, zeroCopy)
}

func parseDeclIdentityCore(code []byte, zeroCopy bool) declIdentity {
	code = bytes.TrimSpace(code)
	if len(code) == 0 {
		return declIdentity{}
	}
	if kw, ok := isParenGroupDecl(code); ok {
		switch kw {
		case "var":
			return declIdentity{name: []byte("var(")}
		case "const":
			return declIdentity{name: []byte("const(")}
		case "type":
			return declIdentity{name: []byte("type(")}
		case "import":
			return declIdentity{name: []byte("import(")}
		}
	}
	if bytes.HasPrefix(code, []byte("func ")) || bytes.HasPrefix(code, []byte("func\t")) {
		rest := bytes.TrimSpace(code[4:])
		var recv []byte
		if len(rest) > 0 && rest[0] == '(' {
			depth := 1
			k := 1
			for k < len(rest) && depth > 0 {
				if rest[k] == '(' {
					depth++
				} else if rest[k] == ')' {
					depth--
				}
				k++
			}
			if depth == 0 {
				recv = cloneOrSlice(parseGoReceiverType(rest[:k]), zeroCopy)
				rest = bytes.TrimSpace(rest[k:])
			}
		}
		end := 0
		for end < len(rest) && isWordByte(rest[end]) {
			end++
		}
		return declIdentity{
			recv: recv,
			name: cloneOrSlice(rest[:end], zeroCopy),
		}
	}
	if isRustImplPrefix(code) {
		if name := parseRustImplTarget(code); len(name) > 0 {
			return declIdentity{name: name}
		}
	}
	return declIdentity{
		name: cloneOrSlice(parseDeclIdentifierFromCode(code), zeroCopy),
	}
}

func isRustImplPrefix(code []byte) bool {
	if bytes.HasPrefix(code, []byte("impl ")) || bytes.HasPrefix(code, []byte("impl<")) || bytes.HasPrefix(code, []byte("impl\t")) {
		return true
	}
	if bytes.HasPrefix(code, []byte("unsafe ")) {
		rest := bytes.TrimSpace(code[7:])
		return bytes.HasPrefix(rest, []byte("impl ")) || bytes.HasPrefix(rest, []byte("impl<")) || bytes.HasPrefix(rest, []byte("impl\t"))
	}
	return false
}

// parseRustImplTarget extracts and whitespace-normalizes the full Rust impl header target
// (preserving generic arguments, lifetimes, and &, *, [, ( type prefixes while ignoring `->` inside `Fn(...) -> ...`).
func parseRustImplTarget(code []byte) []byte {
	rest := code
	if bytes.HasPrefix(rest, []byte("unsafe")) {
		rest = bytes.TrimSpace(rest[6:])
	}
	if !bytes.HasPrefix(rest, []byte("impl")) {
		return nil
	}
	rest = bytes.TrimSpace(rest[4:])
	if len(rest) > 0 && rest[0] == '<' {
		depth := 1
		k := 1
		pDepth := 0
		for k < len(rest) && depth > 0 {
			c := rest[k]
			switch c {
			case '(':
				pDepth++
			case ')':
				if pDepth > 0 {
					pDepth--
				}
			case '<':
				if k+1 >= len(rest) || (rest[k+1] != '-' && rest[k+1] != '=') {
					depth++
				}
			case '>':
				if rest[k-1] != '-' && rest[k-1] != '=' {
					depth--
				}
			}
			k++
		}
		rest = bytes.TrimSpace(rest[k:])
	}

	// Scan target up to top-level `{`, `;`, or standalone `where` keyword.
	aDepth, pDepth, bDepth := 0, 0, 0
	end := len(rest)
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		switch c {
		case '(':
			pDepth++
		case ')':
			if pDepth > 0 {
				pDepth--
			}
		case '[':
			bDepth++
		case ']':
			if bDepth > 0 {
				bDepth--
			}
		case '<':
			if i+1 >= len(rest) || (rest[i+1] != '-' && rest[i+1] != '=') {
				aDepth++
			}
		case '>':
			if aDepth > 0 && (i == 0 || (rest[i-1] != '-' && rest[i-1] != '=')) {
				aDepth--
			}
		case '{', ';':
			if aDepth == 0 && pDepth == 0 && bDepth == 0 {
				end = i
				i = len(rest)
			}
		default:
			if aDepth == 0 && pDepth == 0 && bDepth == 0 && c == 'w' &&
				(i == 0 || rest[i-1] == ' ' || rest[i-1] == '\t' || rest[i-1] == '>') &&
				bytes.HasPrefix(rest[i:], []byte("where")) &&
				(i+5 == len(rest) || !isWordByte(rest[i+5])) {
				end = i
				i = len(rest)
			}
		}
	}

	target := bytes.TrimSpace(rest[:end])
	if len(target) == 0 {
		return nil
	}
	// Normalize interior whitespace runs to a single space.
	var stackOut [128]byte
	out := stackOut[:0]
	inWS := false
	for _, c := range target {
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			if len(out) > 0 {
				inWS = true
			}
			continue
		}
		if inWS {
			// Omit spaces adjacent to `<`, `>`, `,`, `::` so `Foo< A, B >` and `Foo<A, B>` normalize identically.
			prev := out[len(out)-1]
			if prev != '<' && prev != '&' && prev != '*' && prev != '[' && prev != '(' &&
				c != '<' && c != '>' && c != ',' && c != ')' && c != ']' {
				out = append(out, ' ')
			}
			inWS = false
		}
		out = append(out, c)
	}
	return bytes.Clone(out)
}

func parseDeclIdentifierFromCode(code []byte) []byte {
	var matchedPrefix []byte
	rest := code
	for _, p := range topDeclPrefixes {
		if bytes.HasPrefix(code, p) {
			matchedPrefix = p
			rest = bytes.TrimSpace(code[len(p):])
			break
		}
	}

	// Handle `extern "C" fn foo()` or C `extern int foo(int x)`.
	if bytes.HasPrefix(matchedPrefix, []byte("extern ")) || bytes.HasSuffix(matchedPrefix, []byte(" extern ")) {
		if len(rest) >= 2 && (rest[0] == '"' || rest[0] == '\'') {
			q := rest[0]
			k := 1
			for k < len(rest) && rest[k] != q {
				k++
			}
			if k < len(rest) {
				k++
			}
			rest = bytes.TrimSpace(rest[k:])
			if bytes.HasPrefix(rest, []byte("fn ")) || bytes.HasPrefix(rest, []byte("fn\t")) {
				rest = bytes.TrimSpace(rest[2:])
				return scanLeadingWord(rest)
			}
			if len(rest) > 0 && rest[0] == '{' {
				return []byte("extern")
			}
		}
		if id := extractCDeclaratorName(rest); len(id) > 0 {
			return id
		}
	}

	// Handle shared Rust/JS/Go/C prefixes (`const `, `static `, `struct `, `enum `) that can begin C return types.
	if bytes.Equal(matchedPrefix, []byte("const ")) ||
		bytes.Equal(matchedPrefix, []byte("static ")) ||
		bytes.Equal(matchedPrefix, []byte("struct ")) ||
		bytes.Equal(matchedPrefix, []byte("enum ")) {
		if id := disambiguateSharedPrefixIdent(matchedPrefix, rest); len(id) > 0 {
			return id
		}
	}

	if len(matchedPrefix) > 0 {
		if bytes.HasPrefix(matchedPrefix, []byte("export default ")) && (len(rest) == 0 || rest[0] == '(' || rest[0] == '{') {
			return []byte("default")
		}
		return scanLeadingWord(rest)
	}

	// Non-prefix C/C++ column-0 function definition (`uint64_t hash_bytes(const void *p) {`).
	return extractCFuncNameBeforeParen(code)
}

func scanLeadingWord(b []byte) []byte {
	end := 0
	for end < len(b) && isWordByte(b[end]) {
		end++
	}
	return b[:end]
}

func disambiguateSharedPrefixIdent(prefix, rest []byte) []byte {
	// Scan up to the first top-level '=', ';', '{', '(', '[', or single ':' (ignoring '::' and '<...>').
	tDepth := 0
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c == '<' && (i+1 >= len(rest) || (rest[i+1] != '-' && rest[i+1] != '=')) {
			tDepth++
			continue
		}
		if c == '>' && tDepth > 0 && (i == 0 || (rest[i-1] != '-' && rest[i-1] != '=')) {
			tDepth--
			continue
		}
		if tDepth > 0 {
			continue
		}
		if c == ':' {
			if i+1 < len(rest) && rest[i+1] == ':' {
				i++
				continue
			}
			// Rust `const MAX: usize = ...` or `static NAME: Type = ...`
			return scanTrailingQualIdent(bytes.TrimSpace(rest[:i]))
		}
		if c == '=' || c == ';' || c == '[' {
			// JS/Go `const handle = (...) => {` (1 word before '=') OR C `static const int kMax = 10;` (multi-word C declarator).
			pre := bytes.TrimSpace(rest[:i])
			return scanTrailingQualIdent(pre)
		}
		if c == '{' {
			return scanLeadingWord(rest)
		}
		if c == '(' {
			pre := bytes.TrimSpace(rest[:i])
			// Rust tuple struct `struct Wrapper(i32);` has a single identifier after `struct `;
			// C function `struct Node *alloc_node(int v)` has `>= 2` tokens / pointer before `(`.
			first := scanLeadingWord(pre)
			if (bytes.Equal(prefix, []byte("struct ")) || bytes.Equal(prefix, []byte("enum "))) && len(first) == len(pre) {
				return first
			}
			return scanTrailingQualIdent(pre)
		}
	}
	return scanLeadingWord(rest)
}

func extractCDeclaratorName(rest []byte) []byte {
	if id := extractCFuncNameBeforeParen(rest); len(id) > 0 {
		return id
	}
	for i := 0; i < len(rest); i++ {
		if rest[i] == '=' || rest[i] == ';' || rest[i] == '[' {
			return scanTrailingQualIdent(bytes.TrimSpace(rest[:i]))
		}
	}
	return scanLeadingWord(rest)
}

func extractCFuncNameBeforeParen(code []byte) []byte {
	openParen := bytes.IndexByte(code, '(')
	if openParen <= 0 {
		return nil
	}
	return scanTrailingQualIdent(bytes.TrimSpace(code[:openParen]))
}

func scanTrailingQualIdent(pre []byte) []byte {
	end := len(pre)
	for end > 0 && (pre[end-1] == ' ' || pre[end-1] == '\t') {
		end--
	}
	start := end
	for start > 0 {
		if isWordByte(pre[start-1]) || pre[start-1] == '~' {
			start--
			continue
		}
		if start >= 2 && pre[start-1] == ':' && pre[start-2] == ':' {
			start -= 2
			continue
		}
		break
	}
	return pre[start:end]
}

func rangesOverlap(aLo, aHi, bLo, bHi int) bool {
	return aLo < bHi && bLo < aHi
}

func coalesceEditsOverSpan(baseDoc *Doc, edits []baseEdit, rLo, rHi int) []baseEdit {
	i := 0
	for i < len(edits) && edits[i].baseHi <= rLo && !(edits[i].baseLo == rLo && edits[i].baseHi == rLo) {
		i++
	}
	j := i
	for j < len(edits) && edits[j].baseLo <= rHi && !(edits[j].baseLo == rHi && edits[j].baseHi > rHi) {
		j++
	}
	repl := materializeCluster(baseDoc, rLo, rHi, edits[i:j])
	mergedEdit := baseEdit{
		baseLo: rLo,
		baseHi: rHi,
		repl:   repl,
	}
	out := make([]baseEdit, 0, len(edits)-(j-i)+1)
	out = append(out, edits[:i]...)
	out = append(out, mergedEdit)
	out = append(out, edits[j:]...)
	return out
}

func transportMovedEdits(
	baseDoc, oursDoc, theirsDoc *Doc,
	dOurs, dTheirs *DiffResult,
	editsO, editsT, origEditsO, origEditsT []baseEdit,
	labels MergeLabels,
	eol string,
	cfg *diffConfig,
	st *histogramState,
) ([]baseEdit, []baseEdit, int) {
	transported := 0
	consumedBase := make([]bool, baseDoc.NumLines()+1)

	markRange := func(lo, hi int) bool {
		for k := lo; k < hi; k++ {
			if consumedBase[k] {
				return false
			}
		}
		for k := lo; k < hi; k++ {
			consumedBase[k] = true
		}
		return true
	}

	if len(dOurs.Moves) > 0 {
		oursDoc.getDeclTableFromBase(baseDoc, origEditsO)
	}
	if len(dTheirs.Moves) > 0 {
		theirsDoc.getDeclTableFromBase(baseDoc, origEditsT)
	}

	safeOurs := make([]bool, len(dOurs.Moves))
	for oi := range dOurs.Moves {
		mvO := &dOurs.Moves[oi]
		safeOurs[oi] = canSafelyTransportMove(baseDoc, mvO.OldStart, mvO.OldEnd, oursDoc, mvO.NewStart, mvO.NewEnd, mvO)
	}
	safeTheirs := make([]bool, len(dTheirs.Moves))
	for ti := range dTheirs.Moves {
		mvT := &dTheirs.Moves[ti]
		safeTheirs[ti] = canSafelyTransportMove(baseDoc, mvT.OldStart, mvT.OldEnd, theirsDoc, mvT.NewStart, mvT.NewEnd, mvT)
	}

	usedOursRaw := make([]bool, len(dOurs.Moves))
	usedTheirsRaw := make([]bool, len(dTheirs.Moves))

	type dualPair struct {
		oi, ti int
	}
	var dualPairs []dualPair
	var confSpans [][2]int

	moveFullBaseSpan := func(mv *MovedBlock, edits []baseEdit) (int, int) {
		lo := min(mv.OldStart, mv.AnchorOld)
		hi := max(mv.OldEnd, mv.AnchorOld)
		if dIdx := findEditContainingNewRange(edits, mv.NewStart, mv.NewEnd); dIdx >= 0 {
			lo = min(lo, edits[dIdx].baseLo)
			hi = max(hi, edits[dIdx].baseHi)
		}
		return lo, hi
	}

	// Step 1: Classify overlapping-source move pairs into clean same-destination dual moves vs divergent-destination conflicts.
	pairedOurs := make([]bool, len(dOurs.Moves))
	pairedTheirs := make([]bool, len(dTheirs.Moves))
	for oi := range dOurs.Moves {
		if !safeOurs[oi] {
			continue
		}
		mvO := &dOurs.Moves[oi]
		for ti := range dTheirs.Moves {
			if pairedTheirs[ti] || !safeTheirs[ti] {
				continue
			}
			mvT := &dTheirs.Moves[ti]
			if !rangesOverlap(mvO.OldStart, mvO.OldEnd, mvT.OldStart, mvT.OldEnd) {
				continue
			}
			pairedOurs[oi] = true
			pairedTheirs[ti] = true

			if mvO.OldStart == mvT.OldStart && mvO.OldEnd == mvT.OldEnd && mvO.AnchorOld == mvT.AnchorOld {
				dIdxO := findEditContainingNewRange(editsO, mvO.NewStart, mvO.NewEnd)
				dIdxT := findEditContainingNewRange(editsT, mvT.NewStart, mvT.NewEnd)
				if dIdxO >= 0 && dIdxT >= 0 &&
					editsO[dIdxO].baseLo == editsO[dIdxO].baseHi &&
					editsT[dIdxT].baseLo == editsT[dIdxT].baseHi &&
					allBlankLines(oursDoc, editsO[dIdxO].newLo, mvO.NewStart) &&
					allBlankLines(oursDoc, mvO.NewEnd, editsO[dIdxO].newHi) &&
					allBlankLines(theirsDoc, editsT[dIdxT].newLo, mvT.NewStart) &&
					allBlankLines(theirsDoc, mvT.NewEnd, editsT[dIdxT].newHi) {
					dualPairs = append(dualPairs, dualPair{oi: oi, ti: ti})
					break
				}
			}

			if mvO.AnchorOld != mvT.AnchorOld {
				dIdxO := findEditContainingNewRange(editsO, mvO.NewStart, mvO.NewEnd)
				dIdxT := findEditContainingNewRange(editsT, mvT.NewStart, mvT.NewEnd)
				if dIdxO >= 0 && dIdxT >= 0 {
					loO, hiO := moveFullBaseSpan(mvO, origEditsO)
					loT, hiT := moveFullBaseSpan(mvT, origEditsT)
					confSpans = append(confSpans, [2]int{min(loO, loT), max(hiO, hiT)})
				}
			} else {
				usedOursRaw[oi] = true
				usedTheirsRaw[ti] = true
			}
			break
		}
	}

	// Step 2: Detect symmetric reorder conflicts among non-overlapping moves.
	if len(dOurs.Moves) > 0 && len(dTheirs.Moves) > 0 {
		for oi := range dOurs.Moves {
			if pairedOurs[oi] || usedOursRaw[oi] || !safeOurs[oi] {
				continue
			}
			mvO := &dOurs.Moves[oi]
			if findEditContainingNewRange(editsO, mvO.NewStart, mvO.NewEnd) < 0 {
				continue
			}
			for ti := range dTheirs.Moves {
				if pairedTheirs[ti] || usedTheirsRaw[ti] || !safeTheirs[ti] {
					continue
				}
				mvT := &dTheirs.Moves[ti]
				if findEditContainingNewRange(editsT, mvT.NewStart, mvT.NewEnd) < 0 {
					continue
				}
				if movesHaveReorderConflict(baseDoc, dOurs, safeOurs, mvO, dTheirs, safeTheirs, mvT) {
					loO, hiO := moveFullBaseSpan(mvO, origEditsO)
					loT, hiT := moveFullBaseSpan(mvT, origEditsT)
					confSpans = append(confSpans, [2]int{min(loO, loT), max(hiO, hiT)})
				}
			}
		}
	}

	// Step 3: Coalesce any move-conflict spans cleanly over un-mutated edits so neither branch loses moved blocks.
	if len(confSpans) > 0 {
		spanTouches := func(rLo, rHi, eLo, eHi int) bool {
			if eLo == eHi {
				return eLo >= rLo && eLo <= rHi
			}
			return eLo < rHi && eHi > rLo
		}

		for {
			changed := false
			// Merge overlapping/adjacent conflict intervals:
			slices.SortFunc(confSpans, func(a, b [2]int) int {
				if c := cmp.Compare(a[0], b[0]); c != 0 {
					return c
				}
				return cmp.Compare(a[1], b[1])
			})
			merged := confSpans[:0]
			for _, sp := range confSpans {
				if len(merged) > 0 && sp[0] <= merged[len(merged)-1][1] {
					if sp[1] > merged[len(merged)-1][1] {
						merged[len(merged)-1][1] = sp[1]
						changed = true
					}
				} else {
					merged = append(merged, sp)
				}
			}
			confSpans = merged

			// Expand across overlapping edits in origEditsO / origEditsT and any move whose source or destination touches a conflict span:
			for idx := range confSpans {
				rLo, rHi := confSpans[idx][0], confSpans[idx][1]
				for _, list := range [][]baseEdit{origEditsO, origEditsT} {
					for _, e := range list {
						if e.baseLo >= rLo && e.baseHi <= rHi {
							if e.baseHi == rHi && rHi < baseDoc.NumLines() && len(e.repl) > 0 && e.repl[len(e.repl)-1] != '\n' {
								rHi++
								changed = true
							}
							continue
						}
						noNLBefore := e.baseHi == rLo && len(e.repl) > 0 && e.repl[len(e.repl)-1] != '\n'
						if spanTouches(rLo, rHi, e.baseLo, e.baseHi) || noNLBefore {
							if e.baseLo < rLo {
								rLo = e.baseLo
								changed = true
							}
							if e.baseHi > rHi {
								rHi = e.baseHi
								changed = true
							}
						}
					}
				}
				for oi := range dOurs.Moves {
					if !safeOurs[oi] {
						continue
					}
					mvO := &dOurs.Moves[oi]
					dLo, dHi := mvO.AnchorOld, mvO.AnchorOld
					if dIdx := findEditContainingNewRange(origEditsO, mvO.NewStart, mvO.NewEnd); dIdx >= 0 {
						dLo, dHi = origEditsO[dIdx].baseLo, origEditsO[dIdx].baseHi
					}
					if spanTouches(rLo, rHi, mvO.OldStart, mvO.OldEnd) || spanTouches(rLo, rHi, dLo, dHi) {
						usedOursRaw[oi] = true
						loO, hiO := moveFullBaseSpan(mvO, origEditsO)
						if loO < rLo {
							rLo = loO
							changed = true
						}
						if hiO > rHi {
							rHi = hiO
							changed = true
						}
					}
				}
				for ti := range dTheirs.Moves {
					if !safeTheirs[ti] {
						continue
					}
					mvT := &dTheirs.Moves[ti]
					dLo, dHi := mvT.AnchorOld, mvT.AnchorOld
					if dIdx := findEditContainingNewRange(origEditsT, mvT.NewStart, mvT.NewEnd); dIdx >= 0 {
						dLo, dHi = origEditsT[dIdx].baseLo, origEditsT[dIdx].baseHi
					}
					if spanTouches(rLo, rHi, mvT.OldStart, mvT.OldEnd) || spanTouches(rLo, rHi, dLo, dHi) {
						usedTheirsRaw[ti] = true
						loT, hiT := moveFullBaseSpan(mvT, origEditsT)
						if loT < rLo {
							rLo = loT
							changed = true
						}
						if hiT > rHi {
							rHi = hiT
							changed = true
						}
					}
				}
				confSpans[idx] = [2]int{rLo, rHi}
			}
			if !changed {
				break
			}
		}

		// Apply coalesced conflict spans in reverse order so base coordinates remain stable.
		for idx := len(confSpans) - 1; idx >= 0; idx-- {
			rLo, rHi := confSpans[idx][0], confSpans[idx][1]
			for k := rLo; k < rHi; k++ {
				consumedBase[k] = true
			}
			editsO = coalesceEditsOverSpan(baseDoc, editsO, rLo, rHi)
			editsT = coalesceEditsOverSpan(baseDoc, editsT, rLo, rHi)
		}
	}

	// Step 4: Transport surviving non-conflicted dual moves to the same destination anchor.
	for _, dp := range dualPairs {
		if usedOursRaw[dp.oi] || usedTheirsRaw[dp.ti] {
			continue
		}
		usedOursRaw[dp.oi] = true
		usedTheirsRaw[dp.ti] = true
		mvO := &dOurs.Moves[dp.oi]
		mvT := &dTheirs.Moves[dp.ti]
		dIdxO := findEditContainingNewRange(editsO, mvO.NewStart, mvO.NewEnd)
		dIdxT := findEditContainingNewRange(editsT, mvT.NewStart, mvT.NewEnd)
		if dIdxO >= 0 && dIdxT >= 0 &&
			editsO[dIdxO].baseLo == editsO[dIdxO].baseHi &&
			editsT[dIdxT].baseLo == editsT[dIdxT].baseHi &&
			markRange(mvO.OldStart, mvO.OldEnd) {
			subBase := baseDoc.subDoc(mvO.OldStart, mvO.OldEnd)
			subO := oursDoc.subDoc(mvO.NewStart, mvO.NewEnd)
			subT := theirsDoc.subDoc(mvT.NewStart, mvT.NewEnd)
			eO := extractBaseEdits(subO, mvO.InnerSpans)
			eT := extractBaseEdits(subT, mvT.InnerSpans)
			sub := sweepMergeEdits(subBase, subO, subT, eO, eT, nil, nil, 0, labels, eol, cfg, false)

			lead := canonicalBlankWrapper(
				oursDoc.RangeBytes(editsO[dIdxO].newLo, mvO.NewStart),
				theirsDoc.RangeBytes(editsT[dIdxT].newLo, mvT.NewStart),
			)
			trail := canonicalBlankWrapper(
				oursDoc.RangeBytes(mvO.NewEnd, editsO[dIdxO].newHi),
				theirsDoc.RangeBytes(mvT.NewEnd, editsT[dIdxT].newHi),
			)
			if len(sub.Merged) > 0 && sub.Merged[len(sub.Merged)-1] != '\n' {
				trail = nil
			}
			wrapped := make([]byte, 0, len(lead)+len(sub.Merged)+len(trail))
			wrapped = append(wrapped, lead...)
			wrapped = append(wrapped, sub.Merged...)
			wrapped = append(wrapped, trail...)

			editsO[dIdxO].addSplice(hunkSplice{
				newLo:   editsO[dIdxO].newLo,
				newHi:   editsO[dIdxO].newHi,
				repl:    wrapped,
				preConf: sub.Conflicts,
			})
			editsT = slices.Delete(editsT, dIdxT, dIdxT+1)
			transported++
		}
	}

	type uniMoveCand struct {
		mv          *MovedBlock
		effS, effE  int
		destBaseLo  int
		destBaseHi  int
		moverIsOurs bool
	}

	collectUni := func(
		rawMoves []MovedBlock,
		safeFlags, used []bool,
		moverEdits, otherEdits []baseEdit,
		otherDiff *DiffResult,
		otherSafeFlags []bool,
		moverIsOurs bool,
	) []uniMoveCand {
		if len(rawMoves) == 0 {
			return nil
		}
		var out []uniMoveCand
		localClaimed := make([]bool, baseDoc.NumLines()+1)
		for i := range rawMoves {
			if used[i] || !safeFlags[i] {
				continue
			}
			mv := &rawMoves[i]
			S, E := mv.OldStart, mv.OldEnd
			otherMovedAny := false
			for ln := S; ln < E; ln++ {
				if mid := otherDiff.DelMoveByLn[ln]; mid > 0 && mid-1 < len(otherSafeFlags) && otherSafeFlags[mid-1] {
					otherMovedAny = true
					break
				}
			}
			if otherMovedAny {
				continue
			}
			effS, effE, okContained := expandContainedBlankBounds(baseDoc, otherEdits, S, E)
			if !okContained {
				continue
			}
			dIdx := findEditContainingNewRange(moverEdits, mv.NewStart, mv.NewEnd)
			if dIdx < 0 {
				continue
			}
			conflictClaim := false
			for k := effS; k < effE; k++ {
				if consumedBase[k] || localClaimed[k] {
					conflictClaim = true
					break
				}
			}
			if conflictClaim {
				continue
			}
			for k := effS; k < effE; k++ {
				localClaimed[k] = true
			}
			out = append(out, uniMoveCand{
				mv:          mv,
				effS:        effS,
				effE:        effE,
				destBaseLo:  moverEdits[dIdx].baseLo,
				destBaseHi:  moverEdits[dIdx].baseHi,
				moverIsOurs: moverIsOurs,
			})
		}
		return out
	}

	cands := append(
		collectUni(dOurs.Moves, safeOurs, usedOursRaw, editsO, editsT, dTheirs, safeTheirs, true),
		collectUni(dTheirs.Moves, safeTheirs, usedTheirsRaw, editsT, editsO, dOurs, safeOurs, false)...,
	)

	if len(cands) > 0 {
		disq := make([]bool, len(cands))
		for i := range cands {
			for j := i + 1; j < len(cands); j++ {
				if cands[i].moverIsOurs != cands[j].moverIsOurs &&
					rangesOverlap(cands[i].effS, cands[i].effE, cands[j].effS, cands[j].effE) {
					disq[i] = true
					disq[j] = true
				}
			}
		}

		// Order surviving unilateral moves topologically so any move splicing into an edit inside another
		// opposite-branch move's [effS, effE) executes first, independent of (ours <-> theirs) argument order.
		active := make([]uniMoveCand, 0, len(cands))
		for i, c := range cands {
			if !disq[i] {
				active = append(active, c)
			}
		}
		slices.SortFunc(active, func(a, b uniMoveCand) int {
			if c := cmp.Compare(a.effS, b.effS); c != 0 {
				return c
			}
			return cmp.Compare(a.effE, b.effE)
		})

		nAct := len(active)
		edges := make([][]int, nAct)
		inDeg := make([]int, nAct)
		for i := range nAct {
			destAsEdit := baseEdit{baseLo: active[i].destBaseLo, baseHi: active[i].destBaseHi}
			for j := range nAct {
				if i == j || active[i].moverIsOurs == active[j].moverIsOurs {
					continue
				}
				if isEditInsideBlock(destAsEdit, active[j].effS, active[j].effE) {
					edges[i] = append(edges[i], j)
					inDeg[j]++
				}
			}
		}

		order := make([]int, 0, nAct)
		done := make([]bool, nAct)
		for len(order) < nAct {
			picked := -1
			for i := range nAct {
				if !done[i] && inDeg[i] == 0 {
					picked = i
					break
				}
			}
			if picked < 0 {
				break // symmetric cycle: skip remaining cyclic candidates on both sides
			}
			done[picked] = true
			order = append(order, picked)
			for _, nxt := range edges[picked] {
				inDeg[nxt]--
			}
		}

		applyOne := func(c uniMoveCand) {
			mv := c.mv
			S, E, effS, effE := mv.OldStart, mv.OldEnd, c.effS, c.effE
			var moverDoc *Doc
			var moverEdits, otherEdits *[]baseEdit
			if c.moverIsOurs {
				moverDoc, moverEdits, otherEdits = oursDoc, &editsO, &editsT
			} else {
				moverDoc, moverEdits, otherEdits = theirsDoc, &editsT, &editsO
			}
			destEditIdx := findEditContainingNewRange(*moverEdits, mv.NewStart, mv.NewEnd)
			if destEditIdx < 0 || !markRange(effS, effE) {
				return
			}

			otherInPlace, hadOtherInnerEdits, inheritedConf := reconstructOtherInPlace(baseDoc, *otherEdits, S, E, effS, effE)
			moverBlock := moverDoc.RangeBytes(mv.NewStart, mv.NewEnd)

			if !hadOtherInnerEdits {
				(*moverEdits)[destEditIdx].wasMoved = true
				if !mv.Exact {
					transported++
				}
				return
			}

			baseBlock := baseDoc.RangeBytes(S, E)

			// High #3 guard: wholesale-delete by other vs moved+modified by mover must raise modify/delete conflict.
			if len(bytes.TrimSpace(otherInPlace)) == 0 && len(bytes.TrimSpace(baseBlock)) > 0 {
				if !mv.Exact {
					var conf []byte
					if c.moverIsOurs {
						conf = appendConflictBlock(nil, moverBlock, nil, labels, eol)
					} else {
						conf = appendConflictBlock(nil, nil, moverBlock, labels, eol)
					}
					(*moverEdits)[destEditIdx].addSplice(hunkSplice{
						newLo:   mv.NewStart,
						newHi:   mv.NewEnd,
						repl:    conf,
						preConf: inheritedConf + 1,
					})
				} else {
					spLo, spHi := mv.NewStart, mv.NewEnd
					de := &(*moverEdits)[destEditIdx]
					if de.baseLo == de.baseHi && len(de.splices) == 0 &&
						allBlankLines(moverDoc, de.newLo, mv.NewStart) &&
						allBlankLines(moverDoc, mv.NewEnd, de.newHi) {
						spLo, spHi = de.newLo, de.newHi
					}
					de.addSplice(hunkSplice{
						newLo:   spLo,
						newHi:   spHi,
						repl:    nil,
						preConf: inheritedConf,
					})
				}
				*otherEdits = consumeEditsInside(*otherEdits, effS, effE)
				transported++
				return
			}

			destFollowedByContent := mv.NewEnd < moverDoc.NumLines() || (*moverEdits)[destEditIdx].baseHi < baseDoc.NumLines()
			spliceOrConflict := func(repl []byte, preConf int) {
				if destFollowedByContent && len(repl) > 0 && repl[len(repl)-1] != '\n' {
					var oursB, theirsB []byte
					if c.moverIsOurs {
						oursB, theirsB = moverBlock, repl
					} else {
						oursB, theirsB = repl, moverBlock
					}
					repl = appendConflictBlock(nil, oursB, theirsB, labels, eol)
					preConf++
				}
				(*moverEdits)[destEditIdx].addSplice(hunkSplice{
					newLo:   mv.NewStart,
					newHi:   mv.NewEnd,
					repl:    repl,
					preConf: preConf,
				})
			}

			if mv.Exact {
				spliceOrConflict(otherInPlace, inheritedConf)
				*otherEdits = consumeEditsInside(*otherEdits, effS, effE)
				transported++
				return
			}

			subBase := baseDoc.subDoc(S, E)
			subMover := moverDoc.subDoc(mv.NewStart, mv.NewEnd)
			sub := merge3SubDocs(subBase, subMover, mv.InnerSpans, baseBlock, moverBlock, otherInPlace, c.moverIsOurs, labels, eol, cfg, st)

			spliceOrConflict(sub.Merged, sub.Conflicts+inheritedConf)
			*otherEdits = consumeEditsInside(*otherEdits, effS, effE)
			transported++
		}

		for _, idx := range order {
			applyOne(active[idx])
		}
	}

	for i := range editsO {
		if editsO[i].replDirty {
			editsO[i].materializeRepl()
		}
	}
	for i := range editsT {
		if editsT[i].replDirty {
			editsT[i].materializeRepl()
		}
	}

	editsO = pruneNoOpPureInsertions(editsO)
	editsT = pruneNoOpPureInsertions(editsT)

	return editsO, editsT, transported
}

func allBlankLines(doc *Doc, lo, hi int) bool {
	if lo >= hi {
		return true
	}
	doc.ensureRangeMeta(lo, hi)
	for i := lo; i < hi; i++ {
		if (doc.lineFlags(i) & lineFlagBlank) == 0 {
			return false
		}
	}
	return true
}

func canonicalBlankWrapper(a, b []byte) []byte {
	if bytes.Equal(a, b) {
		return a
	}
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	if len(a) != len(b) {
		if len(a) < len(b) {
			return a
		}
		return b
	}
	if bytes.Compare(a, b) <= 0 {
		return a
	}
	return b
}

func pruneNoOpPureInsertions(edits []baseEdit) []baseEdit {
	out := edits[:0]
	for _, e := range edits {
		if e.baseLo == e.baseHi && len(e.repl) == 0 && e.preConf == 0 {
			continue
		}
		out = append(out, e)
	}
	return out
}

func findEditContainingNewRange(edits []baseEdit, nLo, nHi int) int {
	for i := range edits {
		if edits[i].newLo <= nLo && edits[i].newHi >= nHi {
			return i
		}
	}
	return -1
}

func expandContainedBlankBounds(baseDoc *Doc, edits []baseEdit, S, E int) (effS, effE int, ok bool) {
	effS, effE = S, E
	for _, e := range edits {
		if e.baseLo == e.baseHi {
			continue
		}
		if e.baseHi <= S || e.baseLo >= E {
			continue
		}
		if e.baseLo < S {
			for k := e.baseLo; k < S; k++ {
				if (baseDoc.lineFlags(k) & lineFlagBlank) == 0 {
					return S, E, false
				}
			}
			effS = min(effS, e.baseLo)
		}
		if e.baseHi > E {
			for k := E; k < e.baseHi; k++ {
				if (baseDoc.lineFlags(k) & lineFlagBlank) == 0 {
					return S, E, false
				}
			}
			effE = max(effE, e.baseHi)
		}
	}
	return effS, effE, true
}

func isEditInsideBlock(e baseEdit, effS, effE int) bool {
	if e.baseLo == e.baseHi {
		return e.baseLo > effS && e.baseLo < effE
	}
	return e.baseLo >= effS && e.baseHi <= effE
}

func reconstructOtherInPlace(baseDoc *Doc, edits []baseEdit, S, E, effS, effE int) ([]byte, bool, int) {
	hadEdits := false
	inheritedConf := 0
	estLen := len(baseDoc.RangeBytes(S, E))
	for i := range edits {
		if !isEditInsideBlock(edits[i], effS, effE) {
			continue
		}
		if edits[i].replDirty {
			edits[i].materializeRepl()
		}
		hadEdits = true
		inheritedConf += edits[i].preConf
		estLen += len(edits[i].repl)
	}
	if !hadEdits {
		return nil, false, 0
	}

	out := make([]byte, 0, estLen)
	cur := S
	for i := range edits {
		e := &edits[i]
		if !isEditInsideBlock(*e, effS, effE) {
			continue
		}
		clampedLo := max(S, min(E, e.baseLo))
		clampedHi := max(S, min(E, e.baseHi))
		if clampedLo > cur {
			out = append(out, baseDoc.RangeBytes(cur, clampedLo)...)
		}
		out = append(out, e.repl...)
		cur = clampedHi
	}
	if cur < E {
		out = append(out, baseDoc.RangeBytes(cur, E)...)
	}
	return out, true, inheritedConf
}

func consumeEditsInside(edits []baseEdit, effS, effE int) []baseEdit {
	kept := edits[:0]
	for _, e := range edits {
		if isEditInsideBlock(e, effS, effE) {
			continue
		}
		kept = append(kept, e)
	}
	return kept
}

type contributedHunk struct {
	baseLo      int
	baseHi      int
	sideDoc     *Doc
	sideLo      int
	sideHi      int
	hasSplices  bool
	splices     []hunkSplice
	clusterO    []baseEdit
	clusterT    []baseEdit
	isTokenMrg  bool
	alsoDoc     *Doc // set on coincident/token-merged hunks where both sides contributed
	alsoLo      int
	alsoHi      int
	outByteLo   int
	outByteHi   int
	oursBytes   []byte
	theirsBytes []byte
}

func sweepMergeEdits(
	baseDoc, oursDoc, theirsDoc *Doc,
	editsO, editsT, origEditsO, origEditsT []baseEdit,
	transported int,
	labels MergeLabels,
	eol string,
	cfg *diffConfig,
	verifyDecls bool,
) *MergeResult {
	if len(origEditsO) == 0 && len(editsO) > 0 {
		origEditsO = editsO
	}
	if len(origEditsT) == 0 && len(editsT) > 0 {
		origEditsT = editsT
	}
	res := &MergeResult{
		MovesTransported: transported,
	}
	baseTotalBytes := len(baseDoc.RangeBytes(0, baseDoc.NumLines()))
	estCap := baseTotalBytes
	for _, e := range editsO {
		estCap += len(e.repl) - len(baseDoc.RangeBytes(e.baseLo, e.baseHi))
	}
	for _, e := range editsT {
		estCap += len(e.repl) - len(baseDoc.RangeBytes(e.baseLo, e.baseHi))
	}
	if estCap < baseTotalBytes {
		estCap = baseTotalBytes
	}
	out := make([]byte, 0, estCap)
	var stackHunks [16]contributedHunk
	var hunks []contributedHunk
	var stackOutChunks [64]unchangedBaseChunk
	var outChunks []unchangedBaseChunk
	if verifyDecls && oursDoc != nil && theirsDoc != nil && len(editsO) > 0 && len(editsT) > 0 {
		if need := len(editsO) + len(editsT); need <= len(stackHunks) {
			hunks = stackHunks[:0]
		} else {
			hunks = make([]contributedHunk, 0, need)
		}
		outChunks = stackOutChunks[:0]
	} else {
		verifyDecls = false
	}
	appendBaseRange := func(lo, hi int) {
		if hi <= lo {
			return
		}
		if verifyDecls && hi-lo >= 32 {
			outChunks = append(outChunks, unchangedBaseChunk{
				baseLo:     lo,
				baseHi:     hi,
				targetByte: len(out),
			})
		}
		out = append(out, baseDoc.RangeBytes(lo, hi)...)
	}
	basePos := 0
	io, it := 0, 0

	for io < len(editsO) || it < len(editsT) {
		if it >= len(editsT) || (io < len(editsO) && editsStrictBefore(editsO[io], editsT[it])) {
			eo := editsO[io]
			if eo.baseLo > basePos {
				appendBaseRange(basePos, eo.baseLo)
			}
			if eo.baseHi < baseDoc.NumLines() && len(eo.repl) > 0 && eo.repl[len(eo.repl)-1] != '\n' {
				nextLine := baseDoc.RangeBytes(eo.baseHi, eo.baseHi+1)
				oursCand := append(bytes.Clone(eo.repl), nextLine...)
				theirsCand := baseDoc.RangeBytes(eo.baseLo, eo.baseHi+1)
				out = appendConflictBlock(out, oursCand, theirsCand, labels, eol)
				res.Conflicts += eo.preConf + 1
				basePos = eo.baseHi + 1
				io++
				continue
			}
			outLo := len(out)
			out = append(out, eo.repl...)
			outHi := len(out)
			res.Conflicts += eo.preConf
			if verifyDecls && eo.preConf == 0 {
				hunks = append(hunks, contributedHunk{
					baseLo:      eo.baseLo,
					baseHi:      eo.baseHi,
					sideDoc:     oursDoc,
					sideLo:      eo.newLo,
					sideHi:      eo.newHi,
					hasSplices:  len(eo.splices) > 0,
					splices:     eo.splices,
					outByteLo:   outLo,
					outByteHi:   outHi,
					oursBytes:   eo.repl,
					theirsBytes: baseDoc.RangeBytes(eo.baseLo, eo.baseHi),
				})
			}
			basePos = eo.baseHi
			io++
			continue
		}

		if io >= len(editsO) || editsStrictBefore(editsT[it], editsO[io]) {
			et := editsT[it]
			if et.baseLo > basePos {
				appendBaseRange(basePos, et.baseLo)
			}
			if et.baseHi < baseDoc.NumLines() && len(et.repl) > 0 && et.repl[len(et.repl)-1] != '\n' {
				nextLine := baseDoc.RangeBytes(et.baseHi, et.baseHi+1)
				oursCand := baseDoc.RangeBytes(et.baseLo, et.baseHi+1)
				theirsCand := append(bytes.Clone(et.repl), nextLine...)
				out = appendConflictBlock(out, oursCand, theirsCand, labels, eol)
				res.Conflicts += et.preConf + 1
				basePos = et.baseHi + 1
				it++
				continue
			}
			outLo := len(out)
			out = append(out, et.repl...)
			outHi := len(out)
			res.Conflicts += et.preConf
			if verifyDecls && et.preConf == 0 {
				hunks = append(hunks, contributedHunk{
					baseLo:      et.baseLo,
					baseHi:      et.baseHi,
					sideDoc:     theirsDoc,
					sideLo:      et.newLo,
					sideHi:      et.newHi,
					hasSplices:  len(et.splices) > 0,
					splices:     et.splices,
					outByteLo:   outLo,
					outByteHi:   outHi,
					oursBytes:   baseDoc.RangeBytes(et.baseLo, et.baseHi),
					theirsBytes: et.repl,
				})
			}
			basePos = et.baseHi
			it++
			continue
		}

		cLo := min(editsO[io].baseLo, editsT[it].baseLo)
		cHi := max(editsO[io].baseHi, editsT[it].baseHi)
		oStart, tStart := io, it
		io++
		it++
		for {
			expanded := false
			for io < len(editsO) && (editsO[io].baseLo < cHi || (editsO[io].baseLo == cHi && !lastEditEndsWithNewline(editsO[oStart:io], editsT[tStart:it])) || (editsO[io].baseLo == cHi && editsO[io].baseHi == cHi && cLo == cHi)) {
				cHi = max(cHi, editsO[io].baseHi)
				io++
				expanded = true
			}
			for it < len(editsT) && (editsT[it].baseLo < cHi || (editsT[it].baseLo == cHi && !lastEditEndsWithNewline(editsO[oStart:io], editsT[tStart:it])) || (editsT[it].baseLo == cHi && editsT[it].baseHi == cHi && cLo == cHi)) {
				cHi = max(cHi, editsT[it].baseHi)
				it++
				expanded = true
			}
			if !expanded {
				break
			}
		}

		if cLo > basePos {
			appendBaseRange(basePos, cLo)
		}

		subConf := 0
		for _, e := range editsO[oStart:io] {
			subConf += e.preConf
		}
		for _, e := range editsT[tStart:it] {
			subConf += e.preConf
		}

		oursSlice := materializeCluster(baseDoc, cLo, cHi, editsO[oStart:io])
		theirsSlice := materializeCluster(baseDoc, cLo, cHi, editsT[tStart:it])
		baseSlice := baseDoc.RangeBytes(cLo, cHi)

		if subConf == 0 && bytes.Equal(oursSlice, theirsSlice) {
			outLo := len(out)
			out = append(out, oursSlice...)
			outHi := len(out)
			if verifyDecls {
				sLo := editsO[oStart].newLo - (editsO[oStart].baseLo - cLo)
				sHi := editsO[io-1].newHi + (cHi - editsO[io-1].baseHi)
				aLo := editsT[tStart].newLo - (editsT[tStart].baseLo - cLo)
				aHi := editsT[it-1].newHi + (cHi - editsT[it-1].baseHi)
				hunks = append(hunks, contributedHunk{
					baseLo:      cLo,
					baseHi:      cHi,
					sideDoc:     oursDoc,
					sideLo:      sLo,
					sideHi:      sHi,
					alsoDoc:     theirsDoc,
					alsoLo:      aLo,
					alsoHi:      aHi,
					clusterO:    editsO[oStart:io],
					clusterT:    editsT[tStart:it],
					outByteLo:   outLo,
					outByteHi:   outHi,
					oursBytes:   oursSlice,
					theirsBytes: theirsSlice,
				})
			}
			basePos = cHi
			continue
		}

		if subConf == 0 && cfg.tokenMerge && cHi-cLo == 1 && isSingleLine(oursSlice) && isSingleLine(theirsSlice) {
			if tokMerged, ok := tryMergeSingleLineTokens(baseSlice, oursSlice, theirsSlice); ok {
				outLo := len(out)
				out = append(out, tokMerged...)
				outHi := len(out)
				res.TokensMerged++
				if verifyDecls {
					sLo := editsO[oStart].newLo - (editsO[oStart].baseLo - cLo)
					sHi := editsO[io-1].newHi + (cHi - editsO[io-1].baseHi)
					aLo := editsT[tStart].newLo - (editsT[tStart].baseLo - cLo)
					aHi := editsT[it-1].newHi + (cHi - editsT[it-1].baseHi)
					hunks = append(hunks, contributedHunk{
						baseLo:      cLo,
						baseHi:      cHi,
						sideDoc:     oursDoc,
						sideLo:      sLo,
						sideHi:      sHi,
						alsoDoc:     theirsDoc,
						alsoLo:      aLo,
						alsoHi:      aHi,
						clusterO:    editsO[oStart:io],
						clusterT:    editsT[tStart:it],
						isTokenMrg:  true,
						outByteLo:   outLo,
						outByteHi:   outHi,
						oursBytes:   oursSlice,
						theirsBytes: theirsSlice,
					})
				}
				basePos = cHi
				continue
			}
		}

		if subConf > 0 {
			// Avoid emitting nested `<<<<<<<` conflict markers inside an outer `<<<<<<<` block:
			// reconstruct `[cLo, cHi)` directly from un-spliced `origEditsO` / `origEditsT` when aligned.
			origSubO := sliceOrigEditsInSpan(origEditsO, cLo, cHi)
			origSubT := sliceOrigEditsInSpan(origEditsT, cLo, cHi)
			if origSubO != nil && origSubT != nil {
				oursSlice = materializeCluster(baseDoc, cLo, cHi, origSubO)
				theirsSlice = materializeCluster(baseDoc, cLo, cHi, origSubT)
				res.Conflicts++
			} else {
				res.Conflicts += subConf + 1
			}
		} else {
			res.Conflicts++
		}
		out = appendConflictBlock(out, oursSlice, theirsSlice, labels, eol)
		basePos = cHi
	}

	if basePos < baseDoc.NumLines() {
		appendBaseRange(basePos, baseDoc.NumLines())
	}
	var outTbl *declTable
	if verifyDecls && len(hunks) > 0 && !editsArePureIndentedReplacements(baseDoc, oursDoc, theirsDoc, origEditsO, origEditsT) {
		out, outTbl = enforceContributedHunkDecls(baseDoc, oursDoc, theirsDoc, origEditsO, origEditsT, out, outChunks, hunks, res, labels, eol)
	}
	if verifyDecls {
		out = enforceDeclarationReorderSafety(baseDoc, oursDoc, theirsDoc, editsO, editsT, origEditsO, origEditsT, out, outTbl, res, labels, eol, cfg)
	}
	res.Merged = out
	res.HasConflicts = res.Conflicts > 0
	return res
}

func sliceOrigEditsInSpan(orig []baseEdit, cLo, cHi int) []baseEdit {
	i := 0
	for i < len(orig) && orig[i].baseHi <= cLo && !(orig[i].baseLo == cLo && orig[i].baseHi == cLo) {
		i++
	}
	if i > 0 && orig[i-1].baseHi > cLo {
		return nil
	}
	j := i
	for j < len(orig) && orig[j].baseLo <= cHi && !(orig[j].baseLo == cHi && orig[j].baseHi > cHi) {
		if orig[j].baseLo < cLo || orig[j].baseHi > cHi {
			return nil
		}
		j++
	}
	return orig[i:j]
}

func lineBoundsAt(raw []byte, pos int) (start, end int) {
	if pos <= 0 {
		start = 0
	} else if raw[pos-1] == '\n' {
		start = pos
	} else if nl := bytes.LastIndexByte(raw[:pos], '\n'); nl >= 0 {
		start = nl + 1
	}
	if nl := bytes.IndexByte(raw[start:], '\n'); nl >= 0 {
		end = start + nl + 1
	} else {
		end = len(raw)
	}
	return start, end
}

func nextLineBounds(raw []byte, curEnd int) (start, end int, ok bool) {
	if curEnd >= len(raw) {
		return 0, 0, false
	}
	start = curEnd
	if nl := bytes.IndexByte(raw[start:], '\n'); nl >= 0 {
		end = start + nl + 1
	} else {
		end = len(raw)
	}
	return start, end, true
}

func isConflictMarkerLine(trim []byte) (kind int) {
	if bytes.HasPrefix(trim, []byte("<<<<<<< ")) {
		return 1
	}
	if bytes.Equal(trim, []byte("=======")) || bytes.HasPrefix(trim, []byte("||||||| ")) {
		return 2
	}
	if bytes.HasPrefix(trim, []byte(">>>>>>> ")) {
		return 3
	}
	return 0
}

func lineHasNoMultilineDelims(line []byte) bool {
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '`':
			return false
		case '/':
			if i+1 < len(line) && line[i+1] == '*' {
				return false
			}
		case '*':
			if i+1 < len(line) && line[i+1] == '/' {
				return false
			}
		case '"':
			if i+2 < len(line) && line[i+1] == '"' && line[i+2] == '"' {
				return false
			}
		case '\'':
			if i+2 < len(line) && line[i+1] == '\'' && line[i+2] == '\'' {
				return false
			}
		case '<':
			if i+7 < len(line) && bytes.HasPrefix(line[i:], []byte("<<<<<<< ")) {
				return false
			}
		}
	}
	return true
}

// editsArePureIndentedReplacements reports in O(|edited lines|) whether every edit on both sides
// replaces non-blank indented body lines (`indent > 0`) with >= 1 non-blank indented body lines
// containing zero multiline string/comment/conflict delimiters, zero column-0 changes, and zero
// intra-side relocated line hashes (which could swap bodies between duplicate-named `func init()` blocks).
// When true, all top-level declaration intervals across base, ours, theirs, and merged are provably invariant.
func editsArePureIndentedSingleSide(baseDoc, sideDoc *Doc, list []baseEdit) bool {
	var stackDel [32]uint64
	var delHashes []uint64
	var delSet map[uint64]bool
	multiEdit := len(list) > 1
	if multiEdit {
		delHashes = stackDel[:0]
	}
	for _, e := range list {
		if e.newHi <= e.newLo {
			return false // pure deletion could empty a Python body or delete attached comments
		}
		if multiEdit && e.baseHi > e.baseLo {
			baseDoc.ensureRangeMeta(e.baseLo, e.baseHi)
		}
		for ln := e.baseLo; ln < e.baseHi; ln++ {
			rawLn := baseDoc.LineBytes(ln)
			if len(rawLn) == 0 || (rawLn[0] != ' ' && rawLn[0] != '\t') || rawLn[len(rawLn)-1] != '\n' {
				return false
			}
			tr, _ := trimLineAndIndent(rawLn)
			if len(tr) == 0 || !lineHasNoMultilineDelims(rawLn) {
				return false
			}
			if multiEdit {
				h := baseDoc.lines[ln].hashExact
				if delSet != nil {
					delSet[h] = true
				} else if len(delHashes) < len(stackDel) {
					delHashes = append(delHashes, h)
				} else {
					delSet = make(map[uint64]bool, 64)
					for _, dh := range delHashes {
						delSet[dh] = true
					}
					delSet[h] = true
				}
			}
		}
		for ln := e.newLo; ln < e.newHi; ln++ {
			rawLn := sideDoc.LineBytes(ln)
			if len(rawLn) == 0 || (rawLn[0] != ' ' && rawLn[0] != '\t') || rawLn[len(rawLn)-1] != '\n' {
				return false
			}
			tr, _ := trimLineAndIndent(rawLn)
			if len(tr) == 0 || !lineHasNoMultilineDelims(rawLn) {
				return false
			}
		}
	}
	if multiEdit && (len(delHashes) > 0 || len(delSet) > 0) {
		for _, e := range list {
			sideDoc.ensureRangeMeta(e.newLo, e.newHi)
			for ln := e.newLo; ln < e.newHi; ln++ {
				h := sideDoc.lines[ln].hashExact
				if delSet != nil {
					if delSet[h] {
						return false
					}
				} else if slices.Contains(delHashes, h) {
					return false
				}
			}
		}
	}
	return true
}

func editsArePureIndentedReplacements(baseDoc, oursDoc, theirsDoc *Doc, origEditsO, origEditsT []baseEdit) bool {
	return editsArePureIndentedSingleSide(baseDoc, oursDoc, origEditsO) &&
		editsArePureIndentedSingleSide(baseDoc, theirsDoc, origEditsT)
}

func hasMultilineLexemes(raw []byte) bool {
	return simd.HasMultilineLexemes(raw)
}

func isPythonHeaderPrefix(trim []byte) bool {
	return bytes.HasPrefix(trim, []byte("def ")) ||
		bytes.HasPrefix(trim, []byte("async def ")) ||
		bytes.HasPrefix(trim, []byte("class ")) ||
		bytes.HasPrefix(trim, []byte("@"))
}

func isCPreprocessorDirective(trim []byte) bool {
	if len(trim) < 2 || trim[0] != '#' {
		return false
	}
	rest := bytes.TrimLeft(trim[1:], " \t")
	for _, kw := range []string{"include", "define", "undef", "ifdef", "ifndef", "if ", "if(", "elif", "else", "endif", "pragma", "error", "line"} {
		if bytes.HasPrefix(rest, []byte(kw)) {
			if kw == "if " || kw == "if(" {
				return true
			}
			if len(rest) == len(kw) || !isWordByte(rest[len(kw)]) {
				return true
			}
		}
	}
	return false
}

// isRustLifetimeAt reports whether line[i] ('\”) begins a Rust lifetime like `'a`, `'static`, or `'_`
// rather than a single-quoted character/string literal.
func isRustLifetimeAt(line []byte, i int) (end int, ok bool) {
	n := len(line)
	if i+1 >= n || !isASCIIIdentStart(line[i+1]) {
		return 0, false
	}
	end = i + 2
	for end < n && isWordByte(line[end]) {
		end++
	}
	if end < n && line[end] == '\'' {
		return 0, false // closed single-word literal `'a'` or `'foo'`
	}
	if i > 0 && (line[i-1] == '&' || line[i-1] == '<') {
		return end, true
	}
	// Check whether any unescaped closing `'` appears before EOL / `//` line comment.
	k := end
	foundQuote := -1
	for k < n {
		if line[k] == '/' && k+1 < n && line[k+1] == '/' {
			break
		}
		if line[k] == '\\' && k+1 < n {
			k += 2
			continue
		}
		if line[k] == '\'' {
			foundQuote = k
			break
		}
		k++
	}
	if foundQuote < 0 {
		return end, true
	}
	// Multiple lifetimes on one line (e.g. `where 'a: 'b` or `T: 'a + 'b`):
	if end < n && (line[end] == ':' || line[end] == ',' || line[end] == '>' || line[end] == '+') {
		return end, true
	}
	if foundQuote > 0 && (line[foundQuote-1] == '&' || line[foundQuote-1] == '<') {
		return end, true
	}
	if end < n && (line[end] == ' ' || line[end] == '\t') {
		rem := bytes.TrimLeft(line[end:], " \t")
		if bytes.HasPrefix(rem, []byte("+ '")) || bytes.HasPrefix(rem, []byte(": '")) || bytes.HasPrefix(rem, []byte("where ")) || bytes.HasPrefix(rem, []byte("{")) {
			return end, true
		}
	}
	return 0, false
}

// scanLineLex advances lexical state across a single line, stripping all comments and replacing
// string literal contents with empty quotes so inner punctuation never confuses delimiter tracking.
func scanLineLex(line []byte, mode lexMode, allowHashComment bool, dst []byte) (endMode lexMode, code []byte, pureCommentOrBlank, hadComment bool) {
	i := 0
	n := len(line)
	for i < n {
		switch mode {
		case lexBlockComment:
			hadComment = true
			idx := bytes.Index(line[i:], []byte("*/"))
			if idx < 0 {
				trimmed := bytes.TrimSpace(dst)
				return lexBlockComment, trimmed, len(trimmed) == 0, true
			}
			i += idx + 2
			mode = lexNormal
			dst = append(dst, ' ')
		case lexRawBacktick:
			idx := bytes.IndexByte(line[i:], '`')
			if idx < 0 {
				return lexRawBacktick, bytes.TrimSpace(dst), false, hadComment
			}
			i += idx + 1
			mode = lexNormal
			dst = append(dst, '"')
		case lexTripleDQ, lexTripleSQ:
			q := byte('"')
			if mode == lexTripleSQ {
				q = '\''
			}
			closed := false
			for i < n {
				if line[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if i+3 <= n && line[i] == q && line[i+1] == q && line[i+2] == q {
					i += 3
					mode = lexNormal
					dst = append(dst, '"')
					closed = true
					break
				}
				i++
			}
			if !closed {
				return mode, bytes.TrimSpace(dst), false, hadComment
			}
		case lexNormal:
			c := line[i]
			if c == '\r' || c == '\n' {
				i++
				continue
			}
			if c == '/' && i+1 < n {
				if line[i+1] == '/' {
					hadComment = true
					i = n
					continue
				}
				if line[i+1] == '*' {
					hadComment = true
					i += 2
					mode = lexBlockComment
					continue
				}
			}
			if c == '#' && (allowHashComment || i+1 >= n || line[i+1] != '[') {
				hadComment = true
				i = n
				continue
			}
			if c == '`' {
				dst = append(dst, '"')
				i++
				mode = lexRawBacktick
				continue
			}
			if c == '"' {
				if i+3 <= n && line[i+1] == '"' && line[i+2] == '"' {
					dst = append(dst, '"')
					i += 3
					mode = lexTripleDQ
					continue
				}
				dst = append(dst, '"', '"')
				i++
				for i < n {
					if line[i] == '\\' && i+1 < n {
						i += 2
						continue
					}
					if line[i] == '"' {
						i++
						break
					}
					i++
				}
				continue
			}
			if c == '\'' {
				if i+3 <= n && line[i+1] == '\'' && line[i+2] == '\'' {
					dst = append(dst, '"')
					i += 3
					mode = lexTripleSQ
					continue
				}
				if ltEnd, ok := isRustLifetimeAt(line, i); ok {
					dst = append(dst, line[i:ltEnd]...)
					i = ltEnd
					continue
				}
				dst = append(dst, '\'', '\'')
				i++
				for i < n {
					if line[i] == '\\' && i+1 < n {
						i += 2
						continue
					}
					if line[i] == '\'' {
						i++
						break
					}
					i++
				}
				continue
			}
			dst = append(dst, c)
			i++
		}
	}
	trimmed := bytes.TrimSpace(dst)
	return mode, trimmed, len(trimmed) == 0, hadComment
}

const (
	sbOrdinary  uint8 = 0
	sbOpenParen uint8 = 1
	sbClosParen uint8 = 2
	sbOpenBrack uint8 = 3
	sbClosBrack uint8 = 4
	sbReject    uint8 = 5
)

var simpleBraceCharTab = func() [256]uint8 {
	var t [256]uint8
	t['('] = sbOpenParen
	t[')'] = sbClosParen
	t['['] = sbOpenBrack
	t[']'] = sbClosBrack
	for _, c := range []byte{'/', '#', '"', '\'', '`', '{', '}', '<', '>'} {
		t[c] = sbReject
	}
	return t
}()

func isSimpleSingleLineBraceHeader(trim []byte) bool {
	// trim ends with '{'; verify balanced ()/[], zero inner '{'/'}', and no comments/quotes.
	pDepth, bDepth := 0, 0
	body := trim[:len(trim)-1]
	for _, c := range body {
		cls := simpleBraceCharTab[c]
		if cls == sbOrdinary {
			continue
		}
		switch cls {
		case sbOpenParen:
			pDepth++
		case sbClosParen:
			pDepth--
			if pDepth < 0 {
				return false
			}
		case sbOpenBrack:
			bDepth++
		case sbClosBrack:
			bDepth--
			if bDepth < 0 {
				return false
			}
		default:
			return false
		}
	}
	return pDepth == 0 && bDepth == 0
}

func hasMatchedKeywordPrefix(code []byte) bool {
	if len(code) < 3 {
		return false
	}
	for _, p := range topDeclByFirstByte[code[0]] {
		if bytes.HasPrefix(code, p) {
			return true
		}
	}
	return code[0] == 'i' && bytes.HasPrefix(code, []byte("import\t("))
}

func peekNextHeaderContinuation(raw []byte, afterEnd int) (startsWithBrace, startsWithWhereOrArrow, isCppBase bool) {
	var scratch [256]byte
	mode := lexNormal
	cur := afterEnd
	steps := 0
	for cur < len(raw) && steps < 16 {
		steps++
		ns, ne, ok := nextLineBounds(raw, cur)
		if !ok {
			break
		}
		cur = ne
		trim, indent := trimLineAndIndent(raw[ns:ne])
		if len(trim) == 0 && mode == lexNormal {
			continue
		}
		var code []byte
		var empty bool
		mode, code, empty, _ = scanLineLex(raw[ns:ne], mode, false, scratch[:0])
		if empty {
			continue
		}
		if indent == 0 && code[0] == '{' {
			return true, false, true
		}
		if bytes.HasPrefix(code, []byte("->")) || bytes.HasPrefix(code, []byte("=>")) {
			return false, true, false
		}
		if bytes.HasPrefix(code, []byte("where")) && (len(code) == 5 || !isWordByte(code[5])) {
			return false, true, false
		}
		// C++ inheritance continuation after `class Derived :`: e.g. `public Base {` (no `=` or `def `).
		if !bytes.Contains(code, []byte("=")) && !bytes.HasPrefix(code, []byte("def ")) &&
			(code[len(code)-1] == '{' || bytes.HasPrefix(code, []byte("public ")) || bytes.HasPrefix(code, []byte("private ")) || bytes.HasPrefix(code, []byte("protected ")) || bytes.HasPrefix(code, []byte("virtual "))) {
			return false, false, true
		}
		return false, false, false
	}
	return false, false, false
}

// buildDeclTable constructs a linear-time forward index of all top-level declarations in raw.
func buildDeclTable(raw []byte, doc *Doc, checkMultiLex bool) *declTable {
	return buildDeclTableWithBase(raw, doc, checkMultiLex, nil, nil, nil)
}

func buildDeclTableWithBase(raw []byte, doc *Doc, checkMultiLex bool, baseDoc *Doc, baseTbl *declTable, chunks []unchangedBaseChunk) *declTable {
	if len(raw) == 0 {
		return &declTable{raw: raw}
	}
	estDecls := max(8, len(raw)/340+16)
	if doc != nil {
		estDecls = max(8, doc.NumLines()/10+16)
	}
	if baseTbl != nil && len(baseTbl.decls)+16 > estDecls {
		estDecls = len(baseTbl.decls) + 16
	}
	multiLex := checkMultiLex && hasMultilineLexemes(raw)
	tbl := &declTable{
		raw:      raw,
		decls:    make([]declSpan, 0, min(estDecls, 16384)),
		multiLex: multiLex,
	}

	mode := lexNormal
	conflictDepth := 0
	pendingAttachByte := -1
	pendingAttachLine := -1
	decoratorDepth := 0
	curIdx := -1

	inHeader := false
	var hParen, hBrack, hAngle, hBrace, hSteps int
	var hSawBrace, hIsPy, hIsClass, hInWhere, hZeroCopy bool
	var hZeroSlice []byte
	var hStack [512]byte
	var hBuf []byte
	var codeScratch [256]byte

	advanceHeader := func(ls, le, lineIdx int, code []byte, codeIsZeroCopy bool) {
		d := &tbl.decls[curIdx]
		d.setHeaderEndLine(lineIdx + 1)
		d.endByte = uint32(le)
		d.endLine = int32(lineIdx + 1)
		hSteps++

		if lineIdx == int(d.declLine) {
			if kw, isPG := isParenGroupDecl(code); isPG {
				var pgID declIdentity
				switch kw {
				case "var":
					pgID = declIdentity{name: []byte("var(")}
				case "const":
					pgID = declIdentity{name: []byte("const(")}
				case "type":
					pgID = declIdentity{name: []byte("type(")}
				case "import":
					pgID = declIdentity{name: []byte("import(")}
				}
				tbl.storeSpanID(d, pgID)
				pDepth := 0
				for _, c := range code {
					if c == '(' {
						pDepth++
					} else if c == ')' && pDepth > 0 {
						pDepth--
					}
				}
				if pDepth > 0 {
					d.kind = declKindParenGroup
					d.setUnclosed(true)
				} else {
					d.kind = declKindSingleLine
					d.setUnclosed(false)
					curIdx = -1
				}
				inHeader = false
				return
			}
		}

		if hSteps == 1 && codeIsZeroCopy {
			hZeroCopy = true
			hZeroSlice = code
		} else if len(code) > 0 {
			if hZeroCopy {
				hBuf = append(hStack[:0], hZeroSlice...)
				hZeroCopy = false
			}
			if len(hBuf) > 0 && len(hBuf) < 2048 {
				hBuf = append(hBuf, ' ')
			}
			if len(hBuf) < 2048 {
				hBuf = append(hBuf, code...)
			}
		}

		var prevNonWS byte
		for i := 0; i < len(code); i++ {
			c := code[i]
			if c == ' ' || c == '\t' {
				continue
			}
			switch c {
			case '(':
				hParen++
			case ')':
				if hParen > 0 {
					hParen--
				}
			case '[':
				hBrack++
			case ']':
				if hBrack > 0 {
					hBrack--
				}
			case '<':
				if hParen == 0 && hBrack == 0 && hBrace == 0 {
					isOp := (i+1 < len(code) && (code[i+1] == '-' || code[i+1] == '=' || code[i+1] == '<')) ||
						(i > 0 && code[i-1] == '<')
					if !isOp && ((i > 0 && (isWordByte(code[i-1]) || code[i-1] == ']' || code[i-1] == ')')) || prevNonWS == '=') {
						hAngle++
					}
				}
			case '>':
				if hParen == 0 && hBrack == 0 && hBrace == 0 && hAngle > 0 {
					isArrowOrCmp := (i > 0 && (code[i-1] == '-' || code[i-1] == '=')) ||
						(i+1 < len(code) && code[i+1] == '=')
					if !isArrowOrCmp {
						hAngle--
					}
				}
			case '{':
				if hParen == 0 && hBrack == 0 && hAngle == 0 {
					hBrace++
					hSawBrace = true
				}
			case '}':
				if hParen == 0 && hBrack == 0 && hAngle == 0 && hBrace > 0 {
					hBrace--
				}
			}
			prevNonWS = c
		}

		if (mode != lexNormal || hParen > 0 || hBrack > 0 || hAngle > 0) && hSteps < 128 {
			inHeader = true
			return
		}
		if len(code) == 0 && hSteps < 128 {
			inHeader = true
			return
		}

		finalizeID := func() {
			if hZeroCopy {
				id := parseDeclIdentityCore(hZeroSlice, true)
				tbl.storeSpanID(d, id)
			} else {
				id := parseDeclIdentityCore(hBuf, true)
				tbl.storeSpanID(d, id)
			}
		}

		if hBrace > 0 {
			finalizeID()
			d.kind = declKindBrace
			d.setUnclosed(true)
			inHeader = false
			return
		}
		if hSawBrace && hBrace == 0 {
			if startsBrace, _, _ := peekNextHeaderContinuation(raw, le); startsBrace && hSteps < 128 {
				inHeader = true
				return
			}
			finalizeID()
			d.kind = declKindSingleLine
			d.setUnclosed(false)
			inHeader = false
			curIdx = -1
			return
		}

		last := byte(0)
		if len(code) > 0 {
			last = code[len(code)-1]
		}
		if last == ';' {
			if !d.hasKeywordPrefix() {
				tbl.decls = tbl.decls[:curIdx]
				curIdx = -1
				inHeader = false
				return
			}
			finalizeID()
			d.kind = declKindSingleLine
			d.setUnclosed(false)
			inHeader = false
			curIdx = -1
			return
		}
		if last == ':' {
			if hIsPy {
				finalizeID()
				d.kind = declKindIndent
				d.setUnclosed(true)
				inHeader = false
				return
			}
			if hIsClass {
				if _, _, isCpp := peekNextHeaderContinuation(raw, le); isCpp && hSteps < 128 {
					inHeader = true
					return
				}
				finalizeID()
				d.kind = declKindIndent
				d.setUnclosed(true)
				inHeader = false
				return
			}
			if hSteps < 128 {
				inHeader = true
				return
			}
		}
		if hInWhere && hSteps < 128 {
			inHeader = true
			return
		}
		if (last == ',' || last == '\\' || last == '=' ||
			bytes.HasSuffix(code, []byte("->")) || bytes.HasSuffix(code, []byte("=>"))) && hSteps < 128 {
			inHeader = true
			return
		}
		if startsBrace, startsCont, _ := peekNextHeaderContinuation(raw, le); (startsBrace || startsCont) && hSteps < 128 {
			if startsCont {
				// Could be `where` or `->` / `=>`
				ns, ne, ok := nextLineBounds(raw, le)
				for ok {
					nt, _ := trimLineAndIndent(raw[ns:ne])
					if len(nt) > 0 && !isDocCommentPrefix(nt) {
						if bytes.HasPrefix(nt, []byte("where")) && (len(nt) == 5 || !isWordByte(nt[5])) {
							hInWhere = true
						}
						break
					}
					ns, ne, ok = nextLineBounds(raw, ne)
				}
			}
			inHeader = true
			return
		}

		if !d.hasKeywordPrefix() {
			tbl.decls = tbl.decls[:curIdx]
			curIdx = -1
			inHeader = false
			return
		}
		finalizeID()
		d.kind = declKindSingleLine
		d.setUnclosed(false)
		inHeader = false
		curIdx = -1
	}

	startDecl := func(ls, le, lineIdx int, code []byte, codeIsZeroCopy bool) {
		attB, attL := ls, lineIdx
		if pendingAttachByte >= 0 {
			attB, attL = pendingAttachByte, pendingAttachLine
		}
		pendingAttachByte, pendingAttachLine = -1, -1

		if curIdx >= 0 {
			prev := &tbl.decls[curIdx]
			if prev.kind != declKindIndent && int(prev.endByte) > attB {
				prev.endByte = uint32(attB)
				prev.endLine = int32(attL)
			}
			prev.setUnclosed(false)
		}

		var fl uint8
		if hasMatchedKeywordPrefix(code) {
			fl |= declFlagHasKeywordPrefix
		}
		tbl.decls = append(tbl.decls, declSpan{
			attachByte:  uint32(attB),
			declByte:    uint32(ls),
			endByte:     uint32(le),
			attachLine:  int32(attL),
			declLine:    int32(lineIdx),
			endLine:     int32(lineIdx + 1),
			headerLines: 1,
			flags:       fl,
		})
		curIdx = len(tbl.decls) - 1
		hParen, hBrack, hAngle, hBrace, hSteps = 0, 0, 0, 0, 0
		hSawBrace, hInWhere, hZeroCopy = false, false, false
		hZeroSlice = nil
		hIsPy = bytes.HasPrefix(code, []byte("def ")) || bytes.HasPrefix(code, []byte("async def "))
		hIsClass = bytes.HasPrefix(code, []byte("class "))
		hBuf = hStack[:0]
		advanceHeader(ls, le, lineIdx, code, codeIsZeroCopy)
	}

	tryFastSingleLineBraceDecl := func(ls, le, lineIdx int, line []byte) bool {
		te := len(line)
		for te > 0 && (line[te-1] == '\n' || line[te-1] == '\r' || line[te-1] == ' ' || line[te-1] == '\t') {
			te--
		}
		if te <= 3 || line[te-1] != '{' {
			return false
		}
		trimFast := line[:te]
		var fastFuncName []byte
		if te > 6 && trimFast[0] == 'f' && string(trimFast[:5]) == "func " && isASCIIIdentStart(trimFast[5]) {
			end := 6
			for end < te && isWordByte(trimFast[end]) {
				end++
			}
			if !isSimpleSingleLineBraceHeader(trimFast[end:]) {
				return false
			}
			fastFuncName = trimFast[5:end]
		} else if !hasMatchedKeywordPrefix(trimFast) || !isSimpleSingleLineBraceHeader(trimFast) {
			return false
		}
		attB, attL := ls, lineIdx
		if pendingAttachByte >= 0 {
			attB, attL = pendingAttachByte, pendingAttachLine
		}
		pendingAttachByte, pendingAttachLine = -1, -1
		if curIdx >= 0 {
			prev := &tbl.decls[curIdx]
			if prev.kind != declKindIndent && int(prev.endByte) > attB {
				prev.endByte = uint32(attB)
				prev.endLine = int32(attL)
			}
			prev.setUnclosed(false)
		}
		var sp declSpan
		sp.attachByte = uint32(attB)
		sp.declByte = uint32(ls)
		sp.endByte = uint32(le)
		sp.attachLine = int32(attL)
		sp.declLine = int32(lineIdx)
		sp.endLine = int32(lineIdx + 1)
		sp.headerLines = 1
		sp.kind = declKindBrace
		sp.flags = declFlagUnclosed | declFlagHasKeywordPrefix
		if len(fastFuncName) > 0 && uint64(ls+5+len(fastFuncName)) < uint64(declArenaOffsetBit) && len(fastFuncName) <= 65535 {
			sp.miniHash = computeDeclMiniHash(declIdentity{name: fastFuncName})
			sp.nameOff = uint32(ls + 5)
			sp.nameLen = uint16(len(fastFuncName))
		} else {
			id := parseDeclIdentityCore(trimFast, true)
			tbl.storeSpanID(&sp, id)
		}
		tbl.decls = append(tbl.decls, sp)
		curIdx = len(tbl.decls) - 1
		return true
	}

	numLines := 0
	processLine := func(ls, le, lineIdx int) {
		numLines = lineIdx + 1
		line := raw[ls:le]

		// Fast path when the buffer contains zero raw/multiline strings, block comments, or conflict markers.
		if !multiLex && !inHeader && decoratorDepth == 0 {
			c0 := line[0]
			if c0 == '\t' || c0 == ' ' {
				if curIdx >= 0 && tbl.decls[curIdx].kind == declKindIndent {
					trim, _ := trimLineAndIndent(line)
					if len(trim) > 0 {
						tbl.decls[curIdx].endByte = uint32(le)
						tbl.decls[curIdx].endLine = int32(lineIdx + 1)
						pendingAttachByte, pendingAttachLine = -1, -1
					}
				} else if curIdx < 0 {
					trim, _ := trimLineAndIndent(line)
					if len(trim) > 0 {
						pendingAttachByte, pendingAttachLine = -1, -1
					}
				}
				return
			}
			if c0 == '\n' || (c0 == '\r' && (le-ls == 1 || (le-ls == 2 && line[1] == '\n'))) {
				pendingAttachByte, pendingAttachLine = -1, -1
				return
			}
			if c0 == '}' && curIdx >= 0 && tbl.decls[curIdx].kind == declKindBrace {
				if le-ls <= 3 && (le-ls == 1 || line[1] == '\n' || line[1] == '\r' || (line[1] == ';' && (le-ls == 2 || line[2] == '\n'))) {
					tbl.decls[curIdx].endByte = uint32(le)
					tbl.decls[curIdx].endLine = int32(lineIdx + 1)
					tbl.decls[curIdx].setUnclosed(false)
					curIdx = -1
					pendingAttachByte, pendingAttachLine = -1, -1
					return
				}
			}
			if c0 == '/' && le-ls >= 2 && line[1] == '/' {
				if curIdx < 0 {
					if pendingAttachByte < 0 {
						pendingAttachByte, pendingAttachLine = ls, lineIdx
					}
				}
				return
			}
			if c0 != '@' && c0 != '#' && c0 != ')' && c0 != '}' {
				if doc != nil {
					fl := doc.lineFlags(lineIdx)
					if (fl & lineFlagUncomputed) == 0 {
						if (fl & lineFlagTopDecl) == 0 {
							if curIdx < 0 {
								pendingAttachByte, pendingAttachLine = -1, -1
							} else if tbl.decls[curIdx].kind == declKindIndent {
								tbl.decls[curIdx].setUnclosed(false)
								curIdx = -1
								pendingAttachByte, pendingAttachLine = -1, -1
							}
							return
						}
						if tryFastSingleLineBraceDecl(ls, le, lineIdx, line) {
							return
						}
					}
				} else if tryFastSingleLineBraceDecl(ls, le, lineIdx, line) {
					return
				}
			}
		}

		trim, indent := trimLineAndIndent(line)
		if mode == lexNormal {
			if mk := isConflictMarkerLine(trim); mk != 0 {
				if mk == 1 {
					conflictDepth++
				} else if mk == 3 && conflictDepth > 0 {
					conflictDepth--
				}
				return
			}
			if conflictDepth > 0 {
				return
			}
		}

		startMode := mode
		allowHash := (curIdx >= 0 && tbl.decls[curIdx].kind == declKindIndent) ||
			(inHeader && (hIsPy || hIsClass)) ||
			(indent == 0 && isPythonHeaderPrefix(trim))
		var code []byte
		var pureCommentOrBlank, hadComment, codeIsZeroCopy bool
		if startMode == lexNormal && len(trim) > 0 && isCleanZeroCopyCode(trim) {
			code = trim
			codeIsZeroCopy = true
		} else {
			mode, code, pureCommentOrBlank, hadComment = scanLineLex(line, startMode, allowHash, codeScratch[:0])
		}

		if inHeader && curIdx >= 0 {
			advanceHeader(ls, le, lineIdx, code, codeIsZeroCopy)
			return
		}

		if decoratorDepth > 0 {
			decoratorDepth = updateBracketBalance(code, decoratorDepth)
			return
		}

		if startMode != lexNormal {
			// Continuation or closing line of a raw/multiline string or block comment.
			if startMode == lexBlockComment && curIdx < 0 && pureCommentOrBlank {
				// Remains part of pendingAttachByte if started at column 0.
			} else if curIdx >= 0 && tbl.decls[curIdx].kind == declKindIndent && len(trim) > 0 {
				// Multiline Python string inside an open Python `def`/`class` body extends its body even if interior lines hit column 0.
				tbl.decls[curIdx].endByte = uint32(le)
				tbl.decls[curIdx].endLine = int32(lineIdx + 1)
			} else if curIdx < 0 && !pureCommentOrBlank {
				pendingAttachByte, pendingAttachLine = -1, -1
			}
			return
		}

		if len(trim) == 0 {
			if mode == lexNormal {
				pendingAttachByte, pendingAttachLine = -1, -1
			}
			return
		}

		if indent > 0 {
			if curIdx >= 0 && tbl.decls[curIdx].kind == declKindIndent {
				tbl.decls[curIdx].endByte = uint32(le)
				tbl.decls[curIdx].endLine = int32(lineIdx + 1)
				pendingAttachByte, pendingAttachLine = -1, -1
			} else if curIdx < 0 {
				pendingAttachByte, pendingAttachLine = -1, -1
			}
			return
		}

		// indent == 0 && startMode == lexNormal && len(trim) > 0:
		if curIdx >= 0 {
			switch tbl.decls[curIdx].kind {
			case declKindBrace:
				if len(code) > 0 && code[0] == '}' {
					if code[len(code)-1] != '{' {
						tbl.decls[curIdx].endByte = uint32(le)
						tbl.decls[curIdx].endLine = int32(lineIdx + 1)
						tbl.decls[curIdx].setUnclosed(false)
						curIdx = -1
						pendingAttachByte, pendingAttachLine = -1, -1
					}
					return
				}
				if len(code) == 0 || !isTopLevelDecl(code) {
					return
				}
			case declKindParenGroup:
				if len(code) > 0 && code[0] == ')' {
					last := code[len(code)-1]
					if last != '{' && last != ':' {
						if startsBrace, _, _ := peekNextHeaderContinuation(raw, le); !startsBrace {
							tbl.decls[curIdx].endByte = uint32(le)
							tbl.decls[curIdx].endLine = int32(lineIdx + 1)
							tbl.decls[curIdx].setUnclosed(false)
							curIdx = -1
							pendingAttachByte, pendingAttachLine = -1, -1
							return
						}
					}
					return
				}
				if len(code) == 0 || !isTopLevelDecl(code) {
					return
				}
			case declKindIndent:
				// Column-0 Python `# comment` could either sit inside the body (if more indented lines follow)
				// or attach to the next top-level declaration (if a `def`/`class`/`@` follows).
				if pureCommentOrBlank && hadComment && trim[0] == '#' && !bytes.HasPrefix(trim, []byte("#[")) && !isCPreprocessorDirective(trim) {
					if pendingAttachByte < 0 {
						pendingAttachByte, pendingAttachLine = ls, lineIdx
					}
					return
				}
				tbl.decls[curIdx].setUnclosed(false)
				curIdx = -1
			}
		}

		// File-scope column-0 line (or new top-level decl closing an unclosed previous decl):
		if bytes.HasPrefix(trim, []byte("@")) || bytes.HasPrefix(trim, []byte("#[")) {
			if pendingAttachByte < 0 {
				pendingAttachByte, pendingAttachLine = ls, lineIdx
			}
			decoratorDepth = updateBracketBalance(code, 0)
			return
		}
		if pureCommentOrBlank && hadComment {
			if !isCPreprocessorDirective(trim) {
				if pendingAttachByte < 0 {
					pendingAttachByte, pendingAttachLine = ls, lineIdx
				}
			} else {
				pendingAttachByte, pendingAttachLine = -1, -1
			}
			return
		}
		if len(code) > 0 && isTopLevelDecl(code) {
			startDecl(ls, le, lineIdx, code, codeIsZeroCopy)
			return
		}
		pendingAttachByte, pendingAttachLine = -1, -1
	}

	canFastForward := baseDoc != nil && baseTbl != nil && !multiLex && !baseTbl.multiLex &&
		len(chunks) > 0 && uint64(len(raw)) < uint64(declArenaOffsetBit) && uint64(len(baseDoc.raw)) < uint64(declArenaOffsetBit)
	chunkIdx := 0
	activeChunkIdx := -1
	activeChunkTargetLine := 0

	tryFastForwardChunk := func(curByte, curLine int) (jumpedByte, jumpedLine int, ok bool) {
		if !canFastForward {
			return 0, 0, false
		}
		for chunkIdx < len(chunks) {
			ch := &chunks[chunkIdx]
			if curByte < ch.targetByte {
				return 0, 0, false
			}
			chBaseLo := baseDoc.lineStart(ch.baseLo)
			var chBaseHi int
			if ch.baseHi < baseDoc.NumLines() {
				chBaseHi = baseDoc.lineStart(ch.baseHi)
			} else {
				chBaseHi = len(baseDoc.raw)
			}
			chEndByte := ch.targetByte + (chBaseHi - chBaseLo)
			if curByte >= chEndByte {
				chunkIdx++
				continue
			}
			if activeChunkIdx != chunkIdx {
				if curByte != ch.targetByte {
					chunkIdx++
					continue
				}
				activeChunkIdx = chunkIdx
				activeChunkTargetLine = curLine
			}
			break
		}
		if chunkIdx >= len(chunks) || activeChunkIdx != chunkIdx {
			return 0, 0, false
		}
		if mode != lexNormal || conflictDepth != 0 || inHeader || decoratorDepth != 0 || pendingAttachByte >= 0 {
			return 0, 0, false
		}

		ch := &chunks[chunkIdx]
		lineDelta := activeChunkTargetLine - ch.baseLo
		curBaseLine := curLine - lineDelta
		if curBaseLine < ch.baseLo || curBaseLine >= ch.baseHi {
			return 0, 0, false
		}
		byteDelta := ch.targetByte - baseDoc.lineStart(ch.baseLo)
		if baseDoc.lineStart(curBaseLine)+byteDelta != curByte {
			return 0, 0, false
		}

		bStart := baseTbl.firstDeclOverlappingLines(curBaseLine, ch.baseHi)
		if bStart >= len(baseTbl.decls) || int(baseTbl.decls[bStart].attachLine) < curBaseLine {
			return 0, 0, false
		}

		stateSynced := false
		if curIdx < 0 {
			if curBaseLine == 0 {
				stateSynced = true
			} else if int(baseTbl.decls[bStart].attachLine) == curBaseLine {
				if bStart == 0 {
					stateSynced = true
				} else {
					prevB := &baseTbl.decls[bStart-1]
					if int(prevB.endLine) <= curBaseLine && !prevB.isUnclosed() && prevB.kind != declKindIndent {
						stateSynced = true
					}
				}
			} else if curBaseLine > ch.baseLo && bStart > 0 {
				prevB := &baseTbl.decls[bStart-1]
				if int(prevB.declLine) >= ch.baseLo && int(prevB.endLine) == curBaseLine && !prevB.isUnclosed() && prevB.kind != declKindIndent {
					stateSynced = true
				}
			}
		} else if tbl.decls[curIdx].kind == declKindIndent && curBaseLine > ch.baseLo && bStart > 0 {
			prevB := &baseTbl.decls[bStart-1]
			if int(prevB.declLine) >= ch.baseLo && int(prevB.endLine) == curBaseLine && !prevB.isUnclosed() && prevB.kind == declKindIndent {
				tbl.decls[curIdx].setUnclosed(false)
				curIdx = -1
				stateSynced = true
			}
		}
		if !stateSynced {
			return 0, 0, false
		}

		limitNonBrace := ch.baseHi - 16
		bEnd := bStart
		for bEnd < len(baseTbl.decls) {
			bd := &baseTbl.decls[bEnd]
			if bd.isUnclosed() {
				break
			}
			if bd.kind == declKindBrace {
				if int(bd.endLine) > ch.baseHi {
					break
				}
			} else if int(bd.endLine) > limitNonBrace {
				break
			}
			bEnd++
		}
		if bEnd <= bStart {
			return 0, 0, false
		}

		count := bEnd - bStart
		tbl.decls = slices.Grow(tbl.decls, count)
		if byteDelta == 0 && lineDelta == 0 && len(baseTbl.arena) == 0 {
			tbl.decls = append(tbl.decls, baseTbl.decls[bStart:bEnd]...)
		} else if len(baseTbl.arena) == 0 {
			oldLen := len(tbl.decls)
			tbl.decls = tbl.decls[:oldLen+count]
			dst := tbl.decls[oldLen : oldLen+count]
			src := baseTbl.decls[bStart:bEnd]
			lDelta32 := int32(lineDelta)
			for k := range count {
				sp := src[k]
				sp.attachByte = uint32(int(sp.attachByte) + byteDelta)
				sp.declByte = uint32(int(sp.declByte) + byteDelta)
				sp.endByte = uint32(int(sp.endByte) + byteDelta)
				sp.attachLine += lDelta32
				sp.declLine += lDelta32
				sp.endLine += lDelta32
				if sp.nameLen > 0 {
					sp.nameOff = uint32(int(sp.nameOff) + byteDelta)
				}
				if sp.recvLen > 0 {
					sp.recvOff = uint32(int(sp.recvOff) + byteDelta)
				}
				dst[k] = sp
			}
		} else {
			for bi := bStart; bi < bEnd; bi++ {
				sp := baseTbl.decls[bi]
				sp.attachByte = uint32(int(sp.attachByte) + byteDelta)
				sp.declByte = uint32(int(sp.declByte) + byteDelta)
				sp.endByte = uint32(int(sp.endByte) + byteDelta)
				sp.attachLine += int32(lineDelta)
				sp.declLine += int32(lineDelta)
				sp.endLine += int32(lineDelta)
				if sp.nameLen > 0 {
					if (sp.nameOff & declArenaOffsetBit) != 0 {
						aOff := int(sp.nameOff &^ declArenaOffsetBit)
						sp.nameOff, sp.nameLen = tbl.encodeIdentSlice(baseTbl.arena[aOff : aOff+int(sp.nameLen)])
					} else {
						sp.nameOff = uint32(int(sp.nameOff) + byteDelta)
					}
				}
				if sp.recvLen > 0 {
					if (sp.recvOff & declArenaOffsetBit) != 0 {
						aOff := int(sp.recvOff &^ declArenaOffsetBit)
						sp.recvOff, sp.recvLen = tbl.encodeIdentSlice(baseTbl.arena[aOff : aOff+int(sp.recvLen)])
					} else {
						sp.recvOff = uint32(int(sp.recvOff) + byteDelta)
					}
				}
				tbl.decls = append(tbl.decls, sp)
			}
		}

		lastCopied := &tbl.decls[len(tbl.decls)-1]
		if lastCopied.kind == declKindIndent {
			lastCopied.setUnclosed(true)
			curIdx = len(tbl.decls) - 1
		} else {
			curIdx = -1
		}
		resumeBaseLine := int(baseTbl.decls[bEnd-1].endLine)
		jumpedLine = resumeBaseLine + lineDelta
		if resumeBaseLine < baseDoc.NumLines() {
			jumpedByte = baseDoc.lineStart(resumeBaseLine) + byteDelta
		} else {
			jumpedByte = len(baseDoc.raw) + byteDelta
		}
		numLines = jumpedLine
		return jumpedByte, jumpedLine, true
	}

	if doc != nil {
		n := doc.NumLines()
		i := 0
		for i < n {
			ls, le := doc.lineBounds(i)
			if canFastForward {
				if _, jumpedLine, ok := tryFastForwardChunk(ls, i); ok {
					i = jumpedLine
					continue
				}
			}
			if !multiLex && !inHeader && decoratorDepth == 0 {
				if curIdx >= 0 && tbl.decls[curIdx].kind == declKindBrace {
					c0 := raw[ls]
					if c0 == '\t' || c0 == ' ' || c0 == '\n' || (c0 == '\r' && (le-ls == 1 || (le-ls == 2 && raw[ls+1] == '\n'))) {
						numLines = i + 1
						i++
						continue
					}
					if c0 == '}' && le-ls <= 3 && (le-ls == 1 || raw[ls+1] == '\n' || raw[ls+1] == '\r' || (raw[ls+1] == ';' && (le-ls == 2 || raw[ls+2] == '\n'))) {
						tbl.decls[curIdx].endByte = uint32(le)
						tbl.decls[curIdx].endLine = int32(i + 1)
						tbl.decls[curIdx].setUnclosed(false)
						curIdx = -1
						pendingAttachByte, pendingAttachLine = -1, -1
						numLines = i + 1
						i++
						continue
					}
				} else if curIdx < 0 {
					c0 := raw[ls]
					if c0 == '\n' || (c0 == '\r' && (le-ls == 1 || (le-ls == 2 && raw[ls+1] == '\n'))) {
						pendingAttachByte, pendingAttachLine = -1, -1
						numLines = i + 1
						i++
						continue
					}
					if c0 == '/' && le-ls >= 2 && raw[ls+1] == '/' {
						if pendingAttachByte < 0 {
							pendingAttachByte, pendingAttachLine = ls, i
						}
						numLines = i + 1
						i++
						continue
					}
				}
			}
			processLine(ls, le, i)
			i++
		}
	} else {
		lineStart := 0
		lineIdx := 0
		i := 0
		hi := len(raw)
		for i < hi {
			if canFastForward && i == lineStart {
				if jumpedEnd, jumpedLine, ok := tryFastForwardChunk(lineStart, lineIdx); ok {
					lineStart = jumpedEnd
					lineIdx = jumpedLine
					i = jumpedEnd
					continue
				}
			}
			if i+64 <= hi {
				nls := simd.NewlineMask64((*[64]byte)(raw[i : i+64]))
				jumped := false
				for nls != 0 {
					bit := bits.TrailingZeros64(nls)
					end := i + bit + 1
					processLine(lineStart, end, lineIdx)
					lineStart = end
					lineIdx++
					nls &= nls - 1
					if canFastForward {
						if jumpedEnd, jumpedLine, ok := tryFastForwardChunk(lineStart, lineIdx); ok {
							lineStart = jumpedEnd
							lineIdx = jumpedLine
							i = jumpedEnd
							jumped = true
							break
						}
					}
				}
				if !jumped {
					i += 64
				}
			} else {
				nls := simd.NewlineMaskTail(raw[i:hi])
				for nls != 0 {
					bit := bits.TrailingZeros64(nls)
					end := i + bit + 1
					processLine(lineStart, end, lineIdx)
					lineStart = end
					lineIdx++
					nls &= nls - 1
				}
				i = hi
			}
		}
		if lineStart < hi {
			processLine(lineStart, hi, lineIdx)
		}
	}

	if inHeader && curIdx >= 0 {
		if !tbl.decls[curIdx].hasKeywordPrefix() {
			tbl.decls = tbl.decls[:curIdx]
			curIdx = -1
		} else {
			d := &tbl.decls[curIdx]
			if hZeroCopy {
				id := parseDeclIdentityCore(hZeroSlice, true)
				tbl.storeSpanID(d, id)
			} else {
				id := parseDeclIdentityCore(hBuf, true)
				tbl.storeSpanID(d, id)
			}
			d.endByte = uint32(len(raw))
			d.endLine = int32(numLines)
			d.setUnclosed(true)
		}
	} else if curIdx >= 0 {
		d := &tbl.decls[curIdx]
		if d.kind == declKindBrace || d.kind == declKindParenGroup {
			d.endByte = uint32(len(raw))
			d.endLine = int32(numLines)
			d.setUnclosed(true)
		} else if d.kind == declKindIndent {
			d.setUnclosed(int(d.endLine) == numLines)
		}
	}

	return tbl
}

func (t *declTable) firstDeclOverlappingLines(lo, hi int) int {
	l, r := 0, len(t.decls)
	for l < r {
		mid := int(uint(l+r) >> 1)
		if int(t.decls[mid].endLine) <= lo {
			l = mid + 1
		} else {
			r = mid
		}
	}
	return l
}

// declIndexAtOffset returns the index of the declaration enclosing the line at byteOffset, or -1 if at file scope.
func (t *declTable) declIndexAtOffset(byteOffset int) int {
	if t == nil || len(t.decls) == 0 || byteOffset < 0 || byteOffset >= len(t.raw) {
		return -1
	}
	uOff := uint32(byteOffset)
	l, r := 0, len(t.decls)
	for l < r {
		mid := int(uint(l+r) >> 1)
		if t.decls[mid].endByte <= uOff {
			l = mid + 1
		} else {
			r = mid
		}
	}
	if l < len(t.decls) && t.decls[l].attachByte <= uOff && uOff < t.decls[l].endByte {
		return l
	}
	return -1
}

// declIndexBeforeGap returns the index of the declaration remaining open across inter-line gapOffset.
// If checkAttachedBelow is true (when attached doc-comments/decorators were deleted), a declaration starting
// directly at gapOffset (`d.attachByte == gapOffset`) is also returned.
func (t *declTable) declIndexBeforeGap(gapOffset int, checkAttachedBelow bool) int {
	if t == nil || len(t.decls) == 0 {
		return -1
	}
	if gapOffset < 0 {
		gapOffset = 0
	}
	if gapOffset > len(t.raw) {
		gapOffset = len(t.raw)
	}
	uGap := uint32(gapOffset)
	l, r := 0, len(t.decls)
	for l < r {
		mid := int(uint(l+r) >> 1)
		if t.decls[mid].endByte < uGap {
			l = mid + 1
		} else {
			r = mid
		}
	}
	for idx := max(0, l-1); idx < len(t.decls) && idx <= l+1; idx++ {
		d := &t.decls[idx]
		if d.attachByte < uGap && uGap < d.endByte {
			return idx
		}
		if uGap == d.endByte && d.endByte > d.attachByte {
			if d.isUnclosed() || d.kind == declKindIndent {
				return idx
			}
		}
		if checkAttachedBelow && d.attachByte == uGap {
			return idx
		}
	}
	return -1
}

type queriedDeclEntry struct {
	id       declIdentity
	miniHash uint16
}

type declVerifyCtx struct {
	baseDoc      *Doc
	oursDoc      *Doc
	theirsDoc    *Doc
	origEditsO   []baseEdit
	origEditsT   []baseEdit
	hunks        []contributedHunk
	baseTbl      *declTable
	oursTbl      *declTable
	theirsTbl    *declTable
	outTbl       *declTable
	baseOrds     []int
	oursOrds     []int
	theirsOrds   []int
	outOrds      []int
	baseCounts   map[string]int
	oursCounts   map[string]int
	thrsCounts   map[string]int
	outCounts    map[string]int
	countsLoaded bool
	dupsLoaded   bool
	qBits        [64]uint64
	queriedStack [64]queriedDeclEntry
	queriedDecls []queriedDeclEntry
}

func (ctx *declVerifyCtx) recordQueriedDecl(id declIdentity, mh uint16) {
	if ctx.dupsLoaded || id.empty() {
		return
	}
	word := mh >> 6
	bit := uint64(1) << uint(mh&63)
	if (ctx.qBits[word] & bit) != 0 {
		for i := range ctx.queriedDecls {
			if ctx.queriedDecls[i].miniHash == mh && ctx.queriedDecls[i].id.sameSymbol(id) {
				return
			}
		}
	} else {
		ctx.qBits[word] |= bit
	}
	ctx.queriedDecls = append(ctx.queriedDecls, queriedDeclEntry{
		id:       declIdentity{recv: id.recv, name: id.name},
		miniHash: mh,
	})
}

// anyQueriedDeclDuplicated checks in O(|decls|) using the 4096-bit qBits prefilter whether any
// declaration symbol actually enclosing a contributed hunk occurs >= 2 times in tbl.
func (ctx *declVerifyCtx) anyQueriedDeclDuplicated(tbl *declTable) bool {
	if tbl == nil || len(tbl.decls) < 2 || len(ctx.queriedDecls) == 0 {
		return false
	}
	nq := len(ctx.queriedDecls)
	if nq <= 64 {
		var counts [64]uint8
		for i := range tbl.decls {
			d := &tbl.decls[i]
			if d.isEmptyID() {
				continue
			}
			mh := d.miniHash
			if (ctx.qBits[mh>>6] & (uint64(1) << uint(mh&63))) == 0 {
				continue
			}
			id := tbl.spanIdentity(i)
			for q := range nq {
				if ctx.queriedDecls[q].miniHash == mh && ctx.queriedDecls[q].id.sameSymbol(id) {
					counts[q]++
					if counts[q] > 1 {
						return true
					}
					break
				}
			}
		}
		return false
	}
	counts := make([]uint8, nq)
	for i := range tbl.decls {
		d := &tbl.decls[i]
		if d.isEmptyID() {
			continue
		}
		mh := d.miniHash
		if (ctx.qBits[mh>>6] & (uint64(1) << uint(mh&63))) == 0 {
			continue
		}
		id := tbl.spanIdentity(i)
		for q := range nq {
			if ctx.queriedDecls[q].miniHash == mh && ctx.queriedDecls[q].id.sameSymbol(id) {
				counts[q]++
				if counts[q] > 1 {
					return true
				}
				break
			}
		}
	}
	return false
}

func countTableDecls(tbl *declTable) (map[string]int, bool) {
	counts := make(map[string]int, len(tbl.decls))
	hasDup := false
	var keyBuf [128]byte
	for i := range tbl.decls {
		if tbl.decls[i].isEmptyID() {
			continue
		}
		id := tbl.spanIdentity(i)
		k := makeDeclKey(id, keyBuf[:0])
		c := counts[k] + 1
		counts[k] = c
		if c > 1 {
			hasDup = true
		}
	}
	return counts, hasDup
}

func (ctx *declVerifyCtx) getSideTbl(doc *Doc) *declTable {
	if doc == ctx.oursDoc {
		if ctx.oursTbl == nil {
			ctx.oursTbl = ctx.oursDoc.getDeclTableFromBase(ctx.baseDoc, ctx.origEditsO)
		}
		return ctx.oursTbl
	}
	if ctx.theirsTbl == nil {
		ctx.theirsTbl = ctx.theirsDoc.getDeclTableFromBase(ctx.baseDoc, ctx.origEditsT)
	}
	return ctx.theirsTbl
}

func (ctx *declVerifyCtx) ensureCounts() {
	if ctx.countsLoaded {
		return
	}
	ctx.countsLoaded = true
	if ctx.baseTbl == nil {
		ctx.baseTbl = ctx.baseDoc.getDeclTable()
	}
	if ctx.oursTbl == nil {
		ctx.oursTbl = ctx.oursDoc.getDeclTableFromBase(ctx.baseDoc, ctx.origEditsO)
	}
	if ctx.theirsTbl == nil {
		ctx.theirsTbl = ctx.theirsDoc.getDeclTableFromBase(ctx.baseDoc, ctx.origEditsT)
	}
	ctx.baseCounts, _ = countTableDecls(ctx.baseTbl)
	ctx.oursCounts, _ = countTableDecls(ctx.oursTbl)
	ctx.thrsCounts, _ = countTableDecls(ctx.theirsTbl)
	ctx.outCounts, _ = countTableDecls(ctx.outTbl)
}

func newDeclVerifyCtx(baseDoc, oursDoc, theirsDoc *Doc, origEditsO, origEditsT []baseEdit, outRaw []byte, outChunks []unchangedBaseChunk, hunks []contributedHunk, res *MergeResult) *declVerifyCtx {
	baseCached := baseDoc.declTbl.Load()
	if baseCached == nil && len(outChunks) > 0 && baseDoc.isFullTopDoc() {
		baseCached = baseDoc.getDeclTable()
	}
	oursCached := oursDoc.declTbl.Load()
	thrsCached := theirsDoc.declTbl.Load()

	var outTbl *declTable
	if res.Conflicts == 0 && res.TokensMerged == 0 && baseCached != nil && !baseCached.multiLex {
		oursClean := (oursCached != nil && !oursCached.multiLex) || sideEditsHaveNoMultilineDelims(baseDoc, oursDoc, origEditsO)
		thrsClean := (thrsCached != nil && !thrsCached.multiLex) || sideEditsHaveNoMultilineDelims(baseDoc, theirsDoc, origEditsT)
		if oursClean && thrsClean {
			outTbl = buildDeclTableWithBase(outRaw, nil, false, baseDoc, baseCached, outChunks)
		}
	}
	if outTbl == nil {
		outTbl = buildDeclTable(outRaw, nil, true)
	}

	ctx := &declVerifyCtx{
		baseDoc:    baseDoc,
		oursDoc:    oursDoc,
		theirsDoc:  theirsDoc,
		origEditsO: origEditsO,
		origEditsT: origEditsT,
		hunks:      hunks,
		baseTbl:    baseCached,
		oursTbl:    oursCached,
		theirsTbl:  thrsCached,
		outTbl:     outTbl,
	}
	ctx.queriedDecls = ctx.queriedStack[:0]
	return ctx
}

func (ctx *declVerifyCtx) isDupKey(k string) bool {
	return ctx.baseCounts[k] > 1 || ctx.oursCounts[k] > 1 || ctx.thrsCounts[k] > 1 || ctx.outCounts[k] > 1
}

func mapHunkRelOffsetToSideByte(h *contributedHunk, relOff int) int {
	if h.sideDoc == nil || h.sideLo >= h.sideDoc.NumLines() {
		return -1
	}
	if !h.hasSplices {
		return h.sideDoc.lineStart(h.sideLo) + relOff
	}
	curRel := 0
	docCur := h.sideLo
	for _, sp := range h.splices {
		if sp.newLo > docCur {
			gapLen := len(h.sideDoc.RangeBytes(docCur, sp.newLo))
			if relOff < curRel+gapLen {
				return h.sideDoc.lineStart(docCur) + (relOff - curRel)
			}
			curRel += gapLen
		}
		spLen := len(sp.repl)
		if relOff < curRel+spLen {
			if sp.newLo < h.sideDoc.NumLines() {
				return h.sideDoc.lineStart(sp.newLo)
			}
			return -1
		}
		curRel += spLen
		if sp.newHi > docCur {
			docCur = sp.newHi
		}
	}
	if docCur < h.sideHi && docCur < h.sideDoc.NumLines() {
		return h.sideDoc.lineStart(docCur) + (relOff - curRel)
	}
	return -1
}

// or returns (-1, editIdx) if newLn lies inside origEdits[editIdx].
func mapNewLineToBase(newLn int, origEdits []baseEdit) (baseLn, editIdx int) {
	delta := 0
	for i := range origEdits {
		e := &origEdits[i]
		if newLn < e.newLo {
			return newLn - delta, -1
		}
		if newLn < e.newHi {
			return -1, i
		}
		delta += (e.newHi - e.newLo) - (e.baseHi - e.baseLo)
	}
	return newLn - delta, -1
}

func (ctx *declVerifyCtx) populateDuplicateOrdinals(hunks []contributedHunk) {
	ctx.dupsLoaded = true
	ctx.ensureCounts()
	ctx.baseOrds = make([]int, len(ctx.baseTbl.decls))
	ctx.oursOrds = make([]int, len(ctx.oursTbl.decls))
	ctx.theirsOrds = make([]int, len(ctx.theirsTbl.decls))
	ctx.outOrds = make([]int, len(ctx.outTbl.decls))

	var keyBuf [128]byte
	baseByDeclLine := make(map[int]int)
	baseIdxsByKey := make(map[string][]int)
	seqByKey := make(map[string]int)

	for i := range ctx.baseTbl.decls {
		d := &ctx.baseTbl.decls[i]
		if d.isEmptyID() {
			continue
		}
		id := ctx.baseTbl.spanIdentity(i)
		k := makeDeclKey(id, keyBuf[:0])
		if !ctx.isDupKey(k) {
			continue
		}
		seqByKey[k]++
		ctx.baseOrds[i] = seqByKey[k]
		baseByDeclLine[int(d.declLine)] = i
		baseIdxsByKey[k] = append(baseIdxsByKey[k], i)
	}

	baseAllHashesInDecl := make(map[int]map[uint64]bool)
	populateBaseDeclHashes := func(bi int) map[uint64]bool {
		if m, ok := baseAllHashesInDecl[bi]; ok {
			return m
		}
		bd := &ctx.baseTbl.decls[bi]
		lo, hi := int(bd.attachLine), int(bd.endLine)
		ctx.baseDoc.ensureRangeMeta(lo, hi)
		m := make(map[uint64]bool, max(4, hi-lo))
		for ln := lo; ln < hi; ln++ {
			if (ctx.baseDoc.lineFlags(ln) & lineFlagBlank) != 0 {
				continue
			}
			m[ctx.baseDoc.lines[ln].hashExact] = true
		}
		baseAllHashesInDecl[bi] = m
		return m
	}

	isTrivialBraceOrClose := func(tr []byte) bool {
		if len(tr) == 0 || len(tr) > 4 {
			return false
		}
		for _, b := range tr {
			if b != '{' && b != '}' && b != '(' && b != ')' && b != ',' && b != ';' {
				return false
			}
		}
		return true
	}

	assignSide := func(sideDoc *Doc, sideTbl *declTable, origEdits []baseEdit, dstOrds []int, sideTagBase int) map[int]bool {
		// Detect stationary-header content swaps or header delete+insert reorders among duplicate declarations of key k.
		deletedHashesFromBaseDecl := make(map[int]map[uint64]bool)
		deletedHeaderBaseLines := make(map[string][]int)
		insertedHeaderNewLines := make(map[string][]int)

		for _, e := range origEdits {
			if e.baseHi > e.baseLo {
				ctx.baseDoc.ensureRangeMeta(e.baseLo, e.baseHi)
				firstB := ctx.baseTbl.firstDeclOverlappingLines(e.baseLo, e.baseHi)
				for bi := firstB; bi < len(ctx.baseTbl.decls); bi++ {
					bd := &ctx.baseTbl.decls[bi]
					if int(bd.attachLine) >= e.baseHi {
						break
					}
					if ctx.baseOrds[bi] == 0 {
						continue
					}
					k := makeDeclKey(ctx.baseTbl.spanIdentity(bi), keyBuf[:0])
					if e.baseLo <= int(bd.declLine) && int(bd.declLine) < e.baseHi {
						deletedHeaderBaseLines[k] = append(deletedHeaderBaseLines[k], int(bd.declLine))
					}
					lo := max(e.baseLo, int(bd.attachLine))
					hi := min(e.baseHi, int(bd.endLine))
					for ln := lo; ln < hi; ln++ {
						fl := ctx.baseDoc.lineFlags(ln)
						if (fl & lineFlagBlank) != 0 {
							continue
						}
						tr := ctx.baseDoc.LineTrimmed(ln)
						if isTrivialBraceOrClose(tr) {
							continue
						}
						m := deletedHashesFromBaseDecl[bi]
						if m == nil {
							m = make(map[uint64]bool)
							deletedHashesFromBaseDecl[bi] = m
						}
						m[ctx.baseDoc.lines[ln].hashExact] = true
					}
				}
			}
			if e.newHi > e.newLo {
				firstS := sideTbl.firstDeclOverlappingLines(e.newLo, e.newHi)
				for si := firstS; si < len(sideTbl.decls); si++ {
					sd := &sideTbl.decls[si]
					if int(sd.attachLine) >= e.newHi {
						break
					}
					k := makeDeclKey(sideTbl.spanIdentity(si), keyBuf[:0])
					if ctx.isDupKey(k) && e.newLo <= int(sd.declLine) && int(sd.declLine) < e.newHi {
						insertedHeaderNewLines[k] = append(insertedHeaderNewLines[k], int(sd.declLine))
					}
				}
			}
		}

		alignedBySide := make([]int, len(sideTbl.decls))
		for i := range alignedBySide {
			alignedBySide[i] = -1
		}
		insertedHashesBySide := make(map[int]map[uint64]bool)

		for si := range sideTbl.decls {
			sd := &sideTbl.decls[si]
			if sd.isEmptyID() {
				continue
			}
			sdID := sideTbl.spanIdentity(si)
			k := makeDeclKey(sdID, keyBuf[:0])
			if !ctx.isDupKey(k) {
				continue
			}
			baseLn, editIdx := mapNewLineToBase(int(sd.declLine), origEdits)
			alignedBaseIdx := -1
			if editIdx < 0 {
				if bi, ok := baseByDeclLine[baseLn]; ok && ctx.baseTbl.spanIdentity(bi).sameSymbol(sdID) {
					alignedBaseIdx = bi
				}
			} else {
				// Allow in-place header edit alignment (e.g. `var _ = SIGDescribe("Old", ...)` -> `var _ = SIGDescribe("New", ...)`)
				// provided this edit replaces a single k-header in place without deleting/inserting extra k-headers across declarations.
				e := origEdits[editIdx]
				delInEdit := 0
				candBI := -1
				for _, bi := range baseIdxsByKey[k] {
					bd := &ctx.baseTbl.decls[bi]
					if e.baseLo <= int(bd.declLine) && int(bd.declLine) < e.baseHi {
						delInEdit++
						if e.baseHi < int(bd.endLine) {
							candBI = bi
						}
					}
				}
				insInEdit := 0
				for _, insLn := range insertedHeaderNewLines[k] {
					if e.newLo <= insLn && insLn < e.newHi {
						insInEdit++
					}
				}
				if delInEdit == 1 && insInEdit == 1 && candBI >= 0 {
					alignedBaseIdx = candBI
				}
			}
			alignedBySide[si] = alignedBaseIdx

			// Collect non-blank lines inserted into sd by origEdits.
			sideDoc.ensureRangeMeta(int(sd.attachLine), int(sd.endLine))
			for _, e := range origEdits {
				if e.newHi <= int(sd.attachLine) || e.newLo >= int(sd.endLine) {
					continue
				}
				lo := max(e.newLo, int(sd.attachLine))
				hi := min(e.newHi, int(sd.endLine))
				for ln := lo; ln < hi; ln++ {
					if (sideDoc.lineFlags(ln) & lineFlagBlank) != 0 {
						continue
					}
					if isTrivialBraceOrClose(sideDoc.LineTrimmed(ln)) {
						continue
					}
					m := insertedHashesBySide[si]
					if m == nil {
						m = make(map[uint64]bool)
						insertedHashesBySide[si] = m
					}
					m[sideDoc.lines[ln].hashExact] = true
				}
			}
		}

		// Map aligned base index -> side index for reciprocal swap checks.
		sideByBase := make(map[int]int, len(sideTbl.decls))
		for si, bi := range alignedBySide {
			if bi >= 0 {
				sideByBase[bi] = si
			}
		}

		swappedBaseIdxs := make(map[int]bool)
		nextFresh := sideTagBase
		for si := range sideTbl.decls {
			sd := &sideTbl.decls[si]
			if sd.isEmptyID() {
				continue
			}
			sdID := sideTbl.spanIdentity(si)
			k := makeDeclKey(sdID, keyBuf[:0])
			if !ctx.isDupKey(k) {
				continue
			}
			alignedBaseIdx := alignedBySide[si]

			if alignedBaseIdx >= 0 {
				contentSwapped := false
				if len(baseIdxsByKey[k]) > 1 {
					// 1. Check reciprocal unique-line exchange between alignedBaseIdx and another duplicate declaration otherBI of key k:
					insHere := insertedHashesBySide[si]
					if len(insHere) > 0 && len(deletedHashesFromBaseDecl[alignedBaseIdx]) > 0 {
						ownBaseHashes := populateBaseDeclHashes(alignedBaseIdx)
						for _, otherBI := range baseIdxsByKey[k] {
							if otherBI == alignedBaseIdx || len(deletedHashesFromBaseDecl[otherBI]) == 0 {
								continue
							}
							gotUniqueFromOther := false
							for h := range insHere {
								if deletedHashesFromBaseDecl[otherBI][h] && !ownBaseHashes[h] {
									gotUniqueFromOther = true
									break
								}
							}
							if !gotUniqueFromOther {
								continue
							}
							otherBaseHashes := populateBaseDeclHashes(otherBI)
							otherGotUniqueFromHere := false
							if otherSI, ok := sideByBase[otherBI]; ok {
								for h2 := range insertedHashesBySide[otherSI] {
									if deletedHashesFromBaseDecl[alignedBaseIdx][h2] && !otherBaseHashes[h2] {
										otherGotUniqueFromHere = true
										break
									}
								}
							} else {
								// otherBI's header was unaligned/deleted: check any unaligned k-declaration in sideTbl.
								for candSI, candBI := range alignedBySide {
									if candBI >= 0 || sideTbl.decls[candSI].isEmptyID() || !sideTbl.spanIdentity(candSI).sameSymbol(sdID) {
										continue
									}
									for h2 := range insertedHashesBySide[candSI] {
										if deletedHashesFromBaseDecl[alignedBaseIdx][h2] && !otherBaseHashes[h2] {
											otherGotUniqueFromHere = true
											break
										}
									}
									if otherGotUniqueFromHere {
										break
									}
								}
							}
							if otherGotUniqueFromHere {
								contentSwapped = true
								break
							}
						}
					}

					// 2. Check whether a k-header was deleted on one side of alignedBaseIdx and inserted on the opposite side (header crossed over alignedBaseIdx):
					if !contentSwapped && len(deletedHeaderBaseLines[k]) > 0 && len(insertedHeaderNewLines[k]) > 0 {
						baseDeclLn := int(ctx.baseTbl.decls[alignedBaseIdx].declLine)
						sideDeclLn := int(sd.declLine)
						delBefore, delAfter := 0, 0
						for _, dLn := range deletedHeaderBaseLines[k] {
							if dLn < baseDeclLn {
								delBefore++
							} else if dLn > baseDeclLn {
								delAfter++
							}
						}
						insBefore, insAfter := 0, 0
						for _, iLn := range insertedHeaderNewLines[k] {
							if iLn < sideDeclLn {
								insBefore++
							} else if iLn > sideDeclLn {
								insAfter++
							}
						}
						if (delBefore > 0 && insAfter > 0) || (delAfter > 0 && insBefore > 0) {
							contentSwapped = true
						}
					}
				}
				if contentSwapped {
					swappedBaseIdxs[alignedBaseIdx] = true
					nextFresh++
					dstOrds[si] = nextFresh
					continue
				}
				dstOrds[si] = ctx.baseOrds[alignedBaseIdx]
				continue
			}

			nextFresh++
			dstOrds[si] = nextFresh
		}
		return swappedBaseIdxs
	}

	swappedO := assignSide(ctx.oursDoc, ctx.oursTbl, ctx.origEditsO, ctx.oursOrds, 1_000_000)
	swappedT := assignSide(ctx.theirsDoc, ctx.theirsTbl, ctx.origEditsT, ctx.theirsOrds, 2_000_000)

	// Map each duplicate-key declaration in outTbl back to either its contributing hunk's side declaration or its unchanged baseDoc declaration.
	nextOutFresh := 3_000_000
	hIdx := 0
	outDelta := 0
	for oi := range ctx.outTbl.decls {
		od := &ctx.outTbl.decls[oi]
		if od.isEmptyID() {
			continue
		}
		odID := ctx.outTbl.spanIdentity(oi)
		k := makeDeclKey(odID, keyBuf[:0])
		if !ctx.isDupKey(k) {
			continue
		}
		odDeclByte := int(od.declByte)
		for hIdx < len(hunks) && hunks[hIdx].outByteHi <= odDeclByte {
			baseBytesLen := len(ctx.baseDoc.RangeBytes(hunks[hIdx].baseLo, hunks[hIdx].baseHi))
			outDelta += (hunks[hIdx].outByteHi - hunks[hIdx].outByteLo) - baseBytesLen
			hIdx++
		}
		if hIdx < len(hunks) && hunks[hIdx].outByteLo <= odDeclByte && odDeclByte < hunks[hIdx].outByteHi {
			h := &hunks[hIdx]
			relOff := odDeclByte - h.outByteLo
			var sTbl *declTable
			var sOrds []int
			sByte := -1
			if h.sideDoc == ctx.oursDoc && h.sideLo < ctx.oursDoc.NumLines() {
				sTbl, sOrds = ctx.oursTbl, ctx.oursOrds
				sByte = mapHunkRelOffsetToSideByte(h, relOff)
			} else if h.sideDoc == ctx.theirsDoc && h.sideLo < ctx.theirsDoc.NumLines() {
				sTbl, sOrds = ctx.theirsTbl, ctx.theirsOrds
				sByte = mapHunkRelOffsetToSideByte(h, relOff)
			}
			if sTbl != nil && sByte >= 0 && sByte < len(sTbl.raw) {
				if si := sTbl.declIndexAtOffset(sByte); si >= 0 && sTbl.spanIdentity(si).sameSymbol(odID) {
					ctx.outOrds[oi] = sOrds[si]
					continue
				}
			}
			nextOutFresh++
			ctx.outOrds[oi] = nextOutFresh
			continue
		}

		baseByte := odDeclByte - outDelta
		if bi := ctx.baseTbl.declIndexAtOffset(baseByte); bi >= 0 && ctx.baseTbl.spanIdentity(bi).sameSymbol(odID) {
			if swappedO[bi] || swappedT[bi] {
				nextOutFresh++
				ord := nextOutFresh
				if swappedO[bi] {
					for si := range ctx.oursTbl.decls {
						if ctx.oursOrds[si] > 1_000_000 && ctx.oursTbl.spanIdentity(si).sameSymbol(odID) {
							bLn, eIdx := mapNewLineToBase(int(ctx.oursTbl.decls[si].declLine), ctx.origEditsO)
							if eIdx < 0 && baseByDeclLine[bLn] == bi {
								ord = ctx.oursOrds[si]
								break
							}
						}
					}
				} else if swappedT[bi] {
					for si := range ctx.theirsTbl.decls {
						if ctx.theirsOrds[si] > 2_000_000 && ctx.theirsTbl.spanIdentity(si).sameSymbol(odID) {
							bLn, eIdx := mapNewLineToBase(int(ctx.theirsTbl.decls[si].declLine), ctx.origEditsT)
							if eIdx < 0 && baseByDeclLine[bLn] == bi {
								ord = ctx.theirsOrds[si]
								break
							}
						}
					}
				}
				ctx.outOrds[oi] = ord
				continue
			}
			ctx.outOrds[oi] = ctx.baseOrds[bi]
			continue
		}
		nextOutFresh++
		ctx.outOrds[oi] = nextOutFresh
	}
}

func (ctx *declVerifyCtx) idWithOrd(tbl *declTable, idx int) declIdentity {
	if tbl == nil || idx < 0 || idx >= len(tbl.decls) {
		return declIdentity{}
	}
	id := tbl.spanIdentity(idx)
	ctx.recordQueriedDecl(id, tbl.decls[idx].miniHash)
	switch tbl {
	case ctx.baseTbl:
		if ctx.baseOrds != nil {
			id.ord = ctx.baseOrds[idx]
		}
	case ctx.oursTbl:
		if ctx.oursOrds != nil {
			id.ord = ctx.oursOrds[idx]
		}
	case ctx.theirsTbl:
		if ctx.theirsOrds != nil {
			id.ord = ctx.theirsOrds[idx]
		}
	case ctx.outTbl:
		if ctx.outOrds != nil {
			id.ord = ctx.outOrds[idx]
		}
	}
	return id
}

// isLegitimateInPlaceRename reports whether sideDecl -> outDecl on hunk h is a clean in-place rename
// of the exact same unique base declaration by the opposite branch (not a twin-function swap or delete+replace).
func (ctx *declVerifyCtx) isLegitimateInPlaceRename(sideDoc *Doc, sideDecl, outDecl declIdentity, outIdx int, h *contributedHunk) bool {
	if sideDecl.empty() || outDecl.empty() || sideDecl.ord != 0 || outDecl.ord != 0 || outIdx < 0 {
		return false
	}
	ctx.ensureCounts()
	var keyBuf [128]byte
	kSide := makeDeclKey(sideDecl, keyBuf[:0])
	kOut := makeDeclKey(outDecl, keyBuf[:0])

	var sideCounts, otherCounts map[string]int
	var otherOrigEdits []baseEdit
	if sideDoc == ctx.oursDoc {
		sideCounts, otherCounts, otherOrigEdits = ctx.oursCounts, ctx.thrsCounts, ctx.origEditsT
	} else {
		sideCounts, otherCounts, otherOrigEdits = ctx.thrsCounts, ctx.oursCounts, ctx.origEditsO
	}
	if ctx.baseCounts[kSide] != 1 || sideCounts[kSide] != 1 || otherCounts[kSide] != 0 || ctx.outCounts[kSide] != 0 {
		return false
	}
	if ctx.baseCounts[kOut] != 0 || sideCounts[kOut] != 0 || otherCounts[kOut] != 1 || ctx.outCounts[kOut] != 1 {
		return false
	}

	baseIdx := -1
	for i := range ctx.baseTbl.decls {
		if ctx.baseTbl.spanIdentity(i).sameSymbol(sideDecl) {
			baseIdx = i
			break
		}
	}
	if baseIdx < 0 {
		return false
	}
	dBase := &ctx.baseTbl.decls[baseIdx]
	if h.baseLo < int(dBase.attachLine) || h.baseHi > int(dBase.endLine) || (h.baseLo == h.baseHi && h.baseLo == int(dBase.endLine) && dBase.kind != declKindIndent && !dBase.isUnclosed()) {
		return false
	}

	renamedHeaderInPlace := false
	for _, e := range otherOrigEdits {
		if e.baseLo <= int(dBase.declLine) && int(dBase.declLine) < e.baseHi {
			if e.baseHi < int(dBase.endLine) {
				renamedHeaderInPlace = true
			}
			break
		}
	}
	return renamedHeaderInPlace
}

func (ctx *declVerifyCtx) declMatchesOrRenamed(sideDoc *Doc, sideTbl *declTable, sideIdx, outIdx int, h *contributedHunk) bool {
	sd := ctx.idWithOrd(sideTbl, sideIdx)
	od := ctx.idWithOrd(ctx.outTbl, outIdx)
	if sd.equal(od) {
		return true
	}
	return ctx.isLegitimateInPlaceRename(sideDoc, sd, od, outIdx, h)
}

func (ctx *declVerifyCtx) sameByteRangeDeclsMatch(sideDoc *Doc, sideTbl *declTable, sideByteLo, sideByteHi, outByteLo, outByteHi int, h *contributedHunk) bool {
	if sideByteHi <= sideByteLo || outByteHi <= outByteLo {
		return true
	}
	sideRaw := sideTbl.raw
	outRaw := ctx.outTbl.raw
	sCur, oCur := sideByteLo, outByteLo
	linesChecked := 0
	firstNonBlankChecked := false
	var lastNonBlankS, lastNonBlankO int = -1, -1
	var lastS, lastO int = sideByteLo, outByteLo

	for sCur < sideByteHi && oCur < outByteHi {
		_, sEnd := lineBoundsAt(sideRaw, sCur)
		_, oEnd := lineBoundsAt(outRaw, oCur)
		trim, _ := trimLineAndIndent(sideRaw[sCur:min(sEnd, sideByteHi)])
		isNonBlank := len(trim) > 0

		checkNow := linesChecked < 16 || (isNonBlank && !firstNonBlankChecked)
		if checkNow {
			if isNonBlank {
				firstNonBlankChecked = true
			}
			if !ctx.declMatchesOrRenamed(sideDoc, sideTbl, sideTbl.declIndexAtOffset(sCur), ctx.outTbl.declIndexAtOffset(oCur), h) {
				return false
			}
		} else if isNonBlank {
			lastNonBlankS, lastNonBlankO = sCur, oCur
		}
		lastS, lastO = sCur, oCur
		linesChecked++
		sCur = sEnd
		oCur = oEnd
	}
	if lastNonBlankS >= 0 {
		if !ctx.declMatchesOrRenamed(sideDoc, sideTbl, sideTbl.declIndexAtOffset(lastNonBlankS), ctx.outTbl.declIndexAtOffset(lastNonBlankO), h) {
			return false
		}
	}
	if linesChecked > 16 {
		if !ctx.declMatchesOrRenamed(sideDoc, sideTbl, sideTbl.declIndexAtOffset(lastS), ctx.outTbl.declIndexAtOffset(lastO), h) {
			return false
		}
	}
	return true
}

func (ctx *declVerifyCtx) baseDeletionWasAttachedPrefix(baseLo, baseHi int) bool {
	if baseLo >= baseHi {
		return false
	}
	if ctx.baseTbl == nil {
		ctx.baseTbl = ctx.baseDoc.getDeclTable()
	}
	first := ctx.baseTbl.firstDeclOverlappingLines(baseLo, baseHi)
	for i := first; i < len(ctx.baseTbl.decls); i++ {
		d := &ctx.baseTbl.decls[i]
		if int(d.attachLine) >= baseHi {
			break
		}
		if baseLo >= int(d.attachLine) && baseHi <= int(d.declLine) {
			return true
		}
	}
	return false
}

func (ctx *declVerifyCtx) pureDeletionPreservesEnclosingDecl(sideDoc *Doc, sideTbl *declTable, sideLo, outByteLo int, h *contributedHunk) bool {
	var sideGap int
	if sideLo < sideDoc.NumLines() {
		sideGap = sideDoc.lineStart(sideLo)
	} else {
		sideGap = len(sideDoc.raw)
	}
	checkAttached := ctx.baseDeletionWasAttachedPrefix(h.baseLo, h.baseHi)
	sIdx := sideTbl.declIndexBeforeGap(sideGap, checkAttached)
	oIdx := ctx.outTbl.declIndexBeforeGap(outByteLo, checkAttached)
	return ctx.declMatchesOrRenamed(sideDoc, sideTbl, sIdx, oIdx, h)
}

func (ctx *declVerifyCtx) verifySingleSideEditDecls(sideDoc *Doc, sideTbl *declTable, sideLo, sideHi int, hasSplices bool, splices []hunkSplice, outByteLo, outByteHi int, h *contributedHunk) bool {
	outRaw := ctx.outTbl.raw
	if sideLo == sideHi && outByteLo == outByteHi {
		if h.baseLo >= h.baseHi {
			return true
		}
		return ctx.pureDeletionPreservesEnclosingDecl(sideDoc, sideTbl, sideLo, outByteLo, h)
	}
	if hasSplices {
		outCur := outByteLo
		docCur := sideLo
		for _, sp := range splices {
			if sp.newLo > docCur {
				gapBytes := sideDoc.RangeBytes(docCur, sp.newLo)
				sByteLo := sideDoc.lineStart(docCur)
				if !ctx.sameByteRangeDeclsMatch(sideDoc, sideTbl, sByteLo, sByteLo+len(gapBytes), outCur, outCur+len(gapBytes), h) {
					return false
				}
				outCur += len(gapBytes)
			}
			if sp.preConf == 0 && len(sp.repl) > 0 && sp.newHi > sp.newLo {
				sLine := sp.newLo
				sideDoc.ensureRangeMeta(sp.newLo, sp.newHi)
				for sLine < sp.newHi && (sideDoc.lineFlags(sLine)&lineFlagBlank) != 0 {
					sLine++
				}
				oPos := outCur
				oLimit := outCur + len(sp.repl)
				for oPos < oLimit {
					_, oEnd := lineBoundsAt(outRaw, oPos)
					tr, _ := trimLineAndIndent(outRaw[oPos:min(oEnd, oLimit)])
					if len(tr) > 0 {
						break
					}
					oPos = oEnd
				}
				if sLine < sp.newHi && oPos < oLimit {
					sIdx := sideTbl.declIndexAtOffset(sideDoc.lineStart(sLine))
					oIdx := ctx.outTbl.declIndexAtOffset(oPos)
					if !ctx.declMatchesOrRenamed(sideDoc, sideTbl, sIdx, oIdx, h) {
						return false
					}
				}
			}
			outCur += len(sp.repl)
			if sp.newHi > docCur {
				docCur = sp.newHi
			}
		}
		if docCur < sideHi {
			gapBytes := sideDoc.RangeBytes(docCur, sideHi)
			sByteLo := sideDoc.lineStart(docCur)
			if !ctx.sameByteRangeDeclsMatch(sideDoc, sideTbl, sByteLo, sByteLo+len(gapBytes), outCur, outCur+len(gapBytes), h) {
				return false
			}
		}
		return true
	}
	if sideHi > sideLo {
		sByteLo := sideDoc.lineStart(sideLo)
		sByteHi := sByteLo + len(sideDoc.RangeBytes(sideLo, sideHi))
		if !ctx.sameByteRangeDeclsMatch(sideDoc, sideTbl, sByteLo, sByteHi, outByteLo, outByteHi, h) {
			return false
		}
	}
	return true
}

func (ctx *declVerifyCtx) verifyClusterEditsDecls(sideDoc *Doc, sideTbl *declTable, cLo, cHi int, edits []baseEdit, outByteLo int, h *contributedHunk) bool {
	outCur := outByteLo
	baseCur := cLo
	for i := range edits {
		e := &edits[i]
		if e.baseLo > baseCur {
			eqLen := len(ctx.baseDoc.RangeBytes(baseCur, e.baseLo))
			eqNewLo := e.newLo - (e.baseLo - baseCur)
			if eqNewLo >= 0 && eqNewLo < sideDoc.NumLines() {
				sByteLo := sideDoc.lineStart(eqNewLo)
				if !ctx.sameByteRangeDeclsMatch(sideDoc, sideTbl, sByteLo, sByteLo+eqLen, outCur, outCur+eqLen, h) {
					return false
				}
			}
			outCur += eqLen
		}
		subH := *h
		subH.baseLo = e.baseLo
		subH.baseHi = e.baseHi
		if !ctx.verifySingleSideEditDecls(sideDoc, sideTbl, e.newLo, e.newHi, len(e.splices) > 0, e.splices, outCur, outCur+len(e.repl), &subH) {
			return false
		}
		outCur += len(e.repl)
		baseCur = e.baseHi
	}
	if baseCur < cHi && len(edits) > 0 {
		last := edits[len(edits)-1]
		eqLen := len(ctx.baseDoc.RangeBytes(baseCur, cHi))
		if last.newHi < sideDoc.NumLines() {
			sByteLo := sideDoc.lineStart(last.newHi)
			if !ctx.sameByteRangeDeclsMatch(sideDoc, sideTbl, sByteLo, sByteLo+eqLen, outCur, outCur+eqLen, h) {
				return false
			}
		}
	}
	return true
}

func (ctx *declVerifyCtx) hunkPreservesEnclosingDecl(h *contributedHunk, oursPureBase, theirsPureBase bool) bool {
	// When an unindexed branch only made pure indented body replacements (andbaseTbl is already cached),
	// its enclosing declaration on any direct non-spliced hunk equals baseTbl at h.baseLo without scanning 40k lines.
	if !ctx.dupsLoaded && !h.isTokenMrg && len(h.clusterO) == 0 && len(h.clusterT) == 0 && !h.hasSplices && h.alsoDoc == nil &&
		ctx.baseTbl != nil && h.baseHi > h.baseLo && h.sideHi > h.sideLo {
		isPure := (h.sideDoc == ctx.oursDoc && oursPureBase && ctx.oursTbl == nil) ||
			(h.sideDoc == ctx.theirsDoc && theirsPureBase && ctx.theirsTbl == nil)
		if isPure {
			bIdx := ctx.baseTbl.declIndexAtOffset(ctx.baseDoc.lineStart(h.baseLo))
			oIdx := ctx.outTbl.declIndexAtOffset(h.outByteLo)
			return ctx.declMatchesOrRenamed(h.sideDoc, ctx.baseTbl, bIdx, oIdx, h)
		}
	}

	sideTbl := ctx.getSideTbl(h.sideDoc)

	if h.isTokenMrg {
		oIdx := ctx.outTbl.declIndexAtOffset(h.outByteLo)
		if h.sideLo < ctx.oursDoc.NumLines() {
			oTbl := ctx.getSideTbl(ctx.oursDoc)
			sIdx := oTbl.declIndexAtOffset(ctx.oursDoc.lineStart(h.sideLo))
			if !ctx.declMatchesOrRenamed(ctx.oursDoc, oTbl, sIdx, oIdx, h) {
				return false
			}
		}
		if h.alsoDoc != nil && h.alsoLo < ctx.theirsDoc.NumLines() {
			tTbl := ctx.getSideTbl(ctx.theirsDoc)
			aIdx := tTbl.declIndexAtOffset(ctx.theirsDoc.lineStart(h.alsoLo))
			if !ctx.declMatchesOrRenamed(ctx.theirsDoc, tTbl, aIdx, oIdx, h) {
				return false
			}
		}
		return true
	}

	if len(h.clusterO) > 0 || len(h.clusterT) > 0 {
		oTbl := ctx.getSideTbl(ctx.oursDoc)
		tTbl := ctx.getSideTbl(ctx.theirsDoc)
		if h.outByteLo == h.outByteHi {
			if !ctx.pureDeletionPreservesEnclosingDecl(ctx.oursDoc, oTbl, h.sideLo, h.outByteLo, h) {
				return false
			}
			if !ctx.pureDeletionPreservesEnclosingDecl(ctx.theirsDoc, tTbl, h.alsoLo, h.outByteLo, h) {
				return false
			}
			return true
		}
		if !ctx.verifyClusterEditsDecls(ctx.oursDoc, oTbl, h.baseLo, h.baseHi, h.clusterO, h.outByteLo, h) {
			return false
		}
		if !ctx.verifyClusterEditsDecls(ctx.theirsDoc, tTbl, h.baseLo, h.baseHi, h.clusterT, h.outByteLo, h) {
			return false
		}
		return true
	}

	if !ctx.verifySingleSideEditDecls(h.sideDoc, sideTbl, h.sideLo, h.sideHi, h.hasSplices, h.splices, h.outByteLo, h.outByteHi, h) {
		return false
	}
	if h.alsoDoc != nil {
		alsoTbl := ctx.getSideTbl(h.alsoDoc)
		if !ctx.verifySingleSideEditDecls(h.alsoDoc, alsoTbl, h.alsoLo, h.alsoHi, false, nil, h.outByteLo, h.outByteHi, h) {
			return false
		}
	}
	return true
}

func enforceContributedHunkDecls(
	baseDoc, oursDoc, theirsDoc *Doc,
	origEditsO, origEditsT []baseEdit,
	out []byte,
	outChunks []unchangedBaseChunk,
	hunks []contributedHunk,
	res *MergeResult,
	labels MergeLabels,
	eol string,
) ([]byte, *declTable) {
	ctx := newDeclVerifyCtx(baseDoc, oursDoc, theirsDoc, origEditsO, origEditsT, out, outChunks, hunks, res)
	oursPure := ctx.oursTbl == nil && ctx.baseTbl != nil && editsArePureIndentedSingleSide(baseDoc, oursDoc, origEditsO)
	thrsPure := ctx.theirsTbl == nil && ctx.baseTbl != nil && editsArePureIndentedSingleSide(baseDoc, theirsDoc, origEditsT)

	var badIdx []int
	for i := range hunks {
		if !ctx.hunkPreservesEnclosingDecl(&hunks[i], oursPure, thrsPure) {
			badIdx = append(badIdx, i)
		}
	}

	// If any declaration actually enclosing a hunk has a duplicate symbol in any participating table,
	// populate base-aligned duplicate ordinals and re-verify cleanly.
	if !ctx.dupsLoaded && len(ctx.queriedDecls) > 0 {
		hasDup := ctx.anyQueriedDeclDuplicated(ctx.outTbl) ||
			ctx.anyQueriedDeclDuplicated(ctx.oursTbl) ||
			ctx.anyQueriedDeclDuplicated(ctx.theirsTbl) ||
			ctx.anyQueriedDeclDuplicated(ctx.baseTbl)
		if !hasDup && ctx.baseTbl == nil {
			ctx.baseTbl = baseDoc.getDeclTable()
			hasDup = ctx.anyQueriedDeclDuplicated(ctx.baseTbl)
		}
		if hasDup {
			ctx.populateDuplicateOrdinals(hunks)
			badIdx = badIdx[:0]
			for i := range hunks {
				if !ctx.hunkPreservesEnclosingDecl(&hunks[i], false, false) {
					badIdx = append(badIdx, i)
				}
			}
		}
	}

	if len(badIdx) == 0 {
		return out, ctx.outTbl
	}
	rebuilt := make([]byte, 0, len(out)+len(badIdx)*64)
	cursor := 0
	for _, idx := range badIdx {
		h := &hunks[idx]
		rebuilt = append(rebuilt, out[cursor:h.outByteLo]...)
		rebuilt = appendConflictBlock(rebuilt, h.oursBytes, h.theirsBytes, labels, eol)
		if h.isTokenMrg && res.TokensMerged > 0 {
			res.TokensMerged--
		}
		res.Conflicts++
		cursor = h.outByteHi
	}
	rebuilt = append(rebuilt, out[cursor:]...)
	return rebuilt, nil
}

func trimDocBlankBounds(doc *Doc, lo, hi int) (int, int) {
	n := doc.NumLines()
	if lo < 0 {
		lo = 0
	}
	if hi > n {
		hi = n
	}
	if lo >= hi {
		return lo, lo
	}
	doc.ensureRangeMeta(lo, hi)
	for lo < hi && (doc.lineFlags(lo)&lineFlagBlank) != 0 {
		lo++
	}
	for hi > lo && (doc.lineFlags(hi-1)&lineFlagBlank) != 0 {
		hi--
	}
	return lo, hi
}

func moveTraversedNonBlankSpan(baseDoc *Doc, mv *MovedBlock) (lo, hi int, ok bool) {
	if mv.AnchorOld > mv.OldEnd {
		lo, hi = trimDocBlankBounds(baseDoc, mv.OldEnd, mv.AnchorOld)
	} else if mv.AnchorOld < mv.OldStart {
		lo, hi = trimDocBlankBounds(baseDoc, mv.AnchorOld, mv.OldStart)
	} else {
		return 0, 0, false
	}
	return lo, hi, lo < hi
}

func isDualSameSwap(baseDoc *Doc, mvA *MovedBlock, tLoA, tHiA int, mvB *MovedBlock, tLoB, tHiB int) bool {
	if (mvA.AnchorOld > mvA.OldEnd) == (mvB.AnchorOld > mvB.OldEnd) {
		return false
	}
	oLoA, oHiA := trimDocBlankBounds(baseDoc, mvA.OldStart, mvA.OldEnd)
	oLoB, oHiB := trimDocBlankBounds(baseDoc, mvB.OldStart, mvB.OldEnd)
	return oLoA < oHiA && oLoB < oHiB && tLoA == oLoB && tHiA == oHiB && tLoB == oLoA && tHiB == oHiA
}

func allNonBlankMovedInDiff(baseDoc *Doc, lo, hi int, d *DiffResult, safeFlags []bool) bool {
	if lo >= hi || len(d.DelMoveByLn) == 0 {
		return false
	}
	baseDoc.ensureRangeMeta(lo, hi)
	sawNonBlank := false
	for ln := lo; ln < hi; ln++ {
		if (baseDoc.lineFlags(ln) & lineFlagBlank) != 0 {
			continue
		}
		sawNonBlank = true
		mid := d.DelMoveByLn[ln]
		if mid <= 0 || mid-1 >= len(safeFlags) || !safeFlags[mid-1] {
			return false
		}
	}
	return sawNonBlank
}

// sameDirCrossConflict reports whether mvA crosses mvB's old span in one direction while mvB moves in the
// same direction to or past mvA's destination anchor (including landing at the same non-blank logical gap),
// which silently reverses mvA's inversion of (mvA, mvB) or collides across a stationary bystander block.
func sameDirCrossConflict(baseDoc *Doc, mvA, mvB *MovedBlock) bool {
	aLo, aHi := trimDocBlankBounds(baseDoc, mvA.OldStart, mvA.OldEnd)
	bLo, bHi := trimDocBlankBounds(baseDoc, mvB.OldStart, mvB.OldEnd)
	if aLo >= aHi || bLo >= bHi {
		return false
	}
	// Forward: mvA moves forward across mvB, and mvB also moves forward to or past mvA.AnchorOld.
	if mvA.AnchorOld > mvA.OldEnd && mvB.AnchorOld > mvB.OldEnd &&
		aHi <= bLo && bHi <= mvA.AnchorOld &&
		(mvB.AnchorOld >= mvA.AnchorOld || allBlankLines(baseDoc, mvB.AnchorOld, mvA.AnchorOld)) {
		return true
	}
	// Backward: mvA moves backward across mvB, and mvB also moves backward to or past mvA.AnchorOld.
	if mvA.AnchorOld < mvA.OldStart && mvB.AnchorOld < mvB.OldStart &&
		mvA.AnchorOld <= bLo && bHi <= aLo &&
		(mvB.AnchorOld <= mvA.AnchorOld || allBlankLines(baseDoc, mvA.AnchorOld, mvB.AnchorOld)) {
		return true
	}
	return false
}

func movesHaveReorderConflict(
	baseDoc *Doc,
	dOurs *DiffResult, safeOurs []bool, mvO *MovedBlock,
	dTheirs *DiffResult, safeTheirs []bool, mvT *MovedBlock,
) bool {
	tLoO, tHiO, okO := moveTraversedNonBlankSpan(baseDoc, mvO)
	tLoT, tHiT, okT := moveTraversedNonBlankSpan(baseDoc, mvT)
	if okO && okT && isDualSameSwap(baseDoc, mvO, tLoO, tHiO, mvT, tLoT, tHiT) {
		return false
	}
	if okO && allNonBlankMovedInDiff(baseDoc, tLoO, tHiO, dTheirs, safeTheirs) {
		return true
	}
	if okT && allNonBlankMovedInDiff(baseDoc, tLoT, tHiT, dOurs, safeOurs) {
		return true
	}
	if sameDirCrossConflict(baseDoc, mvO, mvT) || sameDirCrossConflict(baseDoc, mvT, mvO) {
		return true
	}
	// Opposing forward/backward leapfrog across a shared middle span [aBack, aFwd) flips mvFwd < mvBack into mvBack < mvFwd.
	if mvO.AnchorOld > mvO.OldEnd && mvT.AnchorOld < mvT.OldStart &&
		mvO.OldEnd <= mvT.AnchorOld && mvT.AnchorOld < mvO.AnchorOld && mvO.AnchorOld <= mvT.OldStart {
		return true
	}
	if mvT.AnchorOld > mvT.OldEnd && mvO.AnchorOld < mvO.OldStart &&
		mvT.OldEnd <= mvO.AnchorOld && mvO.AnchorOld < mvT.AnchorOld && mvT.AnchorOld <= mvO.OldStart {
		return true
	}
	return false
}

func editTouchesDeclInTable(tbl *declTable, lo, hi int) bool {
	if hi <= lo || len(tbl.decls) == 0 {
		return false
	}
	idx := tbl.firstDeclOverlappingLines(lo, hi)
	for i := idx; i < len(tbl.decls); i++ {
		d := &tbl.decls[i]
		if int(d.attachLine) >= hi {
			break
		}
		if int(d.declLine) >= lo && int(d.declLine) < hi {
			return true
		}
	}
	return false
}

func lineRangeMightTouchDecl(doc *Doc, lo, hi int) bool {
	if hi <= lo {
		return false
	}
	doc.ensureRangeMeta(lo, hi)
	for ln := lo; ln < hi; ln++ {
		if (doc.lineFlags(ln) & lineFlagTopDecl) != 0 {
			return true
		}
		rawLn := doc.LineBytes(ln)
		if len(rawLn) >= 2 && rawLn[0] == '/' && rawLn[1] == '*' {
			return true
		}
	}
	return false
}

func editsTouchTopDecl(baseDoc, sideDoc *Doc, edits []baseEdit) bool {
	mightTouch := false
	for _, e := range edits {
		if lineRangeMightTouchDecl(baseDoc, e.baseLo, e.baseHi) || lineRangeMightTouchDecl(sideDoc, e.newLo, e.newHi) {
			mightTouch = true
			break
		}
	}
	if !mightTouch {
		return false
	}
	baseTbl := baseDoc.getDeclTable()
	sideTbl := sideDoc.getDeclTableFromBase(baseDoc, edits)
	for _, e := range edits {
		if editTouchesDeclInTable(baseTbl, e.baseLo, e.baseHi) || editTouchesDeclInTable(sideTbl, e.newLo, e.newHi) {
			return true
		}
	}
	return false
}

func extractUniqueDeclsFromTable(tbl *declTable) ([]declIdentity, map[string]int) {
	var list []declIdentity
	posByKey := make(map[string]int, len(tbl.decls))
	var keyBuf [128]byte
	for i := range tbl.decls {
		if tbl.decls[i].isEmptyID() {
			continue
		}
		id := tbl.spanIdentity(i)
		k := makeDeclKey(id, keyBuf[:0])
		if prev, exists := posByKey[k]; exists {
			if prev >= 0 {
				posByKey[k] = -1
			}
			continue
		}
		posByKey[k] = len(list)
		list = append(list, id)
	}
	return list, posByKey
}

// countInversionsFenwick counts pairs (i < j) with arr[i] > arr[j] over values in [0, m) in O(m log m) time.
func countInversionsFenwick(arr []int, bit []int) int64 {
	m := len(arr)
	clear(bit[:m+1])
	var inv int64
	for i := m - 1; i >= 0; i-- {
		v := arr[i] // 0 <= v < m
		// Sum elements < v already seen to the right:
		for q := v; q > 0; q &= q - 1 {
			inv += int64(bit[q])
		}
		for idx := v + 1; idx <= m; idx += idx & -idx {
			bit[idx]++
		}
	}
	return inv
}

// bruhatInversionsSubset reports in O(m log m) whether Inv(sub) is a subset of Inv(super)
// for two permutations sub, super of [0, m).
func bruhatInversionsSubset(sub, super []int, compScratch, bitScratch []int) (isSubset bool, invSub, invSuper int64) {
	m := len(sub)
	invSub = countInversionsFenwick(sub, bitScratch)
	invSuper = countInversionsFenwick(super, bitScratch)
	if invSub > invSuper {
		return false, invSub, invSuper
	}
	for u := range m {
		compScratch[sub[u]] = super[u]
	}
	invDiff := countInversionsFenwick(compScratch[:m], bitScratch)
	return invDiff == invSuper-invSub, invSub, invSuper
}

func checkComponentBitsetReorder(rankO, rankT, rankM []int) bool {
	m := len(rankO)
	words := (m + 63) >> 6
	invOBits := make([]uint64, m*words)
	invTBits := make([]uint64, m*words)

	cHasO, cHasT := false, false
	cSameOT := true
	cEqMO, cEqMT := true, true
	cSubOT, cSubTO := true, true

	for a := range m {
		oa, ta, ma := rankO[a], rankT[a], rankM[a]
		aWord, aBit := a>>6, uint64(1)<<uint(a&63)
		rowO := invOBits[a*words : (a+1)*words]
		rowT := invTBits[a*words : (a+1)*words]
		for b := a + 1; b < m; b++ {
			io := oa > rankO[b]
			it := ta > rankT[b]
			im := ma > rankM[b]
			if im && !io && !it {
				return true // Rule U violated
			}
			bWord, bBit := b>>6, uint64(1)<<uint(b&63)
			if io {
				cHasO = true
				rowO[bWord] |= bBit
				invOBits[b*words+aWord] |= aBit
			}
			if it {
				cHasT = true
				rowT[bWord] |= bBit
				invTBits[b*words+aWord] |= aBit
			}
			if io != it {
				cSameOT = false
			}
			if im != io {
				cEqMO = false
			}
			if im != it {
				cEqMT = false
			}
			if io && !it {
				cSubOT = false
			}
			if it && !io {
				cSubTO = false
			}
		}
	}

	if !cHasO || !cHasT || cSameOT {
		return false
	}
	if cEqMT {
		if !cSubOT {
			return true
		}
		// Check: exists u != v, w != u, v: invT(u, v) && !invO(u, v) && invO(u, w) && !invO(v, w) && !invT(v, w).
		for a := range m {
			rowOA := invOBits[a*words : (a+1)*words]
			rowTA := invTBits[a*words : (a+1)*words]
			for wd := range words {
				extra := rowTA[wd] &^ rowOA[wd]
				for extra != 0 {
					bit := bits.TrailingZeros64(extra)
					b := (wd << 6) + bit
					rowOB := invOBits[b*words : (b+1)*words]
					rowTB := invTBits[b*words : (b+1)*words]
					for k := range words {
						if (rowOA[k] &^ rowOB[k] &^ rowTB[k]) != 0 {
							return true
						}
					}
					extra &= extra - 1
				}
			}
		}
		return false
	}
	if cEqMO {
		if !cSubTO {
			return true
		}
		for a := range m {
			rowOA := invOBits[a*words : (a+1)*words]
			rowTA := invTBits[a*words : (a+1)*words]
			for wd := range words {
				extra := rowOA[wd] &^ rowTA[wd]
				for extra != 0 {
					bit := bits.TrailingZeros64(extra)
					b := (wd << 6) + bit
					rowOB := invOBits[b*words : (b+1)*words]
					rowTB := invTBits[b*words : (b+1)*words]
					for k := range words {
						if (rowTA[k] &^ rowTB[k] &^ rowOB[k]) != 0 {
							return true
						}
					}
					extra &= extra - 1
				}
			}
		}
		return false
	}
	// !cEqMO && !cEqMT: merged equals neither ours nor theirs on an overlapping dual-reordered component.
	return true
}

func checkLargeComponentLogReorder(baseOffset int, rankO, rankT, rankM []int) bool {
	m := len(rankO)
	subO := make([]int, m)
	subT := make([]int, m)
	subM := make([]int, m)
	cHasO, cHasT := false, false
	cSameOT := true
	cEqMO, cEqMT := true, true
	for i := range m {
		subO[i] = rankO[i] - baseOffset
		subT[i] = rankT[i] - baseOffset
		subM[i] = rankM[i] - baseOffset
		if subO[i] != i {
			cHasO = true
		}
		if subT[i] != i {
			cHasT = true
		}
		if subO[i] != subT[i] {
			cSameOT = false
		}
		if subM[i] != subO[i] {
			cEqMO = false
		}
		if subM[i] != subT[i] {
			cEqMT = false
		}
		if i > 0 && (subM[i-1] > subM[i]) && !(subO[i-1] > subO[i]) && !(subT[i-1] > subT[i]) {
			return true // adjacent Rule U violation
		}
	}

	compScratch := make([]int, m)
	bitScratch := make([]int, m+1)
	if !cHasO {
		okSub, _, _ := bruhatInversionsSubset(subM, subT, compScratch, bitScratch)
		return !okSub
	}
	if !cHasT || cSameOT {
		okSub, _, _ := bruhatInversionsSubset(subM, subO, compScratch, bitScratch)
		return !okSub
	}

	invO := countInversionsFenwick(subO, bitScratch)
	invT := countInversionsFenwick(subT, bitScratch)
	invM := countInversionsFenwick(subM, bitScratch)
	if invM < invO || invM < invT || invM > invO+invT {
		return true
	}
	if !cEqMT && !cEqMO {
		return true
	}

	var sub, super []int
	if cEqMT {
		okSub, _, _ := bruhatInversionsSubset(subO, subT, compScratch, bitScratch)
		if !okSub {
			return true
		}
		sub, super = subO, subT
	} else {
		okSub, _, _ := bruhatInversionsSubset(subT, subO, compScratch, bitScratch)
		if !okSub {
			return true
		}
		sub, super = subT, subO
	}

	// Verify every connected sub-component [sL, sR] of Inv(sub) maps to a contiguous rank block in super
	// (never split across non-inverted elements), and check sub-components <= 4096 with exact bitsets.
	sL := 0
	maxSubRank := 0
	for i := range m {
		if sub[i] > maxSubRank {
			maxSubRank = sub[i]
		}
		if maxSubRank == i {
			if i > sL {
				minSup, maxSup := super[sL], super[sL]
				for p := sL + 1; p <= i; p++ {
					if super[p] < minSup {
						minSup = super[p]
					}
					if super[p] > maxSup {
						maxSup = super[p]
					}
				}
				if maxSup-minSup != i-sL {
					return true
				}
				if i-sL+1 <= 4096 {
					if checkComponentBitsetReorder(subO[sL:i+1], subT[sL:i+1], subM[sL:i+1]) {
						return true
					}
				} else if !slices.Equal(sub[sL:i+1], super[sL:i+1]) {
					return true
				}
			}
			sL = i + 1
		}
	}
	return false
}

func compressPositionsToRanks(pos []int, maxPos int) []int {
	k := len(pos)
	ranks := make([]int, k)
	slots := make([]int32, maxPos+1)
	for i := range slots {
		slots[i] = -1
	}
	for i, p := range pos {
		slots[p] = int32(i)
	}
	r := 0
	for _, idx := range slots {
		if idx >= 0 {
			ranks[idx] = r
			r++
		}
	}
	return ranks
}

func editUnchangedInMutated(orig baseEdit, mutated []baseEdit) bool {
	l, r := 0, len(mutated)
	for l < r {
		mid := int(uint(l+r) >> 1)
		if mutated[mid].baseLo < orig.baseLo {
			l = mid + 1
		} else {
			r = mid
		}
	}
	for i := l; i < len(mutated) && mutated[i].baseLo == orig.baseLo; i++ {
		m := &mutated[i]
		if m.baseHi == orig.baseHi && m.newLo == orig.newLo && m.newHi == orig.newHi &&
			len(m.splices) == 0 && m.preConf == 0 && !m.wasMoved {
			return true
		}
	}
	return false
}

func selectConflictSideBytes(raw []byte, pickOurs bool) []byte {
	out := make([]byte, 0, len(raw))
	state := 0 // 0=normal, 1=ours, 2=theirs
	cur := 0
	for cur < len(raw) {
		ls, le := lineBoundsAt(raw, cur)
		cur = le
		trim, _ := trimLineAndIndent(raw[ls:le])
		switch isConflictMarkerLine(trim) {
		case 1:
			state = 1
			continue
		case 2:
			if state == 1 {
				if bytes.Equal(trim, []byte("=======")) {
					state = 2
				}
				continue
			}
		case 3:
			if state != 0 {
				state = 0
				continue
			}
		}
		if state == 0 || (state == 1 && pickOurs) || (state == 2 && !pickOurs) {
			out = append(out, raw[ls:le]...)
		}
	}
	return out
}

func enforceDeclarationReorderSafety(
	baseDoc, oursDoc, theirsDoc *Doc,
	editsO, editsT, origEditsO, origEditsT []baseEdit,
	out []byte,
	cachedOutTbl *declTable,
	res *MergeResult,
	labels MergeLabels,
	eol string,
	cfg *diffConfig,
) []byte {
	if len(origEditsO) == 0 || len(origEditsT) == 0 {
		return out
	}
	if !editsTouchTopDecl(baseDoc, oursDoc, origEditsO) || !editsTouchTopDecl(baseDoc, theirsDoc, origEditsT) {
		return out
	}

	baseTbl := baseDoc.getDeclTable()
	baseList, baseMap := extractUniqueDeclsFromTable(baseTbl)
	if len(baseList) < 2 {
		return out
	}
	oursTbl := oursDoc.getDeclTable()
	theirsTbl := theirsDoc.getDeclTable()
	mergedTbl := cachedOutTbl
	if mergedTbl == nil {
		mergedTbl = buildDeclTable(out, nil, true)
	}
	oursList, oursMap := extractUniqueDeclsFromTable(oursTbl)
	theirsList, theirsMap := extractUniqueDeclsFromTable(theirsTbl)
	mergedList, mergedMap := extractUniqueDeclsFromTable(mergedTbl)

	hadPriorConflicts := res.Conflicts > 0
	var resOursMap, resTheirsMap map[string]int
	if hadPriorConflicts {
		_, resOursMap = extractUniqueDeclsFromTable(buildDeclTable(selectConflictSideBytes(out, true), nil, true))
		_, resTheirsMap = extractUniqueDeclsFromTable(buildDeclTable(selectConflictSideBytes(out, false), nil, true))
	}

	var keyBuf [128]byte
	posO := make([]int, 0, len(baseList))
	posT := make([]int, 0, len(baseList))
	posM := make([]int, 0, len(baseList))
	maxO, maxT, maxM := 0, 0, 0
	violated := false
	for _, id := range baseList {
		k := makeDeclKey(id, keyBuf[:0])
		if baseMap[k] < 0 {
			continue
		}
		po, okO := oursMap[k]
		pt, okT := theirsMap[k]
		if !okO || !okT || po < 0 || pt < 0 {
			continue
		}
		if hadPriorConflicts {
			// Neither conflict resolution side may silently lose or duplicate a declaration present uniquely in base, ours, and theirs.
			if ro, okRO := resOursMap[k]; !okRO || ro < 0 {
				violated = true
				break
			}
			if rt, okRT := resTheirsMap[k]; !okRT || rt < 0 {
				violated = true
				break
			}
		}
		pm, okM := mergedMap[k]
		if !okM {
			if hadPriorConflicts {
				// Declaration sits inside an already-emitted conflict block and is unique on both sides; check remaining unconflicted declarations.
				continue
			}
			// A declaration present uniquely in base, ours, and theirs was lost in a clean merge.
			violated = true
			break
		}
		if pm < 0 {
			// A declaration present uniquely in base, ours, and theirs was duplicated outside conflict markers.
			violated = true
			break
		}
		posO = append(posO, po)
		posT = append(posT, pt)
		posM = append(posM, pm)
		if po > maxO {
			maxO = po
		}
		if pt > maxT {
			maxT = pt
		}
		if pm > maxM {
			maxM = pm
		}
	}

	k := len(posO)
	if !violated && k < 2 {
		return out
	}

	if !violated {
		maxO = max(maxO, len(oursList))
		maxT = max(maxT, len(theirsList))
		maxM = max(maxM, len(mergedList))
		rankO := compressPositionsToRanks(posO, maxO)
		rankT := compressPositionsToRanks(posT, maxT)
		rankM := compressPositionsToRanks(posM, maxM)

		// Decompose 0..k-1 in O(k) into exact contiguous connected components [compLo, i] of Inv(ours) U Inv(theirs),
		// simultaneously verifying cross-component unanimity (Rule U) on rankM.
		compLo := 0
		prefMaxOT := 0
		prefMaxM := 0
		for i := range k {
			if rankO[i] > prefMaxOT {
				prefMaxOT = rankO[i]
			}
			if rankT[i] > prefMaxOT {
				prefMaxOT = rankT[i]
			}
			if rankM[i] > prefMaxM {
				prefMaxM = rankM[i]
			}
			if prefMaxOT == i {
				if prefMaxM != i {
					violated = true // cross-component Rule U violation
					break
				}
				compLen := i - compLo + 1
				if compLen >= 2 {
					if compLen <= 4096 {
						if checkComponentBitsetReorder(rankO[compLo:i+1], rankT[compLo:i+1], rankM[compLo:i+1]) {
							violated = true
							break
						}
					} else {
						if checkLargeComponentLogReorder(compLo, rankO[compLo:i+1], rankT[compLo:i+1], rankM[compLo:i+1]) {
							violated = true
							break
						}
					}
				}
				compLo = i + 1
			}
		}
	}

	if !violated {
		return out
	}

	// Isolate the minimal base line span [cLo, cHi) covering all declaration-touching and move-transported edits
	// in origEditsO and origEditsT, aligned cleanly to non-overlapping edit boundaries so unrelated local edits
	// outside [cLo, cHi) survive intact while conflict sides come strictly from un-mutated origEditsO / origEditsT.
	cLo := baseDoc.NumLines() + 1
	cHi := -1
	seedSpan := func(sideDoc *Doc, origEdits, mutEdits []baseEdit) {
		sideTbl := sideDoc.getDeclTable()
		for _, e := range origEdits {
			touchesDecl := editTouchesDeclInTable(baseTbl, e.baseLo, e.baseHi) || editTouchesDeclInTable(sideTbl, e.newLo, e.newHi)
			wasTransportMutated := !editUnchangedInMutated(e, mutEdits)
			if touchesDecl || wasTransportMutated {
				cLo = min(cLo, e.baseLo)
				cHi = max(cHi, e.baseHi)
			}
		}
	}
	seedSpan(oursDoc, origEditsO, editsO)
	seedSpan(theirsDoc, origEditsT, editsT)
	if cLo > cHi {
		cLo = min(origEditsO[0].baseLo, origEditsT[0].baseLo)
		cHi = max(origEditsO[len(origEditsO)-1].baseHi, origEditsT[len(origEditsT)-1].baseHi)
	}

	// Expand [cLo, cHi) across any overlapping, boundary-inserting, or missing-trailing-newline adjacent edits in origEditsO and origEditsT.
	for {
		expanded := false
		expandSide := func(list []baseEdit) {
			for _, e := range list {
				if e.baseLo >= cLo && e.baseHi <= cHi {
					if e.baseHi == cHi && cHi < baseDoc.NumLines() && len(e.repl) > 0 && e.repl[len(e.repl)-1] != '\n' {
						cHi++
						expanded = true
					}
					continue
				}
				overlaps := e.baseLo < cHi && e.baseHi > cLo
				pureInsAtBound := e.baseLo == e.baseHi && (e.baseLo == cLo || e.baseLo == cHi)
				noNLBeforeCLo := e.baseHi == cLo && len(e.repl) > 0 && e.repl[len(e.repl)-1] != '\n'
				if overlaps || pureInsAtBound || noNLBeforeCLo {
					if e.baseLo < cLo {
						cLo = e.baseLo
						expanded = true
					}
					if e.baseHi > cHi {
						cHi = e.baseHi
						expanded = true
					}
				}
			}
		}
		expandSide(origEditsO)
		expandSide(origEditsT)
		if !expanded {
			break
		}
	}

	splitEdits := func(list []baseEdit) (before, mid, after []baseEdit) {
		i := 0
		for i < len(list) && list[i].baseHi <= cLo && !(list[i].baseLo == cLo && list[i].baseHi == cLo) {
			i++
		}
		j := i
		for j < len(list) && list[j].baseLo <= cHi && !(list[j].baseLo == cHi && list[j].baseHi > cHi) {
			j++
		}
		return list[:i], list[i:j], list[j:]
	}
	beforeO, midO, afterO := splitEdits(origEditsO)
	beforeT, midT, afterT := splitEdits(origEditsT)

	var prefix []byte
	tokensMerged := 0
	totalConflicts := 1
	if len(beforeO) == 0 && len(beforeT) == 0 {
		prefix = baseDoc.RangeBytes(0, cLo)
	} else {
		preRes := sweepMergeEdits(baseDoc.subDoc(0, cLo), oursDoc, theirsDoc, beforeO, beforeT, nil, nil, 0, labels, eol, cfg, false)
		prefix = preRes.Merged
		tokensMerged += preRes.TokensMerged
		totalConflicts += preRes.Conflicts
	}

	oursSlice := materializeCluster(baseDoc, cLo, cHi, midO)
	theirsSlice := materializeCluster(baseDoc, cLo, cHi, midT)

	var suffix []byte
	if len(afterO) == 0 && len(afterT) == 0 {
		suffix = baseDoc.RangeBytes(cHi, baseDoc.NumLines())
	} else {
		adjO := make([]baseEdit, len(afterO))
		for i, e := range afterO {
			e.baseLo -= cHi
			e.baseHi -= cHi
			adjO[i] = e
		}
		adjT := make([]baseEdit, len(afterT))
		for i, e := range afterT {
			e.baseLo -= cHi
			e.baseHi -= cHi
			adjT[i] = e
		}
		postRes := sweepMergeEdits(baseDoc.subDoc(cHi, baseDoc.NumLines()), oursDoc, theirsDoc, adjO, adjT, nil, nil, 0, labels, eol, cfg, false)
		suffix = postRes.Merged
		tokensMerged += postRes.TokensMerged
		totalConflicts += postRes.Conflicts
	}

	rebuilt := make([]byte, 0, len(prefix)+len(oursSlice)+len(theirsSlice)+len(suffix)+64)
	rebuilt = append(rebuilt, prefix...)
	rebuilt = appendConflictBlock(rebuilt, oursSlice, theirsSlice, labels, eol)
	rebuilt = append(rebuilt, suffix...)
	res.Conflicts = totalConflicts
	res.MovesTransported = 0
	res.TokensMerged = tokensMerged
	return rebuilt
}

func lastEditEndsWithNewline(eo, et []baseEdit) bool {
	for _, list := range [][]baseEdit{eo, et} {
		if len(list) > 0 {
			r := list[len(list)-1].repl
			if len(r) > 0 && r[len(r)-1] != '\n' {
				return false
			}
		}
	}
	return true
}

func editsStrictBefore(a, b baseEdit) bool {
	var before bool
	if a.baseLo == a.baseHi && b.baseLo == b.baseHi {
		before = a.baseLo < b.baseLo
	} else if a.baseLo == a.baseHi {
		before = a.baseLo <= b.baseLo
	} else if b.baseLo == b.baseHi {
		before = a.baseHi <= b.baseLo
	} else {
		before = a.baseHi <= b.baseLo
	}
	if !before {
		return false
	}
	if a.baseHi == b.baseLo && len(a.repl) > 0 && a.repl[len(a.repl)-1] != '\n' && len(b.repl) > 0 {
		return false
	}
	return true
}

func materializeCluster(baseDoc *Doc, cLo, cHi int, edits []baseEdit) []byte {
	if len(edits) == 1 && edits[0].baseLo == cLo && edits[0].baseHi == cHi {
		return edits[0].repl
	}
	est := len(baseDoc.RangeBytes(cLo, cHi))
	for _, e := range edits {
		est += len(e.repl)
	}
	out := make([]byte, 0, est)
	cur := cLo
	for _, e := range edits {
		if e.baseLo > cur {
			out = append(out, baseDoc.RangeBytes(cur, e.baseLo)...)
		}
		out = append(out, e.repl...)
		cur = e.baseHi
	}
	if cur < cHi {
		out = append(out, baseDoc.RangeBytes(cur, cHi)...)
	}
	return out
}

func isSingleLine(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	nl := bytes.IndexByte(b, '\n')
	return nl < 0 || nl == len(b)-1
}

func tryMergeSingleLineTokens(baseLine, oursLine, theirsLine []byte) ([]byte, bool) {
	var bufB, bufO, bufT [64]Token
	tBase := TokenizeLine(baseLine, bufB[:0])
	tOurs := TokenizeLine(oursLine, bufO[:0])
	tTheirs := TokenizeLine(theirsLine, bufT[:0])

	spO := DiffTokens(tBase, tOurs)
	spT := DiffTokens(tBase, tTheirs)

	type tokEdit struct {
		bLo, bHi int
		repl     []Token
	}
	extract := func(toks []Token, spans []TokenSpan, dst []tokEdit) []tokEdit {
		i := 0
		for i < len(spans) {
			if spans[i].Kind == OpEqual {
				i++
				continue
			}
			bLo, bHi := spans[i].OldStart, spans[i].OldEnd
			nLo, nHi := spans[i].NewStart, spans[i].NewEnd
			i++
			for i < len(spans) && spans[i].Kind != OpEqual {
				bHi = max(bHi, spans[i].OldEnd)
				nHi = max(nHi, spans[i].NewEnd)
				i++
			}
			dst = append(dst, tokEdit{bLo: bLo, bHi: bHi, repl: toks[nLo:nHi]})
		}
		return dst
	}

	var stackEO, stackET [16]tokEdit
	eo := extract(tOurs, spO, stackEO[:0])
	et := extract(tTheirs, spT, stackET[:0])
	if len(eo) == 0 || len(et) == 0 {
		return nil, false
	}

	for _, a := range eo {
		for _, b := range et {
			if a.bLo == b.bLo && a.bHi == b.bHi && tokenSlicesEqual(a.repl, b.repl) {
				continue
			}
			var gapLo, gapHi int
			if a.bHi <= b.bLo {
				gapLo, gapHi = a.bHi, b.bLo
			} else if b.bHi <= a.bLo {
				gapLo, gapHi = b.bHi, a.bLo
			} else {
				return nil, false
			}
			hasNonWSAnchor := false
			for k := gapLo; k < gapHi; k++ {
				if tBase[k].Kind != TokenWS {
					hasNonWSAnchor = true
					break
				}
			}
			if !hasNonWSAnchor {
				return nil, false
			}
		}
	}

	var stackAll [32]tokEdit
	all := stackAll[:0]
	for _, a := range eo {
		all = append(all, a)
	}
	for _, b := range et {
		dup := false
		for _, a := range eo {
			if a.bLo == b.bLo && a.bHi == b.bHi && tokenSlicesEqual(a.repl, b.repl) {
				dup = true
				break
			}
		}
		if !dup {
			all = append(all, b)
		}
	}
	slices.SortFunc(all, func(a, b tokEdit) int {
		if c := cmp.Compare(a.bLo, b.bLo); c != 0 {
			return c
		}
		return cmp.Compare(a.bHi, b.bHi)
	})

	out := make([]byte, 0, max(len(oursLine), len(theirsLine))+16)
	pos := 0
	for _, e := range all {
		for k := pos; k < e.bLo; k++ {
			out = append(out, tBase[k].Raw...)
		}
		for _, tk := range e.repl {
			out = append(out, tk.Raw...)
		}
		pos = e.bHi
	}
	for k := pos; k < len(tBase); k++ {
		out = append(out, tBase[k].Raw...)
	}
	return out, true
}

func tokenSlicesEqual(a, b []Token) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !tokensEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

func appendConflictBlock(dst, ours, theirs []byte, labels MergeLabels, eol string) []byte {
	dst = fmt.Appendf(dst, "<<<<<<< %s%s", labels.Ours, eol)
	dst = append(dst, ours...)
	if len(ours) > 0 && ours[len(ours)-1] != '\n' {
		dst = append(dst, eol...)
	}
	dst = fmt.Appendf(dst, "=======%s", eol)
	dst = append(dst, theirs...)
	if len(theirs) > 0 && theirs[len(theirs)-1] != '\n' {
		dst = append(dst, eol...)
	}
	dst = fmt.Appendf(dst, ">>>>>>> %s%s", labels.Theirs, eol)
	return dst
}
