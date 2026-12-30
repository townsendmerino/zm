package zm

import "bytes"

// OpKind identifies an edit operation over line or token ranges.
type OpKind uint8

const (
	OpEqual OpKind = iota
	OpDelete
	OpInsert
)

// LineSpan represents an edit operation aligning a[OldStart:OldEnd] with b[NewStart:NewEnd].
type LineSpan struct {
	Kind     OpKind
	OldStart int
	OldEnd   int
	NewStart int
	NewEnd   int
}

func rawLineEqual(a *Doc, ai int, b *Doc, bi int) bool {
	if a.lineLen(ai) != b.lineLen(bi) {
		return false
	}
	return bytes.Equal(a.LineBytes(ai), b.LineBytes(bi))
}

func linesEqualExact(a *Doc, ai int, b *Doc, bi int) bool {
	if a.lines[ai].hashExact != b.lines[bi].hashExact || a.lineLen(ai) != b.lineLen(bi) {
		return false
	}
	return bytes.Equal(a.LineBytes(ai), b.LineBytes(bi))
}

type idSlot struct {
	firstIdx int32
	count    uint16
	gen      uint16
}

type internBucket struct {
	hash   uint64
	lineIx int32
	eqID   uint32
}

// histogramState holds reusable pointer-free scratch tables across the entire Histogram LCS + Myers recursion tree.
type histogramState struct {
	eqA         []uint32
	eqB         []uint32
	flagsA      []uint8
	slots       []idSlot
	nextInChain []int32
	internTbl   []internBucket
	myersV      []int16
	myersTrace  []int16
	hirschV     []int32
	gen         uint16
}

func ensureSliceLen[T any](s []T, n int) []T {
	if cap(s) >= n {
		return s[:n]
	}
	return make([]T, n)
}

func (st *histogramState) internMiddle(a *Doc, aBase, aEnd int, b *Doc, bBase, bEnd int) {
	nA := aEnd - aBase
	nB := bEnd - bBase
	st.eqA = ensureSliceLen(st.eqA, nA)
	st.flagsA = ensureSliceLen(st.flagsA, nA)
	st.eqB = ensureSliceLen(st.eqB, nB)
	st.nextInChain = ensureSliceLen(st.nextInChain, nA)

	tblSize := 16
	for tblSize < nA*2 {
		tblSize <<= 1
	}
	st.internTbl = ensureSliceLen(st.internTbl, tblSize)
	clear(st.internTbl)
	mask := uint64(tblSize - 1)

	var numUnique uint32
	for i := range nA {
		ai := aBase + i
		ln := a.lines[ai]
		st.flagsA[i] = uint8(ln.lenAndFlags >> lineFlagShift)
		h := ln.hashExact
		slot := (h ^ (h >> 32)) & mask
		for {
			bkt := &st.internTbl[slot]
			if bkt.eqID == 0 {
				numUnique++
				bkt.hash = h
				bkt.lineIx = int32(ai)
				bkt.eqID = numUnique
				st.eqA[i] = numUnique
				break
			}
			if bkt.hash == h && rawLineEqual(a, ai, a, int(bkt.lineIx)) {
				st.eqA[i] = bkt.eqID
				break
			}
			slot = (slot + 1) & mask
		}
	}

	for j := range nB {
		bi := bBase + j
		h := b.lines[bi].hashExact
		slot := (h ^ (h >> 32)) & mask
		for {
			bkt := &st.internTbl[slot]
			if bkt.eqID == 0 {
				st.eqB[j] = 0
				break
			}
			if bkt.hash == h && rawLineEqual(a, int(bkt.lineIx), b, bi) {
				st.eqB[j] = bkt.eqID
				break
			}
			slot = (slot + 1) & mask
		}
	}

	needSlots := int(numUnique) + 1
	if cap(st.slots) < needSlots {
		st.slots = make([]idSlot, needSlots)
		st.gen = 0
	} else {
		st.slots = st.slots[:needSlots]
	}
}

// diffDocsHistogram computes a structurally anchored line diff between a and b using
// linear-space Histogram Patience LCS with bounded Myers DP and structural hunk-slider normalization.
func diffDocsHistogram(a, b *Doc) []LineSpan {
	return diffDocsHistogramAffix(a, b, 0, 0, nil)
}

func diffDocsHistogramAffix(a, b *Doc, prefLines, suffLines int, st *histogramState) []LineSpan {
	aLo, aHi := prefLines, len(a.lines)-suffLines
	bLo, bHi := prefLines, len(b.lines)-suffLines

	for aLo < aHi && bLo < bHi && linesEqualExact(a, aLo, b, bLo) {
		aLo++
		bLo++
	}
	for aHi > aLo && bHi > bLo && linesEqualExact(a, aHi-1, b, bHi-1) {
		aHi--
		bHi--
	}

	out := make([]LineSpan, 0, 16)
	if aLo > 0 {
		out = append(out, LineSpan{
			Kind:     OpEqual,
			OldStart: 0,
			OldEnd:   aLo,
			NewStart: 0,
			NewEnd:   bLo,
		})
	}

	if aLo < aHi || bLo < bHi {
		if aLo == aHi {
			out = append(out, LineSpan{Kind: OpInsert, OldStart: aLo, OldEnd: aLo, NewStart: bLo, NewEnd: bHi})
		} else if bLo == bHi {
			out = append(out, LineSpan{Kind: OpDelete, OldStart: aLo, OldEnd: aHi, NewStart: bLo, NewEnd: bLo})
		} else {
			var localSt histogramState
			if st == nil {
				st = &localSt
			}
			st.internMiddle(a, aLo, aHi, b, bLo, bHi)
			st.histogramRecurse(aLo, bLo, 0, aHi-aLo, 0, bHi-bLo, 0, &out)
		}
	}

	if aHi < len(a.lines) {
		out = append(out, LineSpan{
			Kind:     OpEqual,
			OldStart: aHi,
			OldEnd:   len(a.lines),
			NewStart: bHi,
			NewEnd:   len(b.lines),
		})
	}

	spans := coalesceLineSpans(out)
	return normalizeHunkSliders(a, b, spans)
}

// normalizeHunkSliders shifts ambiguous pure-delete and pure-insert hunks backward or forward
// across identical boundary lines so hunks align cleanly on top-level declarations, doc-comments,
// and closing scope boundaries.
func normalizeHunkSliders(a, b *Doc, spans []LineSpan) []LineSpan {
	out := make([]LineSpan, 0, len(spans)+4)
	for i := 0; i < len(spans); i++ {
		sp := spans[i]
		if sp.Kind == OpEqual {
			out = append(out, sp)
			continue
		}
		prevIsEdit := len(out) > 0 && out[len(out)-1].Kind != OpEqual
		nextIsEdit := i+1 < len(spans) && spans[i+1].Kind != OpEqual
		if prevIsEdit || nextIsEdit {
			out = append(out, sp)
			continue
		}

		var doc *Doc
		var lo, hi int
		if sp.Kind == OpDelete {
			doc = a
			lo, hi = sp.OldStart, sp.OldEnd
		} else {
			doc = b
			lo, hi = sp.NewStart, sp.NewEnd
		}
		hLen := hi - lo
		if hLen <= 0 {
			continue
		}

		minLo := lo
		if len(out) > 0 && out[len(out)-1].Kind == OpEqual {
			prevEqLen := out[len(out)-1].OldEnd - out[len(out)-1].OldStart
			limit := lo - prevEqLen
			for minLo > limit && rawLineEqual(doc, minLo-1, doc, minLo+hLen-1) {
				minLo--
			}
		}
		maxLo := lo
		if i+1 < len(spans) && spans[i+1].Kind == OpEqual {
			nextEqLen := spans[i+1].OldEnd - spans[i+1].OldStart
			limit := lo + nextEqLen
			for maxLo < limit && rawLineEqual(doc, maxLo, doc, maxLo+hLen) {
				maxLo++
			}
		}
		if minLo == maxLo {
			out = append(out, sp)
			continue
		}

		// Ensure lazy affix metadata is populated across the full candidate slide range and its boundary lines.
		doc.ensureRangeMeta(minLo-1, maxLo+hLen+1)

		bestLo := lo
		bestScore := scoreSliderBoundary(doc, lo, lo+hLen)
		for candLo := minLo; candLo <= maxLo; candLo++ {
			sc := scoreSliderBoundary(doc, candLo, candLo+hLen)
			if sc > bestScore || (sc == bestScore && candLo > bestLo) {
				bestScore = sc
				bestLo = candLo
			}
		}
		delta := bestLo - lo
		if delta == 0 {
			out = append(out, sp)
			continue
		}

		if delta < 0 {
			k := -delta
			out[len(out)-1].OldEnd -= k
			out[len(out)-1].NewEnd -= k
			sp.OldStart -= k
			sp.OldEnd -= k
			sp.NewStart -= k
			sp.NewEnd -= k
			out = append(out, sp)
			if i+1 < len(spans) && spans[i+1].Kind == OpEqual {
				spans[i+1].OldStart -= k
				spans[i+1].NewStart -= k
			} else {
				out = append(out, LineSpan{
					Kind:     OpEqual,
					OldStart: sp.OldEnd,
					OldEnd:   sp.OldEnd + k,
					NewStart: sp.NewEnd,
					NewEnd:   sp.NewEnd + k,
				})
			}
		} else {
			k := delta
			if len(out) > 0 && out[len(out)-1].Kind == OpEqual {
				out[len(out)-1].OldEnd += k
				out[len(out)-1].NewEnd += k
			} else {
				out = append(out, LineSpan{
					Kind:     OpEqual,
					OldStart: sp.OldStart,
					OldEnd:   sp.OldStart + k,
					NewStart: sp.NewStart,
					NewEnd:   sp.NewStart + k,
				})
			}
			sp.OldStart += k
			sp.OldEnd += k
			sp.NewStart += k
			sp.NewEnd += k
			out = append(out, sp)
			spans[i+1].OldStart += k
			spans[i+1].NewStart += k
		}
	}
	return coalesceLineSpans(out)
}

func scoreSliderBoundary(doc *Doc, lo, hi int) int {
	score := 0
	n := len(doc.lines)
	if lo == 0 || hi == n {
		score += 40
	}
	if lo > 0 {
		if (doc.lineFlags(lo-1) & lineFlagBlank) != 0 {
			score += 60
		} else {
			trim, indent := trimLineAndIndent(doc.LineBytes(lo - 1))
			if indent == 0 && len(trim) == 1 && trim[0] == '}' {
				score += 45
			}
		}
	}
	firstFl := doc.lineFlags(lo)
	if (firstFl & lineFlagTopDecl) != 0 {
		score += 120
	} else {
		trim, indent := trimLineAndIndent(doc.LineBytes(lo))
		if indent == 0 && isCommentTrim(trim) {
			k := lo + 1
			for k < hi {
				tk, ik := trimLineAndIndent(doc.LineBytes(k))
				if ik != 0 || !isCommentTrim(tk) {
					break
				}
				k++
			}
			if k < hi && (doc.lineFlags(k)&lineFlagTopDecl) != 0 {
				score += 130
			} else {
				score += 40
			}
		} else if indent > 0 {
			score -= 80
		}
	}

	if (doc.lineFlags(hi-1) & lineFlagBlank) != 0 {
		score += 50
	} else {
		trim, indent := trimLineAndIndent(doc.LineBytes(hi - 1))
		if indent == 0 && len(trim) == 1 && trim[0] == '}' {
			score += 50
		}
	}
	return score
}

func isCommentTrim(t []byte) bool {
	if len(t) == 0 {
		return false
	}
	switch t[0] {
	case '#', '*', '@':
		return true
	case '/':
		return len(t) >= 2 && (t[1] == '/' || t[1] == '*')
	default:
		return false
	}
}

const (
	maxHistogramFreq  = 64
	maxHistogramDepth = 64
	myersLeafCap      = 96
)

func (st *histogramState) histogramRecurse(aBase, bBase, aLo, aHi, bLo, bHi, depth int, out *[]LineSpan) {
	eqA, eqB := st.eqA, st.eqB

	origALo, origBLo := aLo, bLo
	for aLo < aHi && bLo < bHi && eqA[aLo] == eqB[bLo] {
		aLo++
		bLo++
	}
	if aLo > origALo {
		*out = append(*out, LineSpan{
			Kind:     OpEqual,
			OldStart: aBase + origALo,
			OldEnd:   aBase + aLo,
			NewStart: bBase + origBLo,
			NewEnd:   bBase + bLo,
		})
	}

	origAHi, origBHi := aHi, bHi
	for aHi > aLo && bHi > bLo && eqA[aHi-1] == eqB[bHi-1] {
		aHi--
		bHi--
	}

	if aLo == aHi {
		if bLo < bHi {
			*out = append(*out, LineSpan{Kind: OpInsert, OldStart: aBase + aLo, OldEnd: aBase + aLo, NewStart: bBase + bLo, NewEnd: bBase + bHi})
		}
	} else if bLo == bHi {
		*out = append(*out, LineSpan{Kind: OpDelete, OldStart: aBase + aLo, OldEnd: aBase + aHi, NewStart: bBase + bLo, NewEnd: bBase + bLo})
	} else {
		nA := aHi - aLo
		nB := bHi - bLo
		if nA+nB <= myersLeafCap {
			st.myersLeafLines(aBase, bBase, aLo, aHi, bLo, bHi, out)
		} else if depth >= maxHistogramDepth {
			emitFallbackChange(aBase+aLo, aBase+aHi, bBase+bLo, bBase+bHi, out)
		} else {
			bestA, bestB, bestLen, found := st.findHistogramAnchor(aLo, aHi, bLo, bHi, maxHistogramFreq, true)
			if !found && nA+nB > 512 {
				bestA, bestB, bestLen, found = st.findMiddleSnake(aLo, aHi, bLo, bHi, 256)
				if !found {
					bestA, bestB, bestLen, found = st.findHistogramAnchor(aLo, aHi, bLo, bHi, 65535, false)
				}
			}
			if !found {
				if nA+nB <= 512 {
					st.myersLeafLines(aBase, bBase, aLo, aHi, bLo, bHi, out)
				} else {
					emitFallbackChange(aBase+aLo, aBase+aHi, bBase+bLo, bBase+bHi, out)
				}
			} else {
				st.histogramRecurse(aBase, bBase, aLo, bestA, bLo, bestB, depth+1, out)
				if bestLen > 0 {
					*out = append(*out, LineSpan{
						Kind:     OpEqual,
						OldStart: aBase + bestA,
						OldEnd:   aBase + bestA + bestLen,
						NewStart: bBase + bestB,
						NewEnd:   bBase + bestB + bestLen,
					})
				}
				st.histogramRecurse(aBase, bBase, bestA+bestLen, aHi, bestB+bestLen, bHi, depth+1, out)
			}
		}
	}

	if origAHi > aHi {
		*out = append(*out, LineSpan{
			Kind:     OpEqual,
			OldStart: aBase + aHi,
			OldEnd:   aBase + origAHi,
			NewStart: bBase + bHi,
			NewEnd:   bBase + origBHi,
		})
	}
}

// findMiddleSnake implements Myers (1986) Fig. 4b linear-space bidirectional shortest-edit-script splitting
// bounded to limitD steps from each end, resolving high-frequency repeated boilerplate files optimally.
func (st *histogramState) findMiddleSnake(aLo, aHi, bLo, bHi, limitD int) (sA, sB, mLen int, ok bool) {
	n := aHi - aLo
	m := bHi - bLo
	if n <= 0 || m <= 0 {
		return 0, 0, 0, false
	}
	maxD := min((n+m+1)/2, limitD)
	stride := 2*(maxD+2) + 1
	offset := maxD + 2
	st.hirschV = ensureSliceLen(st.hirschV, stride*2)
	for i := range st.hirschV {
		st.hirschV[i] = -1
	}
	vf := st.hirschV[:stride]
	vb := st.hirschV[stride : stride*2]
	vf[offset+1] = 0
	vb[offset+1] = 0

	eqA := st.eqA[aLo:aHi]
	eqB := st.eqB[bLo:bHi]
	delta := n - m
	odd := (delta & 1) != 0

	bestPen := int(^uint(0) >> 1)
	consider := func(cSA, cSB, cLen int) {
		if (cSA <= aLo && cSB <= bLo) || (cSA+cLen >= aHi && cSB+cLen >= bHi) {
			return
		}
		aMid2 := (cSA-aLo)*2 + cLen
		bMid2 := (cSB-bLo)*2 + cLen
		pen := absInt(aMid2-n) + absInt(bMid2-m) + absInt((aMid2-bMid2)-delta)*4 - cLen*2
		if !ok || pen < bestPen {
			ok = true
			bestPen = pen
			sA, sB, mLen = cSA, cSB, cLen
		}
	}

	for d := 0; d <= maxD; d++ {
		for k := -d; k <= d; k += 2 {
			var xStart int
			if k == -d || (k != d && vf[offset+k-1] < vf[offset+k+1]) {
				if vf[offset+k+1] < 0 {
					continue
				}
				xStart = int(vf[offset+k+1])
			} else {
				if vf[offset+k-1] < 0 {
					continue
				}
				xStart = int(vf[offset+k-1]) + 1
			}
			yStart := xStart - k
			if xStart > n || yStart < 0 || yStart > m {
				continue
			}
			x, y := xStart, yStart
			for x < n && y < m && eqA[x] == eqB[y] {
				x++
				y++
			}
			vf[offset+k] = int32(x)
			if odd {
				rk := delta - k
				if rk >= -(d-1) && rk <= d-1 && vb[offset+rk] >= 0 && x+int(vb[offset+rk]) >= n {
					consider(aLo+xStart, bLo+yStart, x-xStart)
				}
			}
		}
		if ok {
			return sA, sB, mLen, true
		}

		for rk := -d; rk <= d; rk += 2 {
			var rxStart int
			if rk == -d || (rk != d && vb[offset+rk-1] < vb[offset+rk+1]) {
				if vb[offset+rk+1] < 0 {
					continue
				}
				rxStart = int(vb[offset+rk+1])
			} else {
				if vb[offset+rk-1] < 0 {
					continue
				}
				rxStart = int(vb[offset+rk-1]) + 1
			}
			ryStart := rxStart - rk
			if rxStart > n || ryStart < 0 || ryStart > m {
				continue
			}
			rx, ry := rxStart, ryStart
			for rx < n && ry < m && eqA[n-1-rx] == eqB[m-1-ry] {
				rx++
				ry++
			}
			vb[offset+rk] = int32(rx)
			if !odd {
				k := delta - rk
				if k >= -d && k <= d && vf[offset+k] >= 0 && int(vf[offset+k])+rx >= n {
					consider(aLo+(n-rx), bLo+(m-ry), rx-rxStart)
				}
			}
		}
		if ok {
			return sA, sB, mLen, true
		}
	}
	return 0, 0, 0, false
}

func emitFallbackChange(aLo, aHi, bLo, bHi int, out *[]LineSpan) {
	if aHi > aLo {
		*out = append(*out, LineSpan{Kind: OpDelete, OldStart: aLo, OldEnd: aHi, NewStart: bLo, NewEnd: bLo})
	}
	if bHi > bLo {
		*out = append(*out, LineSpan{Kind: OpInsert, OldStart: aHi, OldEnd: aHi, NewStart: bLo, NewEnd: bHi})
	}
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func (st *histogramState) findHistogramAnchor(aLo, aHi, bLo, bHi int, freqCap uint16, requireSubstantive bool) (bestA, bestB, bestLen int, found bool) {
	const maxChainSteps = 64
	st.gen++
	if st.gen == 0 {
		clear(st.slots[:cap(st.slots)])
		st.gen = 1
	}
	gen := st.gen
	eqA, eqB, flagsA := st.eqA, st.eqB, st.flagsA
	slots := st.slots
	nextInChain := st.nextInChain

	for i := aHi - 1; i >= aLo; i-- {
		id := eqA[i]
		sl := &slots[id]
		if sl.gen != gen {
			sl.gen = gen
			sl.firstIdx = int32(i)
			sl.count = 1
			nextInChain[i] = -1
		} else {
			nextInChain[i] = sl.firstIdx
			sl.firstIdx = int32(i)
			if sl.count < 65535 {
				sl.count++
			}
		}
	}

	nA := aHi - aLo
	nB := max(1, bHi-bLo)
	aMid2 := aLo + aHi
	bMid2 := bLo + bHi
	bestScore := -1
	bestPenalty := 0
	bi := bLo
	for bi < bHi {
		id := eqB[bi]
		if id == 0 {
			bi++
			continue
		}
		sl := &slots[id]
		if sl.gen != gen || sl.count > freqCap {
			bi++
			continue
		}

		if sl.count > maxChainSteps {
			targetA := aLo + int(int64(bi-bLo)*int64(nA)/int64(nB))
			windowLines := max(16, int(int64(nA)*24/int64(sl.count)))
			minA := targetA - windowLines
			for int(sl.firstIdx) < minA {
				nxt := nextInChain[sl.firstIdx]
				if nxt < 0 {
					break
				}
				sl.firstIdx = nxt
			}
		}

		nextBi := bi + 1
		cnt := int(sl.count)
		steps := 0
		for ai := int(sl.firstIdx); ai >= 0 && steps < maxChainSteps; ai = int(nextInChain[ai]) {
			steps++
			sA, sB := ai, bi
			for sA > aLo && sB > bLo && eqA[sA-1] == eqB[sB-1] {
				sA--
				sB--
			}
			eA, eB := ai+1, bi+1
			for eA < aHi && eB < bHi && eqA[eA] == eqB[eB] {
				eA++
				eB++
			}
			if eB > nextBi {
				nextBi = eB
			}
			mLen := eA - sA

			substantive := 0
			topDecls := 0
			for k := sA; k < eA; k++ {
				fl := flagsA[k]
				if (fl & lineFlagBoilerplate) == 0 {
					substantive++
				}
				if (fl & lineFlagTopDecl) != 0 {
					topDecls++
				}
			}
			if requireSubstantive && substantive == 0 && mLen < 3 {
				continue
			}

			freqBonus := (int(freqCap) + 1 - cnt) * 16
			score := freqBonus + substantive*32 + topDecls*128 + mLen*4
			aOff2 := (sA + eA) - aMid2
			bOff2 := (sB + eB) - bMid2
			penalty := absInt(bOff2) + absInt(aOff2-bOff2)*2
			if score > bestScore || (!requireSubstantive && score == bestScore && penalty < bestPenalty) {
				bestScore = score
				bestPenalty = penalty
				bestA = sA
				bestB = sB
				bestLen = mLen
				found = true
			}
		}
		bi = nextBi
	}
	return bestA, bestB, bestLen, found
}

// myersLeafLines computes exact shortest-edit-script alignment on small leaf intervals (n+m <= 512)
// using a flat triangular int16 trace arena and stack edit buffer (0 heap allocations after warmup).
func (st *histogramState) myersLeafLines(aBase, bBase, aLo, aHi, bLo, bHi int, out *[]LineSpan) {
	n := aHi - aLo
	m := bHi - bLo
	maxD := n + m
	offset := maxD
	vLen := 2*maxD + 1
	st.myersV = ensureSliceLen(st.myersV, vLen)
	v := st.myersV
	clear(v)

	eqA := st.eqA[aLo:aHi]
	eqB := st.eqB[bLo:bHi]

	foundD := -1
	for d := 0; d <= maxD; d++ {
		endIdx := (d + 1) * (d + 1)
		if cap(st.myersTrace) < endIdx {
			newCap := max(4096, len(st.myersTrace)*2, endIdx)
			grown := make([]int16, newCap)
			copy(grown, st.myersTrace)
			st.myersTrace = grown
		}
		st.myersTrace = st.myersTrace[:endIdx]
		copy(st.myersTrace[d*d:endIdx], v[offset-d:offset+d+1])

		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[offset+k-1] < v[offset+k+1]) {
				x = int(v[offset+k+1])
			} else {
				x = int(v[offset+k-1]) + 1
			}
			y := x - k
			for x < n && y < m && eqA[x] == eqB[y] {
				x++
				y++
			}
			v[offset+k] = int16(x)
			if x >= n && y >= m {
				foundD = d
				break
			}
		}
		if foundD >= 0 {
			break
		}
	}

	if foundD < 0 {
		emitFallbackChange(aBase+aLo, aBase+aHi, bBase+bLo, bBase+bHi, out)
		return
	}

	var revKind [512]OpKind
	revLen := 0
	trace := st.myersTrace
	x, y := n, m
	for d := foundD; d > 0; d-- {
		base := d*d + d // int triangular center index (d <= 512 => d*d <= 262144)
		k := x - y
		var prevK int
		if k == -d || (k != d && trace[base+k-1] < trace[base+k+1]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := int(trace[base+prevK])
		prevY := prevX - prevK
		for x > prevX && y > prevY {
			x--
			y--
			revKind[revLen] = OpEqual
			revLen++
		}
		if x == prevX {
			y--
			revKind[revLen] = OpInsert
			revLen++
		} else {
			x--
			revKind[revLen] = OpDelete
			revLen++
		}
	}
	for x > 0 && y > 0 {
		x--
		y--
		revKind[revLen] = OpEqual
		revLen++
	}

	absALo := aBase + aLo
	absBLo := bBase + bLo
	cx, cy := 0, 0
	i := revLen - 1
	for i >= 0 {
		kind := revKind[i]
		run := 1
		i--
		for i >= 0 && revKind[i] == kind {
			run++
			i--
		}
		switch kind {
		case OpEqual:
			*out = append(*out, LineSpan{Kind: OpEqual, OldStart: absALo + cx, OldEnd: absALo + cx + run, NewStart: absBLo + cy, NewEnd: absBLo + cy + run})
			cx += run
			cy += run
		case OpDelete:
			*out = append(*out, LineSpan{Kind: OpDelete, OldStart: absALo + cx, OldEnd: absALo + cx + run, NewStart: absBLo + cy, NewEnd: absBLo + cy})
			cx += run
		case OpInsert:
			*out = append(*out, LineSpan{Kind: OpInsert, OldStart: absALo + cx, OldEnd: absALo + cx, NewStart: absBLo + cy, NewEnd: absBLo + cy + run})
			cy += run
		}
	}
}

func coalesceLineSpans(spans []LineSpan) []LineSpan {
	if len(spans) <= 1 {
		return spans
	}
	out := spans[:0]
	for _, sp := range spans {
		if sp.OldStart == sp.OldEnd && sp.NewStart == sp.NewEnd {
			continue
		}
		if len(out) > 0 {
			last := &out[len(out)-1]
			if last.Kind == sp.Kind && last.OldEnd == sp.OldStart && last.NewEnd == sp.NewStart {
				last.OldEnd = sp.OldEnd
				last.NewEnd = sp.NewEnd
				continue
			}
		}
		out = append(out, sp)
	}
	return out
}

// TokenSpan represents an intra-line token edit aligning oldToks[OldStart:OldEnd] with newToks[NewStart:NewEnd].
type TokenSpan struct {
	Kind     OpKind
	OldStart int
	OldEnd   int
	NewStart int
	NewEnd   int
}

// DiffTokens computes an exact token-level shortest edit script between two tokenized lines.
func DiffTokens(a, b []Token) []TokenSpan {
	lo := 0
	for lo < len(a) && lo < len(b) && tokensEqual(a[lo], b[lo]) {
		lo++
	}
	aHi, bHi := len(a), len(b)
	for aHi > lo && bHi > lo && tokensEqual(a[aHi-1], b[bHi-1]) {
		aHi--
		bHi--
	}

	out := make([]TokenSpan, 0, 8)
	if lo > 0 {
		out = append(out, TokenSpan{Kind: OpEqual, OldStart: 0, OldEnd: lo, NewStart: 0, NewEnd: lo})
	}
	n := aHi - lo
	m := bHi - lo
	if n > 0 || m > 0 {
		if n == 0 {
			out = append(out, TokenSpan{Kind: OpInsert, OldStart: lo, OldEnd: lo, NewStart: lo, NewEnd: bHi})
		} else if m == 0 {
			out = append(out, TokenSpan{Kind: OpDelete, OldStart: lo, OldEnd: aHi, NewStart: lo, NewEnd: lo})
		} else if n+m > 512 {
			out = append(out,
				TokenSpan{Kind: OpDelete, OldStart: lo, OldEnd: aHi, NewStart: lo, NewEnd: lo},
				TokenSpan{Kind: OpInsert, OldStart: aHi, OldEnd: aHi, NewStart: lo, NewEnd: bHi},
			)
		} else {
			diffTokensMyers(a, lo, aHi, b, lo, bHi, &out)
		}
	}
	if aHi < len(a) {
		out = append(out, TokenSpan{Kind: OpEqual, OldStart: aHi, OldEnd: len(a), NewStart: bHi, NewEnd: len(b)})
	}
	return coalesceTokenSpans(out)
}

func tokensEqual(a, b Token) bool {
	return a.Hash == b.Hash && a.Kind == b.Kind && bytes.Equal(a.Raw, b.Raw)
}

func diffTokensMyers(a []Token, aLo, aHi int, b []Token, bLo, bHi int, out *[]TokenSpan) {
	n := aHi - aLo
	m := bHi - bLo
	maxD := n + m
	offset := maxD
	var v [1025]int16
	var stackTrace [1024]int16
	trace := stackTrace[:0]

	foundD := -1
	for d := 0; d <= maxD; d++ {
		endIdx := (d + 1) * (d + 1)
		if cap(trace) < endIdx {
			grown := make([]int16, max(4096, cap(trace)*2, endIdx))
			copy(grown, trace)
			trace = grown
		}
		trace = trace[:endIdx]
		copy(trace[d*d:endIdx], v[offset-d:offset+d+1])

		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[offset+k-1] < v[offset+k+1]) {
				x = int(v[offset+k+1])
			} else {
				x = int(v[offset+k-1]) + 1
			}
			y := x - k
			for x < n && y < m && tokensEqual(a[aLo+x], b[bLo+y]) {
				x++
				y++
			}
			v[offset+k] = int16(x)
			if x >= n && y >= m {
				foundD = d
				break
			}
		}
		if foundD >= 0 {
			break
		}
	}

	var revKind [512]OpKind
	revLen := 0
	x, y := n, m
	for d := foundD; d > 0; d-- {
		base := d*d + d
		k := x - y
		var prevK int
		if k == -d || (k != d && trace[base+k-1] < trace[base+k+1]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := int(trace[base+prevK])
		prevY := prevX - prevK
		for x > prevX && y > prevY {
			x--
			y--
			revKind[revLen] = OpEqual
			revLen++
		}
		if x == prevX {
			y--
			revKind[revLen] = OpInsert
			revLen++
		} else {
			x--
			revKind[revLen] = OpDelete
			revLen++
		}
	}
	for x > 0 && y > 0 {
		x--
		y--
		revKind[revLen] = OpEqual
		revLen++
	}

	cx, cy := 0, 0
	i := revLen - 1
	for i >= 0 {
		kind := revKind[i]
		run := 1
		i--
		for i >= 0 && revKind[i] == kind {
			run++
			i--
		}
		switch kind {
		case OpEqual:
			*out = append(*out, TokenSpan{Kind: OpEqual, OldStart: aLo + cx, OldEnd: aLo + cx + run, NewStart: bLo + cy, NewEnd: bLo + cy + run})
			cx += run
			cy += run
		case OpDelete:
			*out = append(*out, TokenSpan{Kind: OpDelete, OldStart: aLo + cx, OldEnd: aLo + cx + run, NewStart: bLo + cy, NewEnd: bLo + cy})
			cx += run
		case OpInsert:
			*out = append(*out, TokenSpan{Kind: OpInsert, OldStart: aLo + cx, OldEnd: aLo + cx, NewStart: bLo + cy, NewEnd: bLo + cy + run})
			cy += run
		}
	}
}

func coalesceTokenSpans(spans []TokenSpan) []TokenSpan {
	if len(spans) <= 1 {
		return spans
	}
	out := spans[:0]
	for _, sp := range spans {
		if sp.OldStart == sp.OldEnd && sp.NewStart == sp.NewEnd {
			continue
		}
		if len(out) > 0 {
			last := &out[len(out)-1]
			if last.Kind == sp.Kind && last.OldEnd == sp.OldStart && last.NewEnd == sp.NewStart {
				last.OldEnd = sp.OldEnd
				last.NewEnd = sp.NewEnd
				continue
			}
		}
		out = append(out, sp)
	}
	return out
}
