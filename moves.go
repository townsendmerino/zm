package zm

import (
	"bytes"
	"cmp"
	"math"
	"runtime"
	"slices"

	"github.com/townsendmerino/zm/internal/simd"
)

const (
	minHashSlots     = 32
	minMoveLines     = 3
	minMoveTokens    = 10
	defaultMoveSimTh = 0.55
)

// MovedBlock describes a block of lines relocated from OldStart..OldEnd in the old document
// to NewStart..NewEnd in the new document, optionally carrying inner sub-block edits.
type MovedBlock struct {
	ID         int
	OldStart   int
	OldEnd     int
	NewStart   int
	NewEnd     int
	AnchorOld  int
	Exact      bool
	TrimExact  bool
	Similarity float64
	InnerSpans []LineSpan
}

// DiffResult holds the full structural line diff and detected moved blocks between OldDoc and NewDoc.
type DiffResult struct {
	OldDoc      *Doc
	NewDoc      *Doc
	Spans       []LineSpan
	Moves       []MovedBlock
	DelMoveByLn map[int]int // old line idx -> Move.ID (1-based)
	InsMoveByLn map[int]int // new line idx -> Move.ID (1-based)
	IsBinary    bool
	Err         error

	unmatchedDel []blockCandidate
	unmatchedIns []blockCandidate
	candsBuilt   bool
}

type diffConfig struct {
	detectMoves  bool
	keepUnpaired bool
	minMoveSim   float64
	contextLn    int
	color        bool
	workers      int
	tokenMerge   bool
	maxMemory    int64
}

// Option configures Diff, DiffDir, and Merge3 behavior.
type Option func(*diffConfig)

// WithDetectMoves enables or disables moved-block detection (enabled by default).
func WithDetectMoves(enable bool) Option {
	return func(c *diffConfig) { c.detectMoves = enable }
}

// WithMoveSimilarity sets the minimum similarity threshold in (0, 1] for pairing moved+edited blocks (default 0.55).
func WithMoveSimilarity(sim float64) Option {
	return func(c *diffConfig) {
		if sim > 0 && sim <= 1.0 {
			c.minMoveSim = sim
		}
	}
}

// WithContextLines sets the number of surrounding unchanged context lines in formatted diffs (default 3, max 1000000).
func WithContextLines(n int) Option {
	return func(c *diffConfig) {
		if n >= 0 {
			c.contextLn = min(n, 1_000_000)
		}
	}
}

// WithColor enables ANSI color escapes in formatted human diff output.
func WithColor(color bool) Option {
	return func(c *diffConfig) { c.color = color }
}

// WithWorkers sets the worker pool size for parallel directory diffing.
func WithWorkers(n int) Option {
	return func(c *diffConfig) {
		if n > 0 {
			c.workers = n
		}
	}
}

// WithTokenMerge controls opt-in intra-line non-overlapping token resolution in Merge3 (disabled by default for semantic safety).
func WithTokenMerge(enable bool) Option {
	return func(c *diffConfig) { c.tokenMerge = enable }
}

// WithMaxMemory enforces an upper bound in bytes on diff, directory scan, merge, and patch inputs/outputs.
func WithMaxMemory(bytes int64) Option {
	return func(c *diffConfig) { c.maxMemory = bytes }
}

func defaultDiffConfig(opts []Option) diffConfig {
	cfg := diffConfig{
		detectMoves: true,
		minMoveSim:  defaultMoveSimTh,
		contextLn:   3,
		workers:     max(1, runtime.GOMAXPROCS(0)),
		tokenMerge:  false,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

func computeLineBudget(totalBytes, maxMemory int64) (maxLines int, exceeded bool) {
	if maxMemory <= 0 {
		return 0, false
	}
	if totalBytes > maxMemory {
		return 0, true
	}
	// Worst case (100% '\n' bytes) uses <= totalBytes + (totalBytes+4)*24 bytes.
	if maxMemory >= 96 && totalBytes <= (maxMemory-96)/25 {
		return 0, false
	}
	rem := maxMemory - totalBytes
	lines := rem / 16
	if lines <= 0 {
		return 0, true
	}
	if uint64(lines) > uint64(math.MaxInt) {
		return 0, false
	}
	return int(lines), false
}

// Diff computes a Histogram Patience line diff and pairs exact + edited moved blocks between oldBytes and newBytes.
func Diff(oldBytes, newBytes []byte, opts ...Option) *DiffResult {
	cfg := defaultDiffConfig(opts)
	return diffBytesWithConfig(oldBytes, newBytes, &cfg)
}

func diffBytesWithConfig(oldBytes, newBytes []byte, cfg *diffConfig) *DiffResult {
	totalBytes := int64(len(oldBytes)) + int64(len(newBytes))
	maxLines, exceeded := computeLineBudget(totalBytes, cfg.maxMemory)
	if exceeded {
		return &DiffResult{OldDoc: &Doc{}, NewDoc: &Doc{}, Err: ErrLimitExceeded}
	}
	if changed, isBin := isBinaryPairChanged(oldBytes, newBytes); changed && isBin {
		return &DiffResult{
			OldDoc:     &Doc{raw: oldBytes},
			NewDoc:     &Doc{raw: newBytes},
			IsBinary:   true,
			candsBuilt: true,
		}
	}
	oldDoc, newDoc, prefLines, suffLines, ok := scanDocsAffix(oldBytes, newBytes, maxLines)
	if !ok {
		return &DiffResult{OldDoc: &Doc{}, NewDoc: &Doc{}, Err: ErrLimitExceeded}
	}
	return diffAffixScannedDocs(oldDoc, newDoc, prefLines, suffLines, cfg, nil)
}

func diffBytesForPatch(oldBytes, newBytes []byte, cfg *diffConfig) *DiffResult {
	totalBytes := int64(len(oldBytes)) + int64(len(newBytes))
	maxLines, exceeded := computeLineBudget(totalBytes, cfg.maxMemory)
	if exceeded {
		return &DiffResult{OldDoc: &Doc{}, NewDoc: &Doc{}, Err: ErrLimitExceeded}
	}
	patchCfg := *cfg
	if changed, isBin := isBinaryPairChanged(oldBytes, newBytes); changed && isBin {
		patchCfg.detectMoves = false
	}
	oldDoc, newDoc, prefLines, suffLines, ok := scanDocsAffix(oldBytes, newBytes, maxLines)
	if !ok {
		return &DiffResult{OldDoc: &Doc{}, NewDoc: &Doc{}, Err: ErrLimitExceeded}
	}
	return diffAffixScannedDocs(oldDoc, newDoc, prefLines, suffLines, &patchCfg, nil)
}

func diffScannedDocs(oldDoc, newDoc *Doc, cfg *diffConfig) *DiffResult {
	return diffAffixScannedDocs(oldDoc, newDoc, 0, 0, cfg, nil)
}

func diffAffixScannedDocs(oldDoc, newDoc *Doc, prefLines, suffLines int, cfg *diffConfig, st *histogramState) *DiffResult {
	// Fast path for byte-identical documents detected during affix scan.
	if prefLines == oldDoc.NumLines() && oldDoc.NumLines() == newDoc.NumLines() && suffLines == 0 {
		var spans []LineSpan
		if prefLines > 0 {
			spans = []LineSpan{{Kind: OpEqual, OldStart: 0, OldEnd: prefLines, NewStart: 0, NewEnd: prefLines}}
		}
		return &DiffResult{OldDoc: oldDoc, NewDoc: newDoc, Spans: spans, candsBuilt: true}
	}

	var localSt histogramState
	if st == nil {
		st = &localSt
	}
	spans := diffDocsHistogramAffix(oldDoc, newDoc, prefLines, suffLines, st)
	res := &DiffResult{
		OldDoc: oldDoc,
		NewDoc: newDoc,
		Spans:  spans,
	}
	if !cfg.detectMoves {
		return res
	}
	detectMovedBlocks(res, cfg.minMoveSim, cfg.keepUnpaired, st)
	return res
}

type blockCandidate struct {
	doc       *Doc
	start     int
	end       int
	anchorOld int
	nonBlank  int
	tokenCnt  int
	trimHash  uint64
	shingles  []uint64
	sig       [minHashSlots]uint64
	sigReady  bool
}

type moveArena struct {
	shingles  []uint64
	scratch   []uint64
	nonWSToks []uint64
}

var minHashSeeds = [minHashSlots]uint64{
	0x9e3779b97f4a7c15, 0xbf58476d1ce4e5b9, 0x94d049bb133111eb, 0xd6e8feb86659fd93,
	0xa0761d6478bd642f, 0xe7037ed1a0b428db, 0x8ebc6af09c88c6e3, 0x589965cc75374cc3,
	0x1d8e4e27c47d124f, 0xeb44accab455d165, 0xf1357aea2e62a9c5, 0x2545f4914f6cdd1d,
	0x517cc1b727220a95, 0x6c62272e07bb0142, 0x62b821756295c58d, 0x9e3779b185ebca87,
	0xc2b2ae3d27d4eb4f, 0x165667b19e3779f9, 0x27d4eb2f165667c5, 0x85ebca77c2b2ae63,
	0x3c79ac492ba7b653, 0x1c69b3f74ac4ae35, 0x7feb352d9490ef37, 0x846ca68b1081bc4b,
	0x4cf5ad432745937f, 0xdb4f0b9175ae2165, 0xbbe0563303a4615f, 0x8bb84b93962eacc9,
	0x4b33a62ed433d4a3, 0x4d5a2da51de1aa47, 0xa5cb92436e078c51, 0x71e15272b59b136f,
}

func (c *blockCandidate) ensureSig() {
	if c.sigReady {
		return
	}
	var sig [minHashSlots]uint64
	for s := range minHashSlots {
		sig[s] = ^uint64(0)
	}
	for _, sh := range c.shingles {
		for s := range minHashSlots {
			v := mix64(sh ^ minHashSeeds[s])
			if v < sig[s] {
				sig[s] = v
			}
		}
	}
	c.sig = sig
	c.sigReady = true
}

func isDocCommentPrefix(t []byte) bool {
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

func stepBackAttachedMetaLine(doc *Doc, cur, minLine int) (int, bool) {
	if cur <= minLine {
		return cur, false
	}
	prevTrim, prevIndent := trimLineAndIndent(doc.LineBytes(cur - 1))
	if prevIndent == 0 && isDocCommentPrefix(prevTrim) {
		return cur - 1, true
	}
	// Multi-line /* ... */ doc comment ending above a declaration:
	if bytes.HasSuffix(prevTrim, []byte("*/")) {
		k := cur - 1
		for k >= minLine {
			kt, ki := trimLineAndIndent(doc.LineBytes(k))
			if bytes.Contains(kt, []byte("/*")) {
				if ki == 0 && bytes.HasPrefix(kt, []byte("/*")) {
					return k, true
				}
				break
			}
			k--
		}
	}
	// Multi-line @decorator(\n...\n) or Rust #[attr(\n...\n)] ending with ')' or ']':
	if len(prevTrim) > 0 && (prevTrim[len(prevTrim)-1] == ')' || prevTrim[len(prevTrim)-1] == ']') {
		depth := 0
		for k := cur - 1; k >= minLine && cur-k <= 32; k-- {
			kt, ki := trimLineAndIndent(doc.LineBytes(k))
			for idx := len(kt) - 1; idx >= 0; idx-- {
				switch kt[idx] {
				case ')', ']', '}':
					depth++
				case '(', '[', '{':
					depth--
				}
			}
			if depth <= 0 {
				if depth == 0 && ki == 0 && (bytes.HasPrefix(kt, []byte("@")) || bytes.HasPrefix(kt, []byte("#["))) {
					return k, true
				}
				break
			}
		}
	}
	return cur, false
}

// splitStructuralSubBlocks divides a multi-declaration deletion/insertion span at top-level
// declaration boundaries so individual moved functions isolate cleanly.
func splitStructuralSubBlocks(doc *Doc, lo, hi, anchorOld int, dst [][3]int) [][3]int {
	for lo < hi && (doc.lineFlags(lo)&lineFlagBlank) != 0 {
		lo++
	}
	for hi > lo && (doc.lineFlags(hi-1)&lineFlagBlank) != 0 {
		hi--
	}
	if hi-lo < minMoveLines {
		return dst
	}

	var stackCuts [32]int
	cuts := append(stackCuts[:0], lo)
	for i := lo + 1; i < hi; i++ {
		if (doc.lineFlags(i) & lineFlagTopDecl) != 0 {
			declStart := i
			lastCut := cuts[len(cuts)-1]
			for declStart > lastCut+1 {
				if nextStart, ok := stepBackAttachedMetaLine(doc, declStart, lastCut+1); ok {
					declStart = nextStart
				} else {
					break
				}
			}
			if declStart > lastCut {
				cuts = append(cuts, declStart)
			}
		}
	}
	cuts = append(cuts, hi)

	for idx := 0; idx+1 < len(cuts); idx++ {
		s, e := cuts[idx], cuts[idx+1]
		for s < e && (doc.lineFlags(s)&lineFlagBlank) != 0 {
			s++
		}
		for e > s && (doc.lineFlags(e-1)&lineFlagBlank) != 0 {
			e--
		}
		if e-s >= minMoveLines {
			dst = append(dst, [3]int{s, e, anchorOld})
		}
	}
	return dst
}

func buildCandidate(doc *Doc, lo, hi, anchorOld int, arena *moveArena) (blockCandidate, bool) {
	var localArena moveArena
	if arena == nil {
		arena = &localArena
	}
	cand := blockCandidate{
		doc:       doc,
		start:     lo,
		end:       hi,
		anchorOld: anchorOld,
	}

	rawShingles := arena.scratch[:0]
	nonWSToks := arena.nonWSToks[:0]
	var rollingTrim uint64 = 0xcbf29ce484222325

	for i := lo; i < hi; i++ {
		fl := doc.lineFlags(i)
		if (fl & lineFlagBlank) != 0 {
			continue
		}
		cand.nonBlank++
		trim := doc.LineTrimmed(i)
		hTrim := simd.HashBytes64Fixed(trim)
		rollingTrim = (rollingTrim ^ hTrim) * 0x100000001b3
		if (fl & lineFlagBoilerplate) == 0 {
			rawShingles = append(rawShingles, hTrim^0x5555555555555555)
		}
		prevLen := len(nonWSToks)
		nonWSToks = appendLineNonWSTokenHashes(trim, nonWSToks)
		cand.tokenCnt += len(nonWSToks) - prevLen
	}

	arena.nonWSToks = nonWSToks
	if cand.nonBlank < minMoveLines || cand.tokenCnt < minMoveTokens {
		arena.scratch = rawShingles
		return cand, false
	}

	for i := 0; i+2 < len(nonWSToks); i++ {
		g := nonWSToks[i]*0x9e3779b185ebca87 ^ nonWSToks[i+1]*0xc2b2ae3d27d4eb4f ^ nonWSToks[i+2]
		rawShingles = append(rawShingles, g)
	}
	arena.scratch = rawShingles
	if len(rawShingles) == 0 {
		return cand, false
	}

	slices.Sort(rawShingles)
	rawShingles = slices.Compact(rawShingles)
	off := len(arena.shingles)
	arena.shingles = append(arena.shingles, rawShingles...)
	cand.shingles = arena.shingles[off : off+len(rawShingles)]
	cand.trimHash = rollingTrim
	return cand, true
}

func mix64(z uint64) uint64 {
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

func minHashEstimate(a, b *[minHashSlots]uint64) float64 {
	eq := 0
	for i := range minHashSlots {
		if a[i] == b[i] {
			eq++
		}
	}
	return float64(eq) / float64(minHashSlots)
}

func diceCardinalityPossible(lenA, lenB int, minSim float64) bool {
	if lenA == 0 || lenB == 0 {
		return false
	}
	return float64(2*min(lenA, lenB)) >= minSim*float64(lenA+lenB)
}

// diceSimilarity computes exact Sørensen–Dice similarity 2*|A ∩ B| / (|A| + |B|) over sorted unique shingle sets.
func diceSimilarity(a, b []uint64) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	i, j, inter := 0, 0, 0
	for i < len(a) && j < len(b) {
		if a[i] == b[j] {
			inter++
			i++
			j++
		} else if a[i] < b[j] {
			i++
		} else {
			j++
		}
	}
	return float64(2*inter) / float64(len(a)+len(b))
}

type trimIndexNode struct {
	trimHash uint64
	nonBlank int32
	ii       int32
	next     int32
}

type lshPostingNode struct {
	val  uint64
	ii   int32
	next int32
	slot uint8
}

// minHashLSHIndex accelerates exact trimHash + 32-slot MinHash candidate pairing in O(1) expected lookups per candidate.
type minHashLSHIndex struct {
	trimHeads []int32 // 1-based index into trimNodes (0 = empty)
	trimNodes []trimIndexNode
	trimMask  uint64

	lshHeads []int32 // 1-based index into lshNodes (0 = empty)
	lshNodes []lshPostingNode
	lshMask  uint64

	hitGen   []uint32
	exactGen []uint32
	hitCount []uint8
	touched  []int32
	curGen   uint32
}

func newMinHashLSHIndex(nIns int, getCand func(int) *blockCandidate) *minHashLSHIndex {
	trimTbl := 16
	for trimTbl < nIns*2 {
		trimTbl <<= 1
	}
	lshTbl := 64
	for lshTbl < nIns*minHashSlots*2 {
		lshTbl <<= 1
	}
	idx := &minHashLSHIndex{
		trimHeads: make([]int32, trimTbl),
		trimNodes: make([]trimIndexNode, 0, nIns),
		trimMask:  uint64(trimTbl - 1),
		lshHeads:  make([]int32, lshTbl),
		lshNodes:  make([]lshPostingNode, 0, nIns*minHashSlots),
		lshMask:   uint64(lshTbl - 1),
		hitGen:    make([]uint32, nIns),
		exactGen:  make([]uint32, nIns),
		hitCount:  make([]uint8, nIns),
		touched:   make([]int32, 0, min(nIns, 128)),
	}
	for ii := range nIns {
		ic := getCand(ii)
		if ic == nil {
			continue
		}
		ic.ensureSig()
		th := (ic.trimHash ^ (ic.trimHash >> 32) ^ (uint64(ic.nonBlank) * 0x9e3779b97f4a7c15)) & idx.trimMask
		tPos := int32(len(idx.trimNodes))
		idx.trimNodes = append(idx.trimNodes, trimIndexNode{
			trimHash: ic.trimHash,
			nonBlank: int32(ic.nonBlank),
			ii:       int32(ii),
			next:     idx.trimHeads[th] - 1,
		})
		idx.trimHeads[th] = tPos + 1

		for s := range minHashSlots {
			v := ic.sig[s]
			lh := ((v ^ (v >> 30)) + uint64(s)*0x9e3779b97f4a7c15) & idx.lshMask
			lPos := int32(len(idx.lshNodes))
			idx.lshNodes = append(idx.lshNodes, lshPostingNode{
				val:  v,
				ii:   int32(ii),
				next: idx.lshHeads[lh] - 1,
				slot: uint8(s),
			})
			idx.lshHeads[lh] = lPos + 1
		}
	}
	return idx
}

func diceToJaccardThreshold(minSim float64) float64 {
	if minSim <= 0 {
		return 0
	}
	if minSim >= 1.0 {
		return 1.0
	}
	return minSim / (2.0 - minSim)
}

func minRequiredMinHashHits(minSim float64) int {
	minJaccard := diceToJaccardThreshold(minSim)
	for eq := 0; eq <= minHashSlots; eq++ {
		if float64(eq)/float64(minHashSlots)+0.25 >= minJaccard {
			return eq
		}
	}
	return minHashSlots + 1
}

type pairScore struct {
	dIdx int
	iIdx int
	sim  float64
}

func detectMovedBlocks(res *DiffResult, minSim float64, keepUnpaired bool, st *histogramState) {
	var stackDelSubs, stackInsSubs [32][3]int
	delSubs := stackDelSubs[:0]
	insSubs := stackInsSubs[:0]

	for idx := 0; idx < len(res.Spans); idx++ {
		sp := res.Spans[idx]
		switch sp.Kind {
		case OpDelete:
			delSubs = splitStructuralSubBlocks(res.OldDoc, sp.OldStart, sp.OldEnd, sp.OldStart, delSubs)
		case OpInsert:
			insSubs = splitStructuralSubBlocks(res.NewDoc, sp.NewStart, sp.NewEnd, sp.OldStart, insSubs)
		}
	}

	// Fast exit when one side has zero structural candidate sub-blocks (e.g. pure additions or pure deletions),
	// unless DiffDir requested unpaired candidates for CrossFileMoves.
	if !keepUnpaired && (len(delSubs) == 0 || len(insSubs) == 0) {
		res.candsBuilt = true
		return
	}

	estShingles := (len(delSubs) + len(insSubs)) * 48
	var arena moveArena
	if estShingles > 0 {
		arena.shingles = make([]uint64, 0, estShingles)
	}

	var delCands []blockCandidate
	if len(delSubs) > 0 {
		delCands = make([]blockCandidate, 0, len(delSubs))
		for _, sub := range delSubs {
			if c, ok := buildCandidate(res.OldDoc, sub[0], sub[1], sub[2], &arena); ok {
				delCands = append(delCands, c)
			}
		}
	}
	var insCands []blockCandidate
	if len(insSubs) > 0 {
		insCands = make([]blockCandidate, 0, len(insSubs))
		for _, sub := range insSubs {
			if c, ok := buildCandidate(res.NewDoc, sub[0], sub[1], sub[2], &arena); ok {
				insCands = append(insCands, c)
			}
		}
	}

	res.candsBuilt = true
	if len(delCands) == 0 || len(insCands) == 0 {
		if keepUnpaired {
			res.unmatchedDel = delCands
			res.unmatchedIns = insCands
		}
		return
	}

	var pairs []pairScore
	minHits := minRequiredMinHashHits(minSim)

	if int64(len(delCands))*int64(len(insCands)) >= 64 && minHits >= 1 {
		idx := newMinHashLSHIndex(len(insCands), func(i int) *blockCandidate { return &insCands[i] })
		for di := range delCands {
			dc := &delCands[di]
			idx.curGen++
			gen := idx.curGen
			idx.touched = idx.touched[:0]

			// 1. Exact / whitespace-normalized trimHash bucket probe:
			th := (dc.trimHash ^ (dc.trimHash >> 32) ^ (uint64(dc.nonBlank) * 0x9e3779b97f4a7c15)) & idx.trimMask
			for nPos := idx.trimHeads[th] - 1; nPos >= 0; nPos = idx.trimNodes[nPos].next {
				nd := idx.trimNodes[nPos]
				if nd.trimHash != dc.trimHash || int(nd.nonBlank) != dc.nonBlank {
					continue
				}
				ii := int(nd.ii)
				ic := &insCands[ii]
				if ic.anchorOld >= dc.start && ic.anchorOld <= dc.end {
					continue
				}
				if checkTrimmedBlockEqual(res.OldDoc, dc.start, dc.end, res.NewDoc, ic.start, ic.end) {
					pairs = append(pairs, pairScore{dIdx: di, iIdx: ii, sim: 1.0})
					idx.exactGen[ii] = gen
				}
			}

			// 2. 32-slot MinHash inverted posting probe:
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
				ic := &insCands[ii]
				if ic.anchorOld >= dc.start && ic.anchorOld <= dc.end {
					continue
				}
				if !diceCardinalityPossible(len(dc.shingles), len(ic.shingles), minSim) {
					continue
				}
				if sim := diceSimilarity(dc.shingles, ic.shingles); sim >= minSim {
					pairs = append(pairs, pairScore{dIdx: di, iIdx: ii, sim: sim})
				}
			}
		}
	} else {
		for di := range delCands {
			dc := &delCands[di]
			for ii := range insCands {
				ic := &insCands[ii]
				if ic.anchorOld >= dc.start && ic.anchorOld <= dc.end {
					continue
				}
				if dc.nonBlank == ic.nonBlank && dc.trimHash == ic.trimHash && checkTrimmedBlockEqual(res.OldDoc, dc.start, dc.end, res.NewDoc, ic.start, ic.end) {
					pairs = append(pairs, pairScore{dIdx: di, iIdx: ii, sim: 1.0})
					continue
				}
				if !diceCardinalityPossible(len(dc.shingles), len(ic.shingles), minSim) {
					continue
				}
				dc.ensureSig()
				ic.ensureSig()
				if minHashEstimate(&dc.sig, &ic.sig)+0.25 < diceToJaccardThreshold(minSim) {
					continue
				}
				if sim := diceSimilarity(dc.shingles, ic.shingles); sim >= minSim {
					pairs = append(pairs, pairScore{dIdx: di, iIdx: ii, sim: sim})
				}
			}
		}
	}

	if len(pairs) == 0 {
		if keepUnpaired {
			res.unmatchedDel = delCands
			res.unmatchedIns = insCands
		}
		return
	}

	slices.SortFunc(pairs, func(a, b pairScore) int {
		if c := cmp.Compare(b.sim, a.sim); c != 0 {
			return c
		}
		lenA := delCands[a.dIdx].end - delCands[a.dIdx].start
		lenB := delCands[b.dIdx].end - delCands[b.dIdx].start
		if c := cmp.Compare(lenB, lenA); c != 0 {
			return c
		}
		if c := cmp.Compare(a.dIdx, b.dIdx); c != 0 {
			return c
		}
		return cmp.Compare(a.iIdx, b.iIdx)
	})

	usedDel := make([]bool, len(delCands))
	usedIns := make([]bool, len(insCands))
	res.DelMoveByLn = make(map[int]int)
	res.InsMoveByLn = make(map[int]int)

	for _, p := range pairs {
		if usedDel[p.dIdx] || usedIns[p.iIdx] {
			continue
		}
		usedDel[p.dIdx] = true
		usedIns[p.iIdx] = true

		dc := delCands[p.dIdx]
		ic := insCands[p.iIdx]
		oldBytes := res.OldDoc.RangeBytes(dc.start, dc.end)
		newBytes := res.NewDoc.RangeBytes(ic.start, ic.end)
		exact := bytes.Equal(oldBytes, newBytes)
		trimExact := exact || (dc.trimHash == ic.trimHash && checkUniformReindentEqual(res.OldDoc, dc.start, dc.end, res.NewDoc, ic.start, ic.end))

		var inner []LineSpan
		if exact {
			inner = []LineSpan{{
				Kind:     OpEqual,
				OldStart: 0,
				OldEnd:   dc.end - dc.start,
				NewStart: 0,
				NewEnd:   ic.end - ic.start,
			}}
		} else {
			subOld := res.OldDoc.subDoc(dc.start, dc.end)
			subNew := res.NewDoc.subDoc(ic.start, ic.end)
			inner = diffDocsHistogramAffix(subOld, subNew, 0, 0, st)
		}

		moveID := len(res.Moves) + 1
		res.Moves = append(res.Moves, MovedBlock{
			ID:         moveID,
			OldStart:   dc.start,
			OldEnd:     dc.end,
			NewStart:   ic.start,
			NewEnd:     ic.end,
			AnchorOld:  ic.anchorOld,
			Exact:      exact,
			TrimExact:  trimExact,
			Similarity: p.sim,
			InnerSpans: inner,
		})
		for ln := dc.start; ln < dc.end; ln++ {
			res.DelMoveByLn[ln] = moveID
		}
		for ln := ic.start; ln < ic.end; ln++ {
			res.InsMoveByLn[ln] = moveID
		}
	}

	if keepUnpaired {
		for di := range delCands {
			if !usedDel[di] {
				res.unmatchedDel = append(res.unmatchedDel, delCands[di])
			}
		}
		for ii := range insCands {
			if !usedIns[ii] {
				res.unmatchedIns = append(res.unmatchedIns, insCands[ii])
			}
		}
	}
}

func checkTrimmedBlockEqual(a *Doc, aLo, aHi int, b *Doc, bLo, bHi int) bool {
	ai, bi := aLo, bLo
	for {
		for ai < aHi && (a.lineFlags(ai)&lineFlagBlank) != 0 {
			ai++
		}
		for bi < bHi && (b.lineFlags(bi)&lineFlagBlank) != 0 {
			bi++
		}
		if ai == aHi && bi == bHi {
			return true
		}
		if ai == aHi || bi == bHi || !bytes.Equal(a.LineTrimmed(ai), b.LineTrimmed(bi)) {
			return false
		}
		ai++
		bi++
	}
}

func checkUniformReindentEqual(a *Doc, aLo, aHi int, b *Doc, bLo, bHi int) bool {
	ai, bi := aLo, bLo
	haveDelta := false
	wantDelta := 0
	for {
		for ai < aHi && (a.lineFlags(ai)&lineFlagBlank) != 0 {
			ai++
		}
		for bi < bHi && (b.lineFlags(bi)&lineFlagBlank) != 0 {
			bi++
		}
		if ai == aHi && bi == bHi {
			return true
		}
		if ai == aHi || bi == bHi {
			return false
		}
		trimA, indA := trimLineAndIndent(a.LineBytes(ai))
		trimB, indB := trimLineAndIndent(b.LineBytes(bi))
		if !bytes.Equal(trimA, trimB) {
			return false
		}
		d := int(indB) - int(indA)
		if !haveDelta {
			wantDelta = d
			haveDelta = true
		} else if d != wantDelta {
			return false
		}
		ai++
		bi++
	}
}
