package zm

import (
	"bytes"
	"cmp"
	"fmt"
	"slices"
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
	baseLo  int
	baseHi  int
	newLo   int
	newHi   int
	doc     *Doc
	repl    []byte
	splices []hunkSplice
	preConf int
}

func (e *baseEdit) addSplice(sp hunkSplice) {
	e.splices = append(e.splices, sp)
	e.preConf += sp.preConf
	slices.SortFunc(e.splices, func(a, b hunkSplice) int {
		if c := cmp.Compare(a.newLo, b.newLo); c != 0 {
			return c
		}
		return cmp.Compare(a.newHi, b.newHi)
	})
	estCap := 0
	for _, s := range e.splices {
		estCap += len(s.repl)
	}
	estCap += len(e.doc.RangeBytes(e.newLo, e.newHi))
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

	transported := 0
	if allowMoveTransport && (len(dOurs.Moves) > 0 || len(dTheirs.Moves) > 0) {
		editsO, editsT, transported = transportMovedEdits(
			baseDoc, oursDoc, theirsDoc,
			dOurs, dTheirs,
			editsO, editsT,
			labels, eol, cfg, &st,
		)
	}

	res := sweepMergeEdits(baseDoc, oursDoc, theirsDoc, editsO, editsT, transported, labels, eol, cfg, true)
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
		return sweepMergeEdits(subBase, subMover, subOther, editsMover, editsOther, 0, labels, eol, cfg, false)
	}
	return sweepMergeEdits(subBase, subOther, subMover, editsOther, editsMover, 0, labels, eol, cfg, false)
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
}

func (a declIdentity) equal(b declIdentity) bool {
	return bytes.Equal(a.recv, b.recv) && bytes.Equal(a.name, b.name)
}

func (a declIdentity) empty() bool {
	return len(a.name) == 0 && len(a.recv) == 0
}

func canSafelyTransportMove(oldDoc *Doc, oLo, oHi int, newDoc *Doc, nLo, nHi int, mv *MovedBlock) bool {
	if rangeCrossesDeclBoundary(oldDoc, oLo, oHi) || rangeCrossesDeclBoundary(newDoc, nLo, nHi) {
		return false
	}
	var stackOld, stackNew [4]declIdentity
	oldDecls := extractBlockDeclIdentities(oldDoc, oLo, oHi, stackOld[:0])
	newDecls := extractBlockDeclIdentities(newDoc, nLo, nHi, stackNew[:0])
	if len(oldDecls) > 0 || len(newDecls) > 0 {
		return slices.EqualFunc(oldDecls, newDecls, declIdentity.equal)
	}
	oldEnc := enclosingDeclForDocRange(oldDoc, oLo, oHi)
	newEnc := enclosingDeclForDocRange(newDoc, nLo, nHi)
	if !oldEnc.equal(newEnc) {
		return false
	}
	if mv.Exact || mv.TrimExact {
		return true
	}
	return mv.Similarity >= 0.88
}

func extractBlockDeclIdentities(doc *Doc, lo, hi int, dst []declIdentity) []declIdentity {
	doc.ensureRangeMeta(lo, hi)
	for i := lo; i < hi; i++ {
		if (doc.lineFlags(i) & lineFlagTopDecl) == 0 {
			continue
		}
		if id := parseDeclIdentity(doc.LineTrimmed(i)); !id.empty() {
			dst = append(dst, id)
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
	return declOwnerAtLineStart(doc.raw, doc.lineStart(lo))
}

// rangeCrossesDeclBoundary reports whether [lo, hi) straddles a top-level declaration boundary
// (spanning multiple declarations, starting before a declaration's attached comments, slicing
// partway through an open declaration body, or leaving an interior declaration and entering file scope).
func rangeCrossesDeclBoundary(doc *Doc, lo, hi int) bool {
	n := doc.NumLines()
	if lo < 0 {
		lo = 0
	}
	if hi > n {
		hi = n
	}
	doc.ensureRangeMeta(max(0, lo-1), min(n, hi+2))
	for lo < hi && (doc.lineFlags(lo)&lineFlagBlank) != 0 {
		lo++
	}
	for hi > lo && (doc.lineFlags(hi-1)&lineFlagBlank) != 0 {
		hi--
	}
	if lo >= hi {
		return false
	}

	declIdx := -1
	declCount := 0
	for i := lo; i < hi; i++ {
		if (doc.lineFlags(i) & lineFlagTopDecl) != 0 {
			if declCount == 0 {
				declIdx = i
			}
			declCount++
			if declCount > 1 {
				return true
			}
		}
	}

	if declCount == 0 {
		firstOwner := declOwnerAtLineStart(doc.raw, doc.lineStart(lo))
		lastOwner := declOwnerAtLineStart(doc.raw, doc.lineStart(hi-1))
		return !firstOwner.equal(lastOwner)
	}

	// Single top-level declaration at declIdx: verify [lo, declIdx) contains only attached zero-indent doc comments.
	declStart := declIdx
	for declStart > lo {
		trim, indent := trimLineAndIndent(doc.LineBytes(declStart - 1))
		if indent == 0 && isDocCommentPrefix(trim) {
			declStart--
		} else {
			break
		}
	}
	if declStart > lo {
		return true
	}

	// Verify [declIdx, hi) does not slice halfway through declaration declIdx or spill past its closing delimiter.
	dStart, dEnd := doc.lineBounds(declIdx)
	dTrim, _ := trimLineAndIndent(doc.raw[dStart:dEnd])
	headerEnd, lastChar := resolveDeclHeaderEnd(doc.raw, dEnd, dTrim, doc.lineStart(hi-1)+doc.lineLen(hi-1))
	lastLineStart := doc.lineStart(hi - 1)
	if lastLineStart < headerEnd-1 && (lastChar == '{' || lastChar == ':' || lastChar == '(') {
		return true
	}
	switch lastChar {
	case '{':
		// Brace-opened declaration must close with '}' at indent 0 on hi-1, with no zero-indent '}' earlier in [headerEnd, lastLineStart).
		lastTrim, lastIndent := trimLineAndIndent(doc.LineBytes(hi - 1))
		if lastIndent != 0 || len(lastTrim) == 0 || lastTrim[0] != '}' {
			return true
		}
		for i := declIdx + 1; i < hi-1; i++ {
			if doc.lineStart(i) < headerEnd {
				continue
			}
			it, ii := trimLineAndIndent(doc.LineBytes(i))
			if ii == 0 && len(it) > 0 && it[0] == '}' {
				return true
			}
		}
	case '(':
		if isParenGroupDecl(dTrim) {
			lastTrim, lastIndent := trimLineAndIndent(doc.LineBytes(hi - 1))
			if lastIndent != 0 || len(lastTrim) == 0 || lastTrim[0] != ')' {
				return true
			}
			for i := declIdx + 1; i < hi-1; i++ {
				it, ii := trimLineAndIndent(doc.LineBytes(i))
				if ii == 0 && len(it) > 0 && it[0] == ')' {
					return true
				}
			}
		}
	case ':':
		// Python indentation-scoped declaration: no zero-indent statement inside (declIdx, hi), and next non-blank line after hi must not remain indented.
		for i := declIdx + 1; i < hi; i++ {
			if doc.lineStart(i) < headerEnd {
				continue
			}
			it, ii := trimLineAndIndent(doc.LineBytes(i))
			if len(it) > 0 && ii == 0 && !isDocCommentPrefix(it) {
				return true
			}
		}
		nxt := hi
		doc.ensureRangeMeta(hi, min(n, hi+8))
		for nxt < n {
			doc.ensureRangeMeta(nxt, nxt+1)
			if (doc.lineFlags(nxt) & lineFlagBlank) == 0 {
				break
			}
			nxt++
		}
		if nxt < n {
			_, ni := trimLineAndIndent(doc.LineBytes(nxt))
			if ni > 0 {
				return true
			}
		}
	default:
		// Single-line declaration (e.g. `var x = 1` or `type S struct{ a int }`): must not carry trailing lines past headerEnd.
		if doc.lineStart(hi-1) >= headerEnd {
			return true
		}
	}
	return false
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

func parseDeclIdentity(trim []byte) declIdentity {
	var recv []byte
	if bytes.HasPrefix(trim, []byte("func ")) {
		rest := bytes.TrimLeft(trim[5:], " \t")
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
				recv = parseGoReceiverType(rest[:k])
			}
		}
	}
	return declIdentity{
		recv: recv,
		name: parseDeclIdentifier(trim),
	}
}

func parseDeclIdentifier(trim []byte) []byte {
	rest := trim
	isImpl := false
	for _, p := range topDeclPrefixes {
		if bytes.HasPrefix(trim, p) {
			rest = trim[len(p):]
			if bytes.Equal(p, []byte("impl ")) {
				isImpl = true
			} else if bytes.Equal(p, []byte("impl<")) {
				isImpl = true
				depth := 1
				k := 0
				for k < len(rest) && depth > 0 {
					if rest[k] == '<' {
						depth++
					} else if rest[k] == '>' {
						depth--
					}
					k++
				}
				rest = rest[k:]
			}
			break
		}
	}
	rest = bytes.TrimLeft(rest, " \t")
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
		rest = bytes.TrimLeft(rest[k:], " \t")
	}
	end := 0
	for end < len(rest) && isWordByte(rest[end]) {
		end++
	}
	if isImpl && end > 0 {
		for end+1 < len(rest) && rest[end] == ':' && rest[end+1] == ':' {
			end += 2
			for end < len(rest) && isWordByte(rest[end]) {
				end++
			}
		}
		pos := end
		if pos < len(rest) && rest[pos] == '<' {
			depth := 1
			pos++
			for pos < len(rest) && depth > 0 {
				if rest[pos] == '<' {
					depth++
				} else if rest[pos] == '>' {
					depth--
				}
				pos++
			}
		}
		for pos < len(rest) && (rest[pos] == ' ' || rest[pos] == '\t') {
			pos++
		}
		if bytes.HasPrefix(rest[pos:], []byte("for ")) {
			pos += 4
			for pos < len(rest) && (rest[pos] == ' ' || rest[pos] == '\t') {
				pos++
			}
			tStart := pos
			for pos < len(rest) && isWordByte(rest[pos]) {
				pos++
			}
			for pos+1 < len(rest) && rest[pos] == ':' && rest[pos+1] == ':' {
				pos += 2
				for pos < len(rest) && isWordByte(rest[pos]) {
					pos++
				}
			}
			if pos > tStart {
				return rest[:pos]
			}
		}
	}
	return rest[:end]
}

func rangesOverlap(aLo, aHi, bLo, bHi int) bool {
	return aLo < bHi && bLo < aHi
}

func transportMovedEdits(
	baseDoc, oursDoc, theirsDoc *Doc,
	dOurs, dTheirs *DiffResult,
	editsO, editsT []baseEdit,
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

	for oi := range dOurs.Moves {
		mvO := &dOurs.Moves[oi]
		if !safeOurs[oi] {
			continue
		}
		for ti := range dTheirs.Moves {
			if usedTheirsRaw[ti] || !safeTheirs[ti] {
				continue
			}
			mvT := &dTheirs.Moves[ti]
			if !rangesOverlap(mvO.OldStart, mvO.OldEnd, mvT.OldStart, mvT.OldEnd) {
				continue
			}
			usedOursRaw[oi] = true
			usedTheirsRaw[ti] = true

			if mvO.OldStart == mvT.OldStart && mvO.OldEnd == mvT.OldEnd && mvO.AnchorOld == mvT.AnchorOld {
				dIdxO := findEditContainingNewRange(editsO, mvO.NewStart, mvO.NewEnd)
				dIdxT := findEditContainingNewRange(editsT, mvT.NewStart, mvT.NewEnd)
				if dIdxO >= 0 && dIdxT >= 0 &&
					editsO[dIdxO].baseLo == editsO[dIdxO].baseHi &&
					editsT[dIdxT].baseLo == editsT[dIdxT].baseHi &&
					allBlankLines(oursDoc, editsO[dIdxO].newLo, mvO.NewStart) &&
					allBlankLines(oursDoc, mvO.NewEnd, editsO[dIdxO].newHi) &&
					allBlankLines(theirsDoc, editsT[dIdxT].newLo, mvT.NewStart) &&
					allBlankLines(theirsDoc, mvT.NewEnd, editsT[dIdxT].newHi) &&
					markRange(mvO.OldStart, mvO.OldEnd) {
					subBase := baseDoc.subDoc(mvO.OldStart, mvO.OldEnd)
					subO := oursDoc.subDoc(mvO.NewStart, mvO.NewEnd)
					subT := theirsDoc.subDoc(mvT.NewStart, mvT.NewEnd)
					eO := extractBaseEdits(subO, mvO.InnerSpans)
					eT := extractBaseEdits(subT, mvT.InnerSpans)
					sub := sweepMergeEdits(subBase, subO, subT, eO, eT, 0, labels, eol, cfg, false)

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
					break
				}
			}

			if mvO.AnchorOld != mvT.AnchorOld {
				dIdxO := findEditContainingNewRange(editsO, mvO.NewStart, mvO.NewEnd)
				dIdxT := findEditContainingNewRange(editsT, mvT.NewStart, mvT.NewEnd)
				if dIdxO >= 0 && dIdxT >= 0 && markRange(min(mvO.OldStart, mvT.OldStart), max(mvO.OldEnd, mvT.OldEnd)) {
					confO := appendConflictBlock(nil, oursDoc.RangeBytes(mvO.NewStart, mvO.NewEnd), nil, labels, eol)
					confT := appendConflictBlock(nil, nil, theirsDoc.RangeBytes(mvT.NewStart, mvT.NewEnd), labels, eol)
					editsO[dIdxO].addSplice(hunkSplice{newLo: mvO.NewStart, newHi: mvO.NewEnd, repl: confO, preConf: 1})
					editsT[dIdxT].addSplice(hunkSplice{newLo: mvT.NewStart, newHi: mvT.NewEnd, repl: confT, preConf: 1})
				}
			}
			break
		}
	}

	// Pass 2: detect symmetric reorder conflicts among non-overlapping moves where one side's
	// traversed anchor span is completely vacated by the other side (e.g. an adjacent swap whose
	// stationary neighbor was moved elsewhere) or opposing forward/backward moves leapfrog each
	// other across a shared stationary span.
	if len(dOurs.Moves) > 0 && len(dTheirs.Moves) > 0 {
		confOurs := make([]bool, len(dOurs.Moves))
		confTheirs := make([]bool, len(dTheirs.Moves))
		anySwapConf := false
		for oi := range dOurs.Moves {
			if usedOursRaw[oi] || !safeOurs[oi] {
				continue
			}
			mvO := &dOurs.Moves[oi]
			if findEditContainingNewRange(editsO, mvO.NewStart, mvO.NewEnd) < 0 {
				continue
			}
			for ti := range dTheirs.Moves {
				if usedTheirsRaw[ti] || !safeTheirs[ti] {
					continue
				}
				mvT := &dTheirs.Moves[ti]
				if findEditContainingNewRange(editsT, mvT.NewStart, mvT.NewEnd) < 0 {
					continue
				}
				if movesHaveReorderConflict(baseDoc, dOurs, safeOurs, mvO, dTheirs, safeTheirs, mvT) {
					confOurs[oi] = true
					confTheirs[ti] = true
					anySwapConf = true
				}
			}
		}
		if anySwapConf {
			for oi := range dOurs.Moves {
				if !confOurs[oi] {
					continue
				}
				mvO := &dOurs.Moves[oi]
				usedOursRaw[oi] = true
				if dIdxO := findEditContainingNewRange(editsO, mvO.NewStart, mvO.NewEnd); dIdxO >= 0 {
					_ = markRange(mvO.OldStart, mvO.OldEnd)
					confO := appendConflictBlock(nil, oursDoc.RangeBytes(mvO.NewStart, mvO.NewEnd), nil, labels, eol)
					editsO[dIdxO].addSplice(hunkSplice{newLo: mvO.NewStart, newHi: mvO.NewEnd, repl: confO, preConf: 1})
				}
			}
			for ti := range dTheirs.Moves {
				if !confTheirs[ti] {
					continue
				}
				mvT := &dTheirs.Moves[ti]
				usedTheirsRaw[ti] = true
				if dIdxT := findEditContainingNewRange(editsT, mvT.NewStart, mvT.NewEnd); dIdxT >= 0 {
					_ = markRange(mvT.OldStart, mvT.OldEnd)
					confT := appendConflictBlock(nil, nil, theirsDoc.RangeBytes(mvT.NewStart, mvT.NewEnd), labels, eol)
					editsT[dIdxT].addSplice(hunkSplice{newLo: mvT.NewStart, newHi: mvT.NewEnd, repl: confT, preConf: 1})
				}
			}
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
		var active []uniMoveCand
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

		var order []int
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
				(*moverEdits)[destEditIdx].addSplice(hunkSplice{
					newLo:   mv.NewStart,
					newHi:   mv.NewEnd,
					repl:    moverBlock,
					preConf: 0,
				})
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
	for _, e := range edits {
		if !isEditInsideBlock(e, effS, effE) {
			continue
		}
		hadEdits = true
		inheritedConf += e.preConf
		estLen += len(e.repl)
	}
	if !hadEdits {
		return nil, false, 0
	}

	out := make([]byte, 0, estLen)
	cur := S
	for _, e := range edits {
		if !isEditInsideBlock(e, effS, effE) {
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
	kept := make([]baseEdit, 0, len(edits))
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
	alsoDoc     *Doc // set on coincident/token-merged hunks where both sides contributed
	alsoLo      int
	alsoHi      int
	outByteLo   int
	outByteHi   int
	oursBytes   []byte
	theirsBytes []byte
}

func sweepMergeEdits(baseDoc, oursDoc, theirsDoc *Doc, editsO, editsT []baseEdit, transported int, labels MergeLabels, eol string, cfg *diffConfig, verifyDecls bool) *MergeResult {
	res := &MergeResult{
		MovesTransported: transported,
	}
	estCap := len(baseDoc.RangeBytes(0, baseDoc.NumLines()))
	for _, e := range editsO {
		estCap += len(e.repl)
	}
	for _, e := range editsT {
		estCap += len(e.repl)
	}
	out := make([]byte, 0, estCap)
	var stackHunks [16]contributedHunk
	var hunks []contributedHunk
	if verifyDecls && oursDoc != nil && theirsDoc != nil && len(editsO) > 0 && len(editsT) > 0 {
		if need := len(editsO) + len(editsT); need <= len(stackHunks) {
			hunks = stackHunks[:0]
		} else {
			hunks = make([]contributedHunk, 0, need)
		}
	} else {
		verifyDecls = false
	}
	basePos := 0
	io, it := 0, 0

	for io < len(editsO) || it < len(editsT) {
		if it >= len(editsT) || (io < len(editsO) && editsStrictBefore(editsO[io], editsT[it])) {
			eo := editsO[io]
			if eo.baseLo > basePos {
				out = append(out, baseDoc.RangeBytes(basePos, eo.baseLo)...)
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
				out = append(out, baseDoc.RangeBytes(basePos, et.baseLo)...)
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
			out = append(out, baseDoc.RangeBytes(basePos, cLo)...)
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
			if verifyDecls && io-oStart == 1 && it-tStart == 1 &&
				len(editsO[oStart].splices) == 0 && len(editsT[tStart].splices) == 0 {
				hunks = append(hunks, contributedHunk{
					baseLo:      cLo,
					baseHi:      cHi,
					sideDoc:     oursDoc,
					sideLo:      editsO[oStart].newLo,
					sideHi:      editsO[oStart].newHi,
					alsoDoc:     theirsDoc,
					alsoLo:      editsT[tStart].newLo,
					alsoHi:      editsT[tStart].newHi,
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
				if verifyDecls && io-oStart == 1 && it-tStart == 1 &&
					len(editsO[oStart].splices) == 0 && len(editsT[tStart].splices) == 0 {
					hunks = append(hunks, contributedHunk{
						baseLo:      cLo,
						baseHi:      cHi,
						sideDoc:     oursDoc,
						sideLo:      editsO[oStart].newLo,
						sideHi:      editsO[oStart].newHi,
						alsoDoc:     theirsDoc,
						alsoLo:      editsT[tStart].newLo,
						alsoHi:      editsT[tStart].newHi,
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
			res.Conflicts += subConf + 1
		} else {
			res.Conflicts++
		}
		out = appendConflictBlock(out, oursSlice, theirsSlice, labels, eol)
		basePos = cHi
	}

	if basePos < baseDoc.NumLines() {
		rem := baseDoc.RangeBytes(basePos, baseDoc.NumLines())
		out = append(out, rem...)
	}
	if verifyDecls && len(hunks) > 0 {
		out = enforceContributedHunkDecls(baseDoc, out, hunks, res, labels, eol)
	}
	if verifyDecls && res.Conflicts == 0 {
		out = enforceDeclarationReorderSafety(baseDoc, oursDoc, theirsDoc, editsO, editsT, out, res, labels, eol)
	}
	res.Merged = out
	res.HasConflicts = res.Conflicts > 0
	return res
}

func isParenGroupDecl(trim []byte) bool {
	return bytes.HasPrefix(trim, []byte("var ")) ||
		bytes.HasPrefix(trim, []byte("const ")) ||
		bytes.HasPrefix(trim, []byte("type "))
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

func prevLineBounds(raw []byte, curStart int) (start, end int, ok bool) {
	if curStart <= 0 {
		return 0, 0, false
	}
	end = curStart
	if nl := bytes.LastIndexByte(raw[:curStart-1], '\n'); nl >= 0 {
		start = nl + 1
	}
	return start, end, true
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

// resolveDeclHeaderEnd advances past multi-line parameter/return headers (e.g. `func f(\n a int,\n) int {`)
// up to limitOffset and returns the byte offset after the header line and its final trimmed byte.
func resolveDeclHeaderEnd(raw []byte, declLineEnd int, declTrim []byte, limitOffset int) (headerEnd int, lastChar byte) {
	headerEnd = declLineEnd
	if len(declTrim) == 0 {
		return headerEnd, 0
	}
	lastChar = declTrim[len(declTrim)-1]
	if lastChar != '(' || isParenGroupDecl(declTrim) {
		// Also support Allman-style `{` on the very next non-blank line.
		if lastChar != '{' && lastChar != ':' && lastChar != ';' && lastChar != '}' {
			if ns, ne, ok := nextLineBounds(raw, declLineEnd); ok && ns <= limitOffset {
				nt, ni := trimLineAndIndent(raw[ns:ne])
				if ni == 0 && len(nt) > 0 && nt[0] == '{' {
					return ne, nt[len(nt)-1]
				}
			}
		}
		return headerEnd, lastChar
	}

	// Count unbalanced '(' across multi-line signature lines.
	depth := 0
	for i := range len(declTrim) {
		switch declTrim[i] {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		}
	}
	ns, ne, ok := nextLineBounds(raw, declLineEnd)
	steps := 0
	for ok && depth > 0 && steps < 64 {
		steps++
		nt, _ := trimLineAndIndent(raw[ns:ne])
		for i := range len(nt) {
			switch nt[i] {
			case '(':
				depth++
			case ')':
				if depth > 0 {
					depth--
				}
			}
		}
		headerEnd = ne
		if len(nt) > 0 {
			lastChar = nt[len(nt)-1]
		}
		if depth == 0 {
			if lastChar != '{' && lastChar != ':' && lastChar != ';' {
				if bs, be, bok := nextLineBounds(raw, ne); bok && bs <= limitOffset {
					bt, bi := trimLineAndIndent(raw[bs:be])
					if bi == 0 && len(bt) > 0 && bt[0] == '{' {
						headerEnd = be
						lastChar = bt[len(bt)-1]
					}
				}
			}
			break
		}
		ns, ne, ok = nextLineBounds(raw, ne)
	}
	return headerEnd, lastChar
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

// declOwnerAtLineStart returns the enclosing top-level declaration identity for the line starting at
// lineStart in raw, or an empty declIdentity when the line sits at file scope outside any declaration.
func declOwnerAtLineStart(raw []byte, lineStart int) declIdentity {
	if len(raw) == 0 || lineStart < 0 || lineStart >= len(raw) {
		return declIdentity{}
	}
	ls, le := lineBoundsAt(raw, lineStart)
	trim, indent := trimLineAndIndent(raw[ls:le])
	if indent == 0 && isTopLevelDecl(trim) {
		return parseDeclIdentity(trim)
	}
	if indent == 0 && isDocCommentPrefix(trim) {
		ns, ne, ok := nextLineBounds(raw, le)
		for ok {
			nt, ni := trimLineAndIndent(raw[ns:ne])
			if ni == 0 && isDocCommentPrefix(nt) {
				ns, ne, ok = nextLineBounds(raw, ne)
				continue
			}
			if ni == 0 && isTopLevelDecl(nt) {
				return parseDeclIdentity(nt)
			}
			break
		}
	}

	ps, pe, ok := prevLineBounds(raw, ls)
	sawZeroIndentStmt := false
	inConflictBlock := 0
	for ok {
		pt, pi := trimLineAndIndent(raw[ps:pe])
		if mk := isConflictMarkerLine(pt); mk != 0 {
			if mk == 3 {
				inConflictBlock++
			} else if mk == 1 && inConflictBlock > 0 {
				inConflictBlock--
			}
			ps, pe, ok = prevLineBounds(raw, ps)
			continue
		}
		if inConflictBlock > 0 || len(pt) == 0 {
			ps, pe, ok = prevLineBounds(raw, ps)
			continue
		}
		if pi == 0 && pt[0] == '}' {
			return declIdentity{}
		}
		if pi == 0 && pt[0] == ')' {
			endCh := pt[len(pt)-1]
			if endCh != '{' && endCh != ':' {
				nextOpensBrace := false
				if ns, ne, nok := nextLineBounds(raw, pe); nok && ns <= ls {
					nt, ni := trimLineAndIndent(raw[ns:ne])
					nextOpensBrace = ni == 0 && len(nt) > 0 && nt[0] == '{'
				}
				if !nextOpensBrace {
					return declIdentity{}
				}
			}
		}
		if pi == 0 && isTopLevelDecl(pt) {
			headerEnd, lastChar := resolveDeclHeaderEnd(raw, pe, pt, le)
			if ls < headerEnd {
				return parseDeclIdentity(pt)
			}
			switch lastChar {
			case '{':
				return parseDeclIdentity(pt)
			case '(':
				if isParenGroupDecl(pt) {
					return parseDeclIdentity(pt)
				}
				return declIdentity{}
			case ':':
				if sawZeroIndentStmt {
					return declIdentity{}
				}
				if len(trim) > 0 {
					if indent > 0 {
						return parseDeclIdentity(pt)
					}
					return declIdentity{}
				}
				ns, ne, nok := nextLineBounds(raw, le)
				for nok {
					nt, ni := trimLineAndIndent(raw[ns:ne])
					if len(nt) == 0 {
						ns, ne, nok = nextLineBounds(raw, ne)
						continue
					}
					if ni > 0 {
						return parseDeclIdentity(pt)
					}
					break
				}
				return declIdentity{}
			default:
				return declIdentity{}
			}
		}
		if pi == 0 && !isDocCommentPrefix(pt) {
			sawZeroIndentStmt = true
		}
		ps, pe, ok = prevLineBounds(raw, ps)
	}
	return declIdentity{}
}

func sameByteRangeDeclsMatch(sideRaw []byte, sideByteLo, sideByteHi int, outRaw []byte, outByteLo, outByteHi int) bool {
	if sideByteHi <= sideByteLo || outByteHi <= outByteLo {
		return true
	}
	// Check up to 16 lines directly; for larger identical blocks, check first, first non-blank, last non-blank, and last lines.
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
			sd := declOwnerAtLineStart(sideRaw, sCur)
			od := declOwnerAtLineStart(outRaw, oCur)
			if !sd.equal(od) {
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
		if !declOwnerAtLineStart(sideRaw, lastNonBlankS).equal(declOwnerAtLineStart(outRaw, lastNonBlankO)) {
			return false
		}
	}
	if linesChecked > 16 {
		if !declOwnerAtLineStart(sideRaw, lastS).equal(declOwnerAtLineStart(outRaw, lastO)) {
			return false
		}
	}
	return true
}

// enclosingDeclBeforeOffset returns the top-level declaration that remains open across the
// inter-line boundary at gapOffset in raw (0 <= gapOffset <= len(raw)), or empty if gapOffset is at file scope.
func enclosingDeclBeforeOffset(raw []byte, gapOffset int) declIdentity {
	if len(raw) == 0 || gapOffset <= 0 {
		return declIdentity{}
	}
	if gapOffset > len(raw) {
		gapOffset = len(raw)
	}

	ps, pe, ok := prevLineBounds(raw, gapOffset)
	if !ok {
		return declIdentity{}
	}
	// If the line immediately above gapOffset is a zero-indent doc-comment, check if gapOffset sits inside attached doc-comments of a declaration below it.
	if pt0, pi0 := trimLineAndIndent(raw[ps:pe]); pi0 == 0 && isDocCommentPrefix(pt0) {
		ns, ne, nok := nextLineBounds(raw, gapOffset)
		for nok {
			nt, ni := trimLineAndIndent(raw[ns:ne])
			if ni == 0 && isDocCommentPrefix(nt) {
				ns, ne, nok = nextLineBounds(raw, ne)
				continue
			}
			if ni == 0 && isTopLevelDecl(nt) {
				return parseDeclIdentity(nt)
			}
			break
		}
	}

	sawZeroIndentStmt := false
	inConflictBlock := 0
	for ok {
		pt, pi := trimLineAndIndent(raw[ps:pe])
		if mk := isConflictMarkerLine(pt); mk != 0 {
			if mk == 3 {
				inConflictBlock++
			} else if mk == 1 && inConflictBlock > 0 {
				inConflictBlock--
			}
			ps, pe, ok = prevLineBounds(raw, ps)
			continue
		}
		if inConflictBlock > 0 || len(pt) == 0 {
			ps, pe, ok = prevLineBounds(raw, ps)
			continue
		}
		if pi == 0 && pt[0] == '}' {
			return declIdentity{}
		}
		if pi == 0 && pt[0] == ')' {
			endCh := pt[len(pt)-1]
			if endCh != '{' && endCh != ':' {
				nextOpensBrace := false
				if ns, ne, nok := nextLineBounds(raw, pe); nok && ns < gapOffset {
					nt, ni := trimLineAndIndent(raw[ns:ne])
					nextOpensBrace = ni == 0 && len(nt) > 0 && nt[0] == '{'
				}
				if !nextOpensBrace {
					return declIdentity{}
				}
			}
		}
		if pi == 0 && isTopLevelDecl(pt) {
			headerEnd, lastChar := resolveDeclHeaderEnd(raw, pe, pt, gapOffset)
			if gapOffset < headerEnd {
				return parseDeclIdentity(pt)
			}
			switch lastChar {
			case '{':
				return parseDeclIdentity(pt)
			case '(':
				if isParenGroupDecl(pt) {
					return parseDeclIdentity(pt)
				}
				return declIdentity{}
			case ':':
				if sawZeroIndentStmt {
					return declIdentity{}
				}
				ns, ne, nok := nextLineBounds(raw, gapOffset)
				for nok {
					nt, ni := trimLineAndIndent(raw[ns:ne])
					if len(nt) == 0 {
						ns, ne, nok = nextLineBounds(raw, ne)
						continue
					}
					if ni > 0 {
						return parseDeclIdentity(pt)
					}
					break
				}
				return declIdentity{}
			default:
				return declIdentity{}
			}
		}
		if pi == 0 && !isDocCommentPrefix(pt) {
			sawZeroIndentStmt = true
		}
		ps, pe, ok = prevLineBounds(raw, ps)
	}
	return declIdentity{}
}

func pureDeletionPreservesEnclosingDecl(sideDoc *Doc, sideLo int, outRaw []byte, outByteLo int) bool {
	var sideGap int
	if sideLo < sideDoc.NumLines() {
		sideGap = sideDoc.lineStart(sideLo)
	} else {
		sideGap = len(sideDoc.raw)
	}
	sideDecl := enclosingDeclBeforeOffset(sideDoc.raw, sideGap)
	outDecl := enclosingDeclBeforeOffset(outRaw, outByteLo)
	return sideDecl.equal(outDecl)
}

func hunkPreservesEnclosingDecl(baseDoc *Doc, outRaw []byte, h *contributedHunk) bool {
	// 1. Pure deletion from baseDoc: compare the declaration open across the deletion gap in sideDoc (and alsoDoc if coincident) vs outRaw.
	if h.sideLo == h.sideHi && h.outByteLo == h.outByteHi {
		if h.baseLo >= h.baseHi {
			return true
		}
		if !pureDeletionPreservesEnclosingDecl(h.sideDoc, h.sideLo, outRaw, h.outByteLo) {
			return false
		}
		if h.alsoDoc != nil && h.alsoLo == h.alsoHi {
			if !pureDeletionPreservesEnclosingDecl(h.alsoDoc, h.alsoLo, outRaw, h.outByteLo) {
				return false
			}
		}
		return true
	}

	// 2. Move-spliced hunk: verify unspliced gaps and each clean splice boundary.
	if h.hasSplices {
		outCur := h.outByteLo
		docCur := h.sideLo
		for _, sp := range h.splices {
			if sp.newLo > docCur {
				gapBytes := h.sideDoc.RangeBytes(docCur, sp.newLo)
				sByteLo := h.sideDoc.lineStart(docCur)
				if !sameByteRangeDeclsMatch(h.sideDoc.raw, sByteLo, sByteLo+len(gapBytes), outRaw, outCur, outCur+len(gapBytes)) {
					return false
				}
				outCur += len(gapBytes)
			}
			if sp.preConf == 0 && len(sp.repl) > 0 && sp.newHi > sp.newLo {
				// Find first non-blank line in sideDoc[sp.newLo:sp.newHi] and in outRaw[outCur:outCur+len(sp.repl)].
				sLine := sp.newLo
				h.sideDoc.ensureRangeMeta(sp.newLo, sp.newHi)
				for sLine < sp.newHi && (h.sideDoc.lineFlags(sLine)&lineFlagBlank) != 0 {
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
					sd := declOwnerAtLineStart(h.sideDoc.raw, h.sideDoc.lineStart(sLine))
					od := declOwnerAtLineStart(outRaw, oPos)
					if !sd.equal(od) {
						return false
					}
				}
			}
			outCur += len(sp.repl)
			if sp.newHi > docCur {
				docCur = sp.newHi
			}
		}
		if docCur < h.sideHi {
			gapBytes := h.sideDoc.RangeBytes(docCur, h.sideHi)
			sByteLo := h.sideDoc.lineStart(docCur)
			if !sameByteRangeDeclsMatch(h.sideDoc.raw, sByteLo, sByteLo+len(gapBytes), outRaw, outCur, outCur+len(gapBytes)) {
				return false
			}
		}
		return true
	}

	// 3. Direct hunk from sideDoc (and optional alsoDoc for coincident / token-merged hunks):
	if h.sideHi > h.sideLo {
		sByteLo := h.sideDoc.lineStart(h.sideLo)
		sByteHi := sByteLo + len(h.sideDoc.RangeBytes(h.sideLo, h.sideHi))
		if !sameByteRangeDeclsMatch(h.sideDoc.raw, sByteLo, sByteHi, outRaw, h.outByteLo, h.outByteHi) {
			return false
		}
	}
	if h.alsoDoc != nil && h.alsoHi > h.alsoLo {
		aByteLo := h.alsoDoc.lineStart(h.alsoLo)
		aByteHi := aByteLo + len(h.alsoDoc.RangeBytes(h.alsoLo, h.alsoHi))
		if !sameByteRangeDeclsMatch(h.alsoDoc.raw, aByteLo, aByteHi, outRaw, h.outByteLo, h.outByteHi) {
			return false
		}
	}
	return true
}

func enforceContributedHunkDecls(baseDoc *Doc, out []byte, hunks []contributedHunk, res *MergeResult, labels MergeLabels, eol string) []byte {
	var badIdx []int
	for i := range hunks {
		if !hunkPreservesEnclosingDecl(baseDoc, out, &hunks[i]) {
			badIdx = append(badIdx, i)
		}
	}
	if len(badIdx) == 0 {
		return out
	}
	rebuilt := make([]byte, 0, len(out)+len(badIdx)*64)
	cursor := 0
	for _, idx := range badIdx {
		h := &hunks[idx]
		rebuilt = append(rebuilt, out[cursor:h.outByteLo]...)
		rebuilt = appendConflictBlock(rebuilt, h.oursBytes, h.theirsBytes, labels, eol)
		res.Conflicts++
		cursor = h.outByteHi
	}
	rebuilt = append(rebuilt, out[cursor:]...)
	return rebuilt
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
	if lo >= hi || len(d.DelMoveByLn) < hi {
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

func editsTouchTopDecl(baseDoc, sideDoc *Doc, edits []baseEdit) bool {
	for _, e := range edits {
		if e.baseHi > e.baseLo {
			baseDoc.ensureRangeMeta(e.baseLo, e.baseHi)
			for ln := e.baseLo; ln < e.baseHi; ln++ {
				if (baseDoc.lineFlags(ln) & lineFlagTopDecl) != 0 {
					return true
				}
			}
		}
		if e.newHi > e.newLo {
			sideDoc.ensureRangeMeta(e.newLo, e.newHi)
			for ln := e.newLo; ln < e.newHi; ln++ {
				if (sideDoc.lineFlags(ln) & lineFlagTopDecl) != 0 {
					return true
				}
			}
		}
	}
	return false
}

func extractUniqueDeclsFromDoc(doc *Doc) ([]declIdentity, map[string]int) {
	n := doc.NumLines()
	doc.ensureRangeMeta(0, n)
	var list []declIdentity
	posByKey := make(map[string]int)
	var keyBuf [128]byte
	makeKey := func(id declIdentity) string {
		b := keyBuf[:0]
		b = append(b, id.recv...)
		b = append(b, 0)
		b = append(b, id.name...)
		return string(b)
	}
	for i := range n {
		if (doc.lineFlags(i) & lineFlagTopDecl) == 0 {
			continue
		}
		id := parseDeclIdentity(doc.LineTrimmed(i))
		if id.empty() {
			continue
		}
		k := makeKey(id)
		if prev, exists := posByKey[k]; exists {
			if prev >= 0 {
				posByKey[k] = -1 // duplicate declaration identifier in file
			}
			continue
		}
		posByKey[k] = len(list)
		list = append(list, id)
	}
	return list, posByKey
}

func extractUniqueDeclsFromRaw(raw []byte) map[string]int {
	posByKey := make(map[string]int)
	var keyBuf [128]byte
	makeKey := func(id declIdentity) string {
		b := keyBuf[:0]
		b = append(b, id.recv...)
		b = append(b, 0)
		b = append(b, id.name...)
		return string(b)
	}
	idx := 0
	cur := 0
	for cur < len(raw) {
		ls, le := lineBoundsAt(raw, cur)
		cur = le
		trim, indent := trimLineAndIndent(raw[ls:le])
		if indent != 0 || !isTopLevelDecl(trim) {
			continue
		}
		id := parseDeclIdentity(trim)
		if id.empty() {
			continue
		}
		k := makeKey(id)
		if prev, exists := posByKey[k]; exists {
			if prev >= 0 {
				posByKey[k] = -1
			}
			continue
		}
		posByKey[k] = idx
		idx++
	}
	return posByKey
}

func enforceDeclarationReorderSafety(
	baseDoc, oursDoc, theirsDoc *Doc,
	editsO, editsT []baseEdit,
	out []byte,
	res *MergeResult,
	labels MergeLabels,
	eol string,
) []byte {
	if len(editsO) == 0 || len(editsT) == 0 {
		return out
	}
	if !editsTouchTopDecl(baseDoc, oursDoc, editsO) || !editsTouchTopDecl(baseDoc, theirsDoc, editsT) {
		return out
	}

	baseList, baseMap := extractUniqueDeclsFromDoc(baseDoc)
	if len(baseList) < 2 {
		return out
	}
	_, oursMap := extractUniqueDeclsFromDoc(oursDoc)
	_, theirsMap := extractUniqueDeclsFromDoc(theirsDoc)
	mergedMap := extractUniqueDeclsFromRaw(out)

	var keyBuf [128]byte
	makeKey := func(id declIdentity) string {
		b := keyBuf[:0]
		b = append(b, id.recv...)
		b = append(b, 0)
		b = append(b, id.name...)
		return string(b)
	}

	var posO, posT, posM []int
	violated := false
	for _, id := range baseList {
		k := makeKey(id)
		if baseMap[k] < 0 {
			continue
		}
		po, okO := oursMap[k]
		pt, okT := theirsMap[k]
		if !okO || !okT || po < 0 || pt < 0 {
			continue
		}
		pm, okM := mergedMap[k]
		if !okM || pm < 0 {
			// A declaration present uniquely in base, ours, and theirs was lost or duplicated in merged.
			violated = true
			break
		}
		posO = append(posO, po)
		posT = append(posT, pt)
		posM = append(posM, pm)
	}

	k := len(posO)
	if !violated && (k < 2 || k > 1024) {
		return out
	}

	invO := func(a, b int) bool {
		if a == b {
			return false
		}
		if a < b {
			return posO[a] > posO[b]
		}
		return posO[b] > posO[a]
	}
	invT := func(a, b int) bool {
		if a == b {
			return false
		}
		if a < b {
			return posT[a] > posT[b]
		}
		return posT[b] > posT[a]
	}
	invM := func(a, b int) bool {
		if a == b {
			return false
		}
		if a < b {
			return posM[a] > posM[b]
		}
		return posM[b] > posM[a]
	}

	// Quick scan: check unanimity (Rule U) and whether both sides actually reordered common declarations.
	anyInvO, anyInvT := false, false
	parent := make([]int, k)
	for i := range k {
		parent[i] = i
	}
	var find func(int) int
	find = func(x int) int {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	union := func(a, b int) {
		ra, rb := find(a), find(b)
		if ra != rb {
			parent[rb] = ra
		}
	}

	for i := 0; i < k && !violated; i++ {
		for j := i + 1; j < k; j++ {
			io := invO(i, j)
			it := invT(i, j)
			im := invM(i, j)
			if im && !io && !it {
				violated = true
				break
			}
			if io {
				anyInvO = true
			}
			if it {
				anyInvT = true
			}
			if io || it {
				union(i, j)
			}
		}
	}

	if !violated && anyInvO && anyInvT {
		// Group vertices into connected components of Inv(ours) U Inv(theirs).
		compByRoot := make(map[int][]int)
		for i := range k {
			r := find(i)
			compByRoot[r] = append(compByRoot[r], i)
		}
		for _, comp := range compByRoot {
			if len(comp) < 2 {
				continue
			}
			cHasO, cHasT := false, false
			cSameOT := true
			cEqMO, cEqMT := true, true
			cSubOT, cSubTO := true, true
			for a := 0; a < len(comp); a++ {
				u := comp[a]
				for b := a + 1; b < len(comp); b++ {
					v := comp[b]
					io, it, im := invO(u, v), invT(u, v), invM(u, v)
					if io {
						cHasO = true
					}
					if it {
						cHasT = true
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
				continue
			}
			if cEqMT {
				if !cSubOT {
					violated = true
					break
				}
				// Verify every extra inversion in theirs \ ours operates cleanly without splitting an already-reordered pair in ours.
				for a := 0; a < len(comp) && !violated; a++ {
					for b := 0; b < len(comp) && !violated; b++ {
						u, v := comp[a], comp[b]
						if u == v || !invT(u, v) || invO(u, v) {
							continue
						}
						for _, w := range comp {
							if w == u || w == v {
								continue
							}
							if invO(u, w) && !invO(v, w) && !invT(v, w) {
								violated = true
								break
							}
						}
					}
				}
			} else if cEqMO {
				if !cSubTO {
					violated = true
					break
				}
				for a := 0; a < len(comp) && !violated; a++ {
					for b := 0; b < len(comp) && !violated; b++ {
						u, v := comp[a], comp[b]
						if u == v || !invO(u, v) || invT(u, v) {
							continue
						}
						for _, w := range comp {
							if w == u || w == v {
								continue
							}
							if invT(u, w) && !invT(v, w) && !invO(v, w) {
								violated = true
								break
							}
						}
					}
				}
			}
			if violated {
				break
			}
		}
	}

	if !violated {
		return out
	}

	cLo := min(editsO[0].baseLo, editsT[0].baseLo)
	cHi := max(editsO[len(editsO)-1].baseHi, editsT[len(editsT)-1].baseHi)
	for _, e := range editsO {
		cLo = min(cLo, e.baseLo)
		cHi = max(cHi, e.baseHi)
	}
	for _, e := range editsT {
		cLo = min(cLo, e.baseLo)
		cHi = max(cHi, e.baseHi)
	}
	oursSlice := materializeCluster(baseDoc, cLo, cHi, editsO)
	theirsSlice := materializeCluster(baseDoc, cLo, cHi, editsT)
	prefix := baseDoc.RangeBytes(0, cLo)
	suffix := baseDoc.RangeBytes(cHi, baseDoc.NumLines())
	rebuilt := make([]byte, 0, len(prefix)+len(oursSlice)+len(theirsSlice)+len(suffix)+64)
	rebuilt = append(rebuilt, prefix...)
	rebuilt = appendConflictBlock(rebuilt, oursSlice, theirsSlice, labels, eol)
	rebuilt = append(rebuilt, suffix...)
	res.Conflicts = 1
	res.TokensMerged = 0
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
