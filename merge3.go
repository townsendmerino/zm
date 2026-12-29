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
	MovesTransported int // number of moved blocks across which edits were cleanly merged
	TokensMerged     int // number of opt-in same-line non-overlapping token merges resolved
	Err              error
}

// Merge3 performs a move- and structure-aware 3-way merge of ours and theirs relative to base.
// When one branch moves a function/block (preserving its declaration identity and near-exact body)
// while the other branch edits that block in place, Merge3 transports and merges both sets of edits
// at the moved destination without false merge conflicts.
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
	if cfg.maxMemory > 0 {
		est := int64(len(base)+len(ours)+len(theirs)) + int64(bytes.Count(base, []byte{'\n'})+bytes.Count(ours, []byte{'\n'})+bytes.Count(theirs, []byte{'\n'})+3)*64
		if est > cfg.maxMemory {
			return &MergeResult{Err: ErrLimitExceeded}
		}
	}
	eol := detectDominantEOL(base, ours, theirs)
	return merge3Core(base, ours, theirs, labels, eol, &cfg, cfg.detectMoves)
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
	// Rebuild e.repl structurally from exact line indices in e.doc (immune to duplicate text or string literals!):
	slices.SortFunc(e.splices, func(a, b hunkSplice) int {
		if c := cmp.Compare(a.newLo, b.newLo); c != 0 {
			return c
		}
		return cmp.Compare(a.newHi, b.newHi)
	})
	var out []byte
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

func merge3Core(base, ours, theirs []byte, labels MergeLabels, eol string, cfg *diffConfig, allowMoveTransport bool) *MergeResult {
	if bytes.Equal(ours, theirs) {
		return &MergeResult{Merged: bytes.Clone(ours)}
	}
	if bytes.Equal(base, ours) {
		return &MergeResult{Merged: bytes.Clone(theirs)}
	}
	if bytes.Equal(base, theirs) {
		return &MergeResult{Merged: bytes.Clone(ours)}
	}

	baseDoc := ScanDoc(base)
	oursDoc := ScanDoc(ours)
	theirsDoc := ScanDoc(theirs)

	diffCfg := *cfg
	diffCfg.detectMoves = allowMoveTransport
	dOurs := diffScannedDocs(baseDoc, oursDoc, &diffCfg)
	dTheirs := diffScannedDocs(baseDoc, theirsDoc, &diffCfg)

	editsO := extractBaseEdits(oursDoc, dOurs.Spans)
	editsT := extractBaseEdits(theirsDoc, dTheirs.Spans)

	transported := 0
	if allowMoveTransport && (len(dOurs.Moves) > 0 || len(dTheirs.Moves) > 0) {
		editsO, editsT, transported = transportMovedEdits(
			baseDoc, oursDoc, theirsDoc,
			dOurs, dTheirs,
			editsO, editsT,
			labels, eol, cfg,
		)
	}

	return sweepMergeEdits(baseDoc, editsO, editsT, transported, labels, eol, cfg)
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
			repl:   bytes.Clone(newDoc.RangeBytes(nLo, nHi)),
		})
	}
	return edits
}

// canSafelyTransportMove guards automatic 3-way merge code rewriting against coincidental body similarity
// (such as deleting `func Foo` and adding a similar `func Bar`). Top-level declarations must preserve
// their exact identifier name(s), and anonymous blocks require >= 0.88 similarity.
func canSafelyTransportMove(oldDoc *Doc, oLo, oHi int, newDoc *Doc, nLo, nHi int, mv *MovedBlock) bool {
	if mv.Exact || mv.TrimExact {
		return true
	}
	oldDecls := extractBlockDeclNames(oldDoc, oLo, oHi)
	newDecls := extractBlockDeclNames(newDoc, nLo, nHi)
	if len(oldDecls) > 0 || len(newDecls) > 0 {
		// Top-level declarations preserving exact declaration identifier(s) (e.g. `func F1` -> `func F1`)
		// can safely transport across any detected move similarity (>= defaultMoveSimTh = 0.55).
		return slices.Equal(oldDecls, newDecls)
	}
	return mv.Similarity >= 0.88
}

func extractBlockDeclNames(doc *Doc, lo, hi int) []string {
	var names []string
	for i := lo; i < hi; i++ {
		if (doc.lines[i].flags & lineFlagTopDecl) == 0 {
			continue
		}
		if name := parseDeclIdentifier(doc.LineTrimmed(i)); name != "" {
			names = append(names, name)
		}
	}
	return names
}

func parseDeclIdentifier(trim []byte) string {
	rest := trim
	for _, p := range topDeclPrefixes {
		if bytes.HasPrefix(trim, p) {
			rest = trim[len(p):]
			if bytes.Equal(p, []byte("impl<")) {
				// Skip generic `<...>` on `impl<T> Type`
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
	// Skip Go method receiver `(s *Server)` before method name:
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
	return string(rest[:end])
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

	// 1. Check dual moves across ALL detected moves first (so lower-similarity dual moves still flag divergent destinations!):
	usedOursRaw := make([]bool, len(dOurs.Moves))
	usedTheirsRaw := make([]bool, len(dTheirs.Moves))

	for oi := range dOurs.Moves {
		mvO := &dOurs.Moves[oi]
		safeO := canSafelyTransportMove(baseDoc, mvO.OldStart, mvO.OldEnd, oursDoc, mvO.NewStart, mvO.NewEnd, mvO)
		for ti := range dTheirs.Moves {
			if usedTheirsRaw[ti] {
				continue
			}
			mvT := &dTheirs.Moves[ti]
			if !rangesOverlap(mvO.OldStart, mvO.OldEnd, mvT.OldStart, mvT.OldEnd) {
				continue
			}
			safeT := canSafelyTransportMove(baseDoc, mvT.OldStart, mvT.OldEnd, theirsDoc, mvT.NewStart, mvT.NewEnd, mvT)
			if !safeO && !safeT {
				continue
			}
			usedOursRaw[oi] = true
			usedTheirsRaw[ti] = true

			// Case 1A: Exact same base block moved to the EXACT SAME pure-insertion destination anchor!
			if safeO && safeT && mvO.OldStart == mvT.OldStart && mvO.OldEnd == mvT.OldEnd && mvO.AnchorOld == mvT.AnchorOld {
				dIdxO := findEditContainingNewRange(editsO, mvO.NewStart, mvO.NewEnd)
				dIdxT := findEditContainingNewRange(editsT, mvT.NewStart, mvT.NewEnd)
				if dIdxO >= 0 && dIdxT >= 0 &&
					editsO[dIdxO].baseLo == editsO[dIdxO].baseHi &&
					editsT[dIdxT].baseLo == editsT[dIdxT].baseHi &&
					editsO[dIdxO].newLo == mvO.NewStart && editsO[dIdxO].newHi == mvO.NewEnd &&
					editsT[dIdxT].newLo == mvT.NewStart && editsT[dIdxT].newHi == mvT.NewEnd &&
					markRange(mvO.OldStart, mvO.OldEnd) {
					sub := merge3Core(
						baseDoc.RangeBytes(mvO.OldStart, mvO.OldEnd),
						oursDoc.RangeBytes(mvO.NewStart, mvO.NewEnd),
						theirsDoc.RangeBytes(mvT.NewStart, mvT.NewEnd),
						labels, eol, cfg, false,
					)
					editsO[dIdxO].addSplice(hunkSplice{
						newLo:   mvO.NewStart,
						newHi:   mvO.NewEnd,
						repl:    sub.Merged,
						preConf: sub.Conflicts,
					})
					editsT = slices.Delete(editsT, dIdxT, dIdxT+1)
					transported++
					break
				}
			}

			// Case 1B: Divergent move destinations (`mvO.AnchorOld != mvT.AnchorOld`) -> raise explicit move conflict!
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

	// 2. Single-side move + other-side in-place edits (or modify/move vs wholesale delete conflict!):
	processOneDirection := func(
		rawMoves []MovedBlock,
		used []bool,
		moverDoc *Doc,
		moverEdits, otherEdits *[]baseEdit,
		otherDiff *DiffResult,
		moverIsOurs bool,
	) {
		for i := range rawMoves {
			if used[i] {
				continue
			}
			mv := &rawMoves[i]
			if !canSafelyTransportMove(baseDoc, mv.OldStart, mv.OldEnd, moverDoc, mv.NewStart, mv.NewEnd, mv) {
				continue
			}
			S, E := mv.OldStart, mv.OldEnd

			otherMovedAny := false
			for ln := S; ln < E; ln++ {
				if otherDiff.DelMoveByLn[ln] > 0 {
					otherMovedAny = true
					break
				}
			}
			if otherMovedAny {
				continue
			}
			effS, effE, okContained := expandContainedBlankBounds(baseDoc, *otherEdits, S, E)
			if !okContained {
				continue
			}
			destEditIdx := findEditContainingNewRange(*moverEdits, mv.NewStart, mv.NewEnd)
			if destEditIdx < 0 {
				continue
			}
			if !markRange(effS, effE) {
				continue
			}

			otherInPlace, hadOtherInnerEdits, inheritedConf := reconstructOtherInPlace(baseDoc, *otherEdits, S, E, effS, effE)
			moverBlock := moverDoc.RangeBytes(mv.NewStart, mv.NewEnd)
			baseBlock := baseDoc.RangeBytes(S, E)

			// High #3 guard: if `other` wholesale-deleted `[S, E)` (`otherInPlace` is empty/blank) while `mover`
			// moved AND modified `[S, E)`, raise an explicit modify/delete conflict rather than silently reviving `F`!
			if hadOtherInnerEdits && len(bytes.TrimSpace(otherInPlace)) == 0 && len(bytes.TrimSpace(baseBlock)) > 0 {
				if !mv.Exact {
					var conf []byte
					if moverIsOurs {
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
					// Pure exact move in one branch vs intentional deletion in the other branch: honor deletion!
					(*moverEdits)[destEditIdx].addSplice(hunkSplice{
						newLo:   mv.NewStart,
						newHi:   mv.NewEnd,
						repl:    nil,
						preConf: inheritedConf,
					})
				}
				*otherEdits = consumeEditsInside(*otherEdits, effS, effE)
				transported++
				continue
			}

			var sub *MergeResult
			if moverIsOurs {
				sub = merge3Core(baseBlock, moverBlock, otherInPlace, labels, eol, cfg, false)
			} else {
				sub = merge3Core(baseBlock, otherInPlace, moverBlock, labels, eol, cfg, false)
			}

			(*moverEdits)[destEditIdx].addSplice(hunkSplice{
				newLo:   mv.NewStart,
				newHi:   mv.NewEnd,
				repl:    sub.Merged,
				preConf: sub.Conflicts + inheritedConf,
			})
			*otherEdits = consumeEditsInside(*otherEdits, effS, effE)
			if hadOtherInnerEdits || !mv.Exact {
				transported++
			}
		}
	}

	processOneDirection(dOurs.Moves, usedOursRaw, oursDoc, &editsO, &editsT, dTheirs, true)
	processOneDirection(dTheirs.Moves, usedTheirsRaw, theirsDoc, &editsT, &editsO, dOurs, false)

	return editsO, editsT, transported
}

func findEditContainingNewRange(edits []baseEdit, nLo, nHi int) int {
	for i := range edits {
		if edits[i].newLo <= nLo && edits[i].newHi >= nHi {
			return i
		}
	}
	return -1
}

// expandContainedBlankBounds checks that every edit in `edits` overlapping `[S, E)` either lies
// within `[S, E)` or extends outside `[S, E)` ONLY across blank lines (e.g. when one branch deletes
// a function together with its trailing blank separator line).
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
				if (baseDoc.lines[k].flags & lineFlagBlank) == 0 {
					return S, E, false
				}
			}
			effS = min(effS, e.baseLo)
		}
		if e.baseHi > E {
			for k := E; k < e.baseHi; k++ {
				if (baseDoc.lines[k].flags & lineFlagBlank) == 0 {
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
	var out []byte
	cur := S
	hadEdits := false
	inheritedConf := 0
	for _, e := range edits {
		if !isEditInsideBlock(e, effS, effE) {
			continue
		}
		hadEdits = true
		inheritedConf += e.preConf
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
	return out, hadEdits, inheritedConf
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
	var out []byte
	basePos := 0
	io, it := 0, 0

	for io < len(editsO) || it < len(editsT) {
		if it >= len(editsT) || (io < len(editsO) && editsStrictBefore(editsO[io], editsT[it])) {
			eo := editsO[io]
			if eo.baseLo > basePos {
				out = append(out, baseDoc.RangeBytes(basePos, eo.baseLo)...)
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
			out = append(out, et.repl...)
			res.Conflicts += et.preConf
			basePos = et.baseHi
			it++
			continue
		}

		// Overlapping or missing-trailing-newline-adjacent edits between ours and theirs:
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
			// Sub-slices already carry embedded conflict markers from move transport!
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
	// C1 guard: if `a` stripped the trailing '\n' right where `b` begins (`a.baseHi == b.baseLo`)
	// and `b` emits bytes without any separating base lines in between, `a` and `b` would glue lines together!
	if a.baseHi == b.baseLo && len(a.repl) > 0 && a.repl[len(a.repl)-1] != '\n' && len(b.repl) > 0 {
		return false
	}
	return true
}

func materializeCluster(baseDoc *Doc, cLo, cHi int, edits []baseEdit) []byte {
	var out []byte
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
	tBase := TokenizeLine(baseLine, nil)
	tOurs := TokenizeLine(oursLine, nil)
	tTheirs := TokenizeLine(theirsLine, nil)

	spO := DiffTokens(tBase, tOurs)
	spT := DiffTokens(tBase, tTheirs)

	type tokEdit struct {
		bLo, bHi int
		repl     []Token
	}
	extract := func(toks []Token, spans []TokenSpan) []tokEdit {
		var list []tokEdit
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
			list = append(list, tokEdit{bLo: bLo, bHi: bHi, repl: toks[nLo:nHi]})
		}
		return list
	}

	eo := extract(tOurs, spO)
	et := extract(tTheirs, spT)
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

	type taggedTokEdit struct {
		bLo, bHi int
		repl     []Token
	}
	all := make([]taggedTokEdit, 0, len(eo)+len(et))
	for _, a := range eo {
		all = append(all, taggedTokEdit(a))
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
			all = append(all, taggedTokEdit(b))
		}
	}
	slices.SortFunc(all, func(a, b taggedTokEdit) int {
		if c := cmp.Compare(a.bLo, b.bLo); c != 0 {
			return c
		}
		return cmp.Compare(a.bHi, b.bHi)
	})

	var out []byte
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
