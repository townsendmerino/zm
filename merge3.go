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

	return sweepMergeEdits(baseDoc, editsO, editsT, transported, labels, eol, cfg)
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
		return sweepMergeEdits(subBase, editsMover, editsOther, 0, labels, eol, cfg)
	}
	return sweepMergeEdits(subBase, editsOther, editsMover, 0, labels, eol, cfg)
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

func canSafelyTransportMove(oldDoc *Doc, oLo, oHi int, newDoc *Doc, nLo, nHi int, mv *MovedBlock) bool {
	if mv.Exact || mv.TrimExact {
		return true
	}
	var stackOld, stackNew [4][]byte
	oldDecls := extractBlockDeclNames(oldDoc, oLo, oHi, stackOld[:0])
	newDecls := extractBlockDeclNames(newDoc, nLo, nHi, stackNew[:0])
	if len(oldDecls) > 0 || len(newDecls) > 0 {
		return slices.EqualFunc(oldDecls, newDecls, bytes.Equal)
	}
	return mv.Similarity >= 0.88
}

func extractBlockDeclNames(doc *Doc, lo, hi int, dst [][]byte) [][]byte {
	for i := lo; i < hi; i++ {
		if (doc.lineFlags(i) & lineFlagTopDecl) == 0 {
			continue
		}
		if name := parseDeclIdentifier(doc.LineTrimmed(i)); len(name) > 0 {
			dst = append(dst, name)
		}
	}
	return dst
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
					sub := sweepMergeEdits(subBase, eO, eT, 0, labels, eol, cfg)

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

func sweepMergeEdits(baseDoc *Doc, editsO, editsT []baseEdit, transported int, labels MergeLabels, eol string, cfg *diffConfig) *MergeResult {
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
			out = append(out, eo.repl...)
			res.Conflicts += eo.preConf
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
			out = append(out, et.repl...)
			res.Conflicts += et.preConf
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
			out = append(out, oursSlice...)
			basePos = cHi
			continue
		}

		if subConf == 0 && cfg.tokenMerge && cHi-cLo == 1 && isSingleLine(oursSlice) && isSingleLine(theirsSlice) {
			if tokMerged, ok := tryMergeSingleLineTokens(baseSlice, oursSlice, theirsSlice); ok {
				out = append(out, tokMerged...)
				res.TokensMerged++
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
	res.Merged = out
	res.HasConflicts = res.Conflicts > 0
	return res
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
