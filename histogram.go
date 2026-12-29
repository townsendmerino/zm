package zm

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
)

var histHashSeed = func() uint64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		return binary.LittleEndian.Uint64(b[:])
	}
	return 0x9e3779b97f4a7c15
}()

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

func linesEqualExact(a *Doc, ai int, b *Doc, bi int) bool {
	la := a.lines[ai]
	lb := b.lines[bi]
	if la.hashExact != lb.hashExact || (la.end-la.start) != (lb.end-lb.start) {
		return false
	}
	return bytes.Equal(a.raw[la.start:la.end], b.raw[lb.start:lb.end])
}

func linesEqualTrim(a *Doc, ai int, b *Doc, bi int) bool {
	la := a.lines[ai]
	lb := b.lines[bi]
	if la.hashTrim != lb.hashTrim || (la.trimEnd-la.trimStart) != (lb.trimEnd-lb.trimStart) {
		return false
	}
	return bytes.Equal(a.raw[la.trimStart:la.trimEnd], b.raw[lb.trimStart:lb.trimEnd])
}

// diffDocsHistogram computes a structurally anchored line diff between a and b using
// linear-space Histogram Patience LCS with bounded Myers DP and structural hunk-slider normalization.
func diffDocsHistogram(a, b *Doc) []LineSpan {
	var out []LineSpan
	histogramRecurse(a, 0, len(a.lines), b, 0, len(b.lines), 0, &out)
	spans := coalesceLineSpans(out)
	return normalizeHunkSliders(a, b, spans)
}

// normalizeHunkSliders shifts ambiguous pure-delete and pure-insert hunks backward or forward
// across identical boundary lines so hunks align cleanly on top-level declarations, doc-comments,
// and closing scope boundaries (eliminating off-by-tail function boundary slicing).
func normalizeHunkSliders(a, b *Doc, spans []LineSpan) []LineSpan {
	out := make([]LineSpan, 0, len(spans)+4)
	for i := 0; i < len(spans); i++ {
		sp := spans[i]
		if sp.Kind == OpEqual {
			out = append(out, sp)
			continue
		}
		// Only pure delete (not adjacent to OpInsert) or pure insert (not adjacent to OpDelete) can slide cleanly:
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
			for minLo > limit && linesEqualExact(doc, minLo-1, doc, minLo+hLen-1) {
				minLo--
			}
		}
		maxLo := lo
		if i+1 < len(spans) && spans[i+1].Kind == OpEqual {
			nextEqLen := spans[i+1].OldEnd - spans[i+1].OldStart
			limit := lo + nextEqLen
			for maxLo < limit && linesEqualExact(doc, maxLo, doc, maxLo+hLen) {
				maxLo++
			}
		}
		if minLo == maxLo {
			out = append(out, sp)
			continue
		}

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
		prev := doc.lines[lo-1]
		if (prev.flags & lineFlagBlank) != 0 {
			score += 60
		} else if prev.indent == 0 && bytes.Equal(doc.LineTrimmed(lo-1), []byte("}")) {
			score += 45
		}
	}
	first := doc.lines[lo]
	if (first.flags & lineFlagTopDecl) != 0 {
		score += 120
	} else if first.indent == 0 && isCommentTrim(doc.LineTrimmed(lo)) {
		// Reward leading doc-comment immediately before a top-level declaration!
		k := lo + 1
		for k < hi && doc.lines[k].indent == 0 && isCommentTrim(doc.LineTrimmed(k)) {
			k++
		}
		if k < hi && (doc.lines[k].flags&lineFlagTopDecl) != 0 {
			score += 130
		} else {
			score += 40
		}
	} else if first.indent > 0 {
		score -= 80
	}

	last := doc.lines[hi-1]
	if (last.flags & lineFlagBlank) != 0 {
		score += 50
	} else if last.indent == 0 && bytes.Equal(doc.LineTrimmed(hi-1), []byte("}")) {
		score += 50
	}
	return score
}

func isCommentTrim(t []byte) bool {
	return bytes.HasPrefix(t, []byte("//")) || bytes.HasPrefix(t, []byte("#")) ||
		bytes.HasPrefix(t, []byte("/*")) || bytes.HasPrefix(t, []byte("*"))
}

const (
	maxHistogramFreq  = 64
	maxHistogramDepth = 64
	myersLeafCap      = 96
)

func histogramRecurse(a *Doc, aLo, aHi int, b *Doc, bLo, bHi int, depth int, out *[]LineSpan) {
	// 1. Strip identical leading lines:
	origALo, origBLo := aLo, bLo
	for aLo < aHi && bLo < bHi && linesEqualExact(a, aLo, b, bLo) {
		aLo++
		bLo++
	}
	if aLo > origALo {
		*out = append(*out, LineSpan{
			Kind:     OpEqual,
			OldStart: origALo,
			OldEnd:   aLo,
			NewStart: origBLo,
			NewEnd:   bLo,
		})
	}

	// 2. Strip identical trailing lines:
	origAHi, origBHi := aHi, bHi
	for aHi > aLo && bHi > bLo && linesEqualExact(a, aHi-1, b, bHi-1) {
		aHi--
		bHi--
	}
	defer func() {
		if origAHi > aHi {
			*out = append(*out, LineSpan{
				Kind:     OpEqual,
				OldStart: aHi,
				OldEnd:   origAHi,
				NewStart: bHi,
				NewEnd:   origBHi,
			})
		}
	}()

	if aLo == aHi && bLo == bHi {
		return
	}
	if aLo == aHi {
		*out = append(*out, LineSpan{Kind: OpInsert, OldStart: aLo, OldEnd: aLo, NewStart: bLo, NewEnd: bHi})
		return
	}
	if bLo == bHi {
		*out = append(*out, LineSpan{Kind: OpDelete, OldStart: aLo, OldEnd: aHi, NewStart: bLo, NewEnd: bLo})
		return
	}

	nA := aHi - aLo
	nB := bHi - bLo
	if nA+nB <= myersLeafCap {
		myersLeafLines(a, aLo, aHi, b, bLo, bHi, out)
		return
	}

	if depth >= maxHistogramDepth {
		emitFallbackChange(aLo, aHi, bLo, bHi, out)
		return
	}

	// 3. Find lowest-frequency structural anchor via open-addressed line histogram over a[aLo:aHi]:
	bestA, bestB, bestLen, found := findHistogramAnchor(a, aLo, aHi, b, bLo, bHi, maxHistogramFreq)
	if !found && nA+nB > 512 {
		// Second pass allowing higher-frequency anchors on large repetitive regions before fallback:
		bestA, bestB, bestLen, found = findHistogramAnchor(a, aLo, aHi, b, bLo, bHi, 512)
	}
	if !found {
		if nA+nB <= 512 {
			myersLeafLines(a, aLo, aHi, b, bLo, bHi, out)
		} else {
			emitFallbackChange(aLo, aHi, bLo, bHi, out)
		}
		return
	}

	histogramRecurse(a, aLo, bestA, b, bLo, bestB, depth+1, out)
	*out = append(*out, LineSpan{
		Kind:     OpEqual,
		OldStart: bestA,
		OldEnd:   bestA + bestLen,
		NewStart: bestB,
		NewEnd:   bestB + bestLen,
	})
	histogramRecurse(a, bestA+bestLen, aHi, b, bestB+bestLen, bHi, depth+1, out)
}

func emitFallbackChange(aLo, aHi, bLo, bHi int, out *[]LineSpan) {
	if aHi > aLo {
		*out = append(*out, LineSpan{Kind: OpDelete, OldStart: aLo, OldEnd: aHi, NewStart: bLo, NewEnd: bLo})
	}
	if bHi > bLo {
		*out = append(*out, LineSpan{Kind: OpInsert, OldStart: aHi, OldEnd: aHi, NewStart: bLo, NewEnd: bHi})
	}
}

type histBucket struct {
	hash     uint64
	firstIdx int32 // first index in `a`, -1 if empty
	count    uint16
}

func slotForHash(h, mask uint64) uint64 {
	z := h ^ histHashSeed
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return (z ^ (z >> 31)) & mask
}

func findHistogramAnchor(a *Doc, aLo, aHi int, b *Doc, bLo, bHi int, freqCap uint16) (bestA, bestB, bestLen int, found bool) {
	nA := aHi - aLo
	tblSize := 16
	for tblSize < nA*2 {
		tblSize <<= 1
	}
	mask := uint64(tblSize - 1)
	buckets := make([]histBucket, tblSize)
	for i := range buckets {
		buckets[i].firstIdx = -1
	}
	nextInChain := make([]int32, nA)
	for i := range nextInChain {
		nextInChain[i] = -1
	}

	for ai := aHi - 1; ai >= aLo; ai-- {
		h := a.lines[ai].hashExact
		slot := slotForHash(h, mask)
		for {
			bkt := &buckets[slot]
			if bkt.firstIdx < 0 {
				bkt.hash = h
				bkt.firstIdx = int32(ai)
				bkt.count = 1
				break
			}
			if bkt.hash == h && linesEqualExact(a, ai, a, int(bkt.firstIdx)) {
				nextInChain[ai-aLo] = bkt.firstIdx
				bkt.firstIdx = int32(ai)
				if bkt.count <= freqCap {
					bkt.count++
				}
				break
			}
			slot = (slot + 1) & mask
		}
	}

	bestScore := -1
	bi := bLo
	for bi < bHi {
		h := b.lines[bi].hashExact
		slot := slotForHash(h, mask)
		var hitBkt *histBucket
		for {
			bkt := &buckets[slot]
			if bkt.firstIdx < 0 {
				break
			}
			if bkt.hash == h && linesEqualExact(a, int(bkt.firstIdx), b, bi) {
				hitBkt = bkt
				break
			}
			slot = (slot + 1) & mask
		}
		if hitBkt == nil || hitBkt.count > freqCap {
			bi++
			continue
		}

		nextBi := bi + 1
		for ai := int(hitBkt.firstIdx); ai >= 0; ai = int(nextInChain[ai-aLo]) {
			// Extend match backwards and forwards:
			sA, sB := ai, bi
			for sA > aLo && sB > bLo && linesEqualExact(a, sA-1, b, sB-1) {
				sA--
				sB--
			}
			eA, eB := ai+1, bi+1
			for eA < aHi && eB < bHi && linesEqualExact(a, eA, b, eB) {
				eA++
				eB++
			}
			if eB > nextBi {
				nextBi = eB
			}
			mLen := eA - sA

			// Count non-boilerplate lines inside the matched region and reward low occurrence frequency:
			substantive := 0
			topDecls := 0
			for k := sA; k < eA; k++ {
				fl := a.lines[k].flags
				if (fl & lineFlagBoilerplate) == 0 {
					substantive++
				}
				if (fl & lineFlagTopDecl) != 0 {
					topDecls++
				}
			}
			// Never anchor solely on a single blank/brace boilerplate line unless mLen >= 3:
			if substantive == 0 && mLen < 3 {
				continue
			}

			freqBonus := (int(freqCap) + 1 - int(hitBkt.count)) * 16
			score := freqBonus + substantive*32 + topDecls*128 + mLen*4
			if score > bestScore {
				bestScore = score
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

// myersLeafLines computes exact shortest-edit-script alignment on small leaf intervals (nA+nB <= 512).
func myersLeafLines(a *Doc, aLo, aHi int, b *Doc, bLo, bHi int, out *[]LineSpan) {
	n := aHi - aLo
	m := bHi - bLo
	maxD := n + m
	offset := maxD
	vLen := 2*maxD + 1
	v := make([]int, vLen)
	trace := make([][]int, 0, min(maxD+1, 64))

	foundD := -1
	for d := 0; d <= maxD; d++ {
		snap := make([]int, vLen)
		copy(snap, v)
		trace = append(trace, snap)
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[offset+k-1] < v[offset+k+1]) {
				x = v[offset+k+1]
			} else {
				x = v[offset+k-1] + 1
			}
			y := x - k
			for x < n && y < m && linesEqualExact(a, aLo+x, b, bLo+y) {
				x++
				y++
			}
			v[offset+k] = x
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
		emitFallbackChange(aLo, aHi, bLo, bHi, out)
		return
	}

	// Backtrack exact edit script:
	type step struct {
		kind OpKind
		x, y int
	}
	var rev []step
	x, y := n, m
	for d := foundD; d > 0; d-- {
		prevV := trace[d]
		k := x - y
		var prevK int
		if k == -d || (k != d && prevV[offset+k-1] < prevV[offset+k+1]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := prevV[offset+prevK]
		prevY := prevX - prevK
		for x > prevX && y > prevY {
			x--
			y--
			rev = append(rev, step{kind: OpEqual, x: x, y: y})
		}
		if d > 0 {
			if x == prevX {
				y--
				rev = append(rev, step{kind: OpInsert, x: x, y: y})
			} else {
				x--
				rev = append(rev, step{kind: OpDelete, x: x, y: y})
			}
		}
	}
	for x > 0 && y > 0 {
		x--
		y--
		rev = append(rev, step{kind: OpEqual, x: x, y: y})
	}

	for i := len(rev) - 1; i >= 0; i-- {
		st := rev[i]
		switch st.kind {
		case OpEqual:
			*out = append(*out, LineSpan{Kind: OpEqual, OldStart: aLo + st.x, OldEnd: aLo + st.x + 1, NewStart: bLo + st.y, NewEnd: bLo + st.y + 1})
		case OpDelete:
			*out = append(*out, LineSpan{Kind: OpDelete, OldStart: aLo + st.x, OldEnd: aLo + st.x + 1, NewStart: bLo + st.y, NewEnd: bLo + st.y})
		case OpInsert:
			*out = append(*out, LineSpan{Kind: OpInsert, OldStart: aLo + st.x, OldEnd: aLo + st.x, NewStart: bLo + st.y, NewEnd: bLo + st.y + 1})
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
	// Trim common prefix and suffix tokens:
	lo := 0
	for lo < len(a) && lo < len(b) && tokensEqual(a[lo], b[lo]) {
		lo++
	}
	aHi, bHi := len(a), len(b)
	for aHi > lo && bHi > lo && tokensEqual(a[aHi-1], b[bHi-1]) {
		aHi--
		bHi--
	}

	var out []TokenSpan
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
	vLen := 2*maxD + 1
	v := make([]int, vLen)
	trace := make([][]int, 0, maxD+1)
	foundD := -1
	for d := 0; d <= maxD; d++ {
		snap := make([]int, vLen)
		copy(snap, v)
		trace = append(trace, snap)
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[offset+k-1] < v[offset+k+1]) {
				x = v[offset+k+1]
			} else {
				x = v[offset+k-1] + 1
			}
			y := x - k
			for x < n && y < m && tokensEqual(a[aLo+x], b[bLo+y]) {
				x++
				y++
			}
			v[offset+k] = x
			if x >= n && y >= m {
				foundD = d
				break
			}
		}
		if foundD >= 0 {
			break
		}
	}
	type step struct {
		kind OpKind
		x, y int
	}
	var rev []step
	x, y := n, m
	for d := foundD; d > 0; d-- {
		prevV := trace[d]
		k := x - y
		var prevK int
		if k == -d || (k != d && prevV[offset+k-1] < prevV[offset+k+1]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := prevV[offset+prevK]
		prevY := prevX - prevK
		for x > prevX && y > prevY {
			x--
			y--
			rev = append(rev, step{kind: OpEqual, x: x, y: y})
		}
		if x == prevX {
			y--
			rev = append(rev, step{kind: OpInsert, x: x, y: y})
		} else {
			x--
			rev = append(rev, step{kind: OpDelete, x: x, y: y})
		}
	}
	for x > 0 && y > 0 {
		x--
		y--
		rev = append(rev, step{kind: OpEqual, x: x, y: y})
	}
	for i := len(rev) - 1; i >= 0; i-- {
		st := rev[i]
		switch st.kind {
		case OpEqual:
			*out = append(*out, TokenSpan{Kind: OpEqual, OldStart: aLo + st.x, OldEnd: aLo + st.x + 1, NewStart: bLo + st.y, NewEnd: bLo + st.y + 1})
		case OpDelete:
			*out = append(*out, TokenSpan{Kind: OpDelete, OldStart: aLo + st.x, OldEnd: aLo + st.x + 1, NewStart: bLo + st.y, NewEnd: bLo + st.y})
		case OpInsert:
			*out = append(*out, TokenSpan{Kind: OpInsert, OldStart: aLo + st.x, OldEnd: aLo + st.x, NewStart: bLo + st.y, NewEnd: bLo + st.y + 1})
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
