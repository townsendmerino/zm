package zm

import (
	"bytes"
	"cmp"
	"slices"
)

const (
	minHashSlots     = 32
	minMoveLines     = 3
	minMoveTokens    = 10
	defaultMoveSimTh = 0.55
)

// MovedBlock describes a block of lines relocated from OldStart..OldEnd in the old document
// to NewStart..NewEnd in the new document, optionally carrying inner sub-block edits!
type MovedBlock struct {
	ID         int
	OldStart   int
	OldEnd     int
	NewStart   int
	NewEnd     int
	AnchorOld  int        // base/old line index immediately where NewStart..NewEnd was inserted!
	Exact      bool       // true when raw bytes are 100% identical
	TrimExact  bool       // true when whitespace-trimmed lines are 100% identical (e.g. pure re-indent)
	Similarity float64    // [0.0, 1.0] similarity score
	InnerSpans []LineSpan // relative to OldStart and NewStart (always populated!)
}

// DiffResult holds the full structural line diff and detected moved blocks between OldDoc and NewDoc.
type DiffResult struct {
	OldDoc      *Doc
	NewDoc      *Doc
	Spans       []LineSpan
	Moves       []MovedBlock
	DelMoveByLn map[int]int // old line idx -> Move.ID (1-based)
	InsMoveByLn map[int]int // new line idx -> Move.ID (1-based)
	Err         error
}

type diffConfig struct {
	detectMoves bool
	minMoveSim  float64
	contextLn   int
	color       bool
	workers     int
	tokenMerge  bool
	maxMemory   int64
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
		workers:     8,
		tokenMerge:  false,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

// Diff computes a Histogram Patience line diff and pairs exact + edited moved blocks between oldBytes and newBytes.
func Diff(oldBytes, newBytes []byte, opts ...Option) *DiffResult {
	cfg := defaultDiffConfig(opts)
	if cfg.maxMemory > 0 {
		// Estimate raw + line-table overhead (~64 bytes per newline) before allocating Doc tables:
		estMem := int64(len(oldBytes)+len(newBytes)) + int64(bytes.Count(oldBytes, []byte{'\n'})+bytes.Count(newBytes, []byte{'\n'})+2)*64
		if estMem > cfg.maxMemory {
			return &DiffResult{OldDoc: &Doc{}, NewDoc: &Doc{}, Err: ErrLimitExceeded}
		}
	}
	oldDoc := ScanDoc(oldBytes)
	newDoc := ScanDoc(newBytes)
	return diffScannedDocs(oldDoc, newDoc, &cfg)
}

func diffScannedDocs(oldDoc, newDoc *Doc, cfg *diffConfig) *DiffResult {
	spans := diffDocsHistogram(oldDoc, newDoc)
	res := &DiffResult{
		OldDoc: oldDoc,
		NewDoc: newDoc,
		Spans:  spans,
	}
	if !cfg.detectMoves {
		return res
	}
	detectMovedBlocks(res, cfg.minMoveSim)
	return res
}

type blockCandidate struct {
	doc       *Doc
	start     int
	end       int
	anchorOld int // old-doc line index corresponding to this insertion hunk
	nonBlank  int
	tokenCnt  int
	trimHash  uint64 // rolling hash of all trimmed non-blank lines (for O(1) exact/re-indented match!)
	sig       [minHashSlots]uint64
	shingles  []uint64 // sorted deduplicated token-3-gram & trimmed-line hashes for exact Dice verification!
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

// splitStructuralSubBlocks divides a multi-declaration deletion/insertion span at top-level
// declaration boundaries (e.g., `func Foo`, `func Bar`) so individual moved functions isolate cleanly!
func splitStructuralSubBlocks(doc *Doc, lo, hi, anchorOld int) [][3]int {
	// Trim leading/trailing blank lines from candidate block:
	for lo < hi && (doc.lines[lo].flags&lineFlagBlank) != 0 {
		lo++
	}
	for hi > lo && (doc.lines[hi-1].flags&lineFlagBlank) != 0 {
		hi--
	}
	if hi-lo < minMoveLines {
		return nil
	}

	var cuts []int
	cuts = append(cuts, lo)
	for i := lo + 1; i < hi; i++ {
		if (doc.lines[i].flags & lineFlagTopDecl) != 0 {
			// Include immediately preceding comment lines (e.g., Go doc comments) with the declaration!
			declStart := i
			for declStart > cuts[len(cuts)-1]+1 {
				prevTrim := doc.LineTrimmed(declStart - 1)
				if bytes.HasPrefix(prevTrim, []byte("//")) || bytes.HasPrefix(prevTrim, []byte("#")) || bytes.HasPrefix(prevTrim, []byte("/*")) || bytes.HasPrefix(prevTrim, []byte("*")) || bytes.HasPrefix(prevTrim, []byte("@")) || bytes.HasPrefix(prevTrim, []byte("#[")) {
					declStart--
				} else {
					break
				}
			}
			if declStart-cuts[len(cuts)-1] >= minMoveLines && hi-declStart >= minMoveLines {
				cuts = append(cuts, declStart)
			}
		}
	}
	cuts = append(cuts, hi)

	var out [][3]int
	for idx := 0; idx+1 < len(cuts); idx++ {
		s, e := cuts[idx], cuts[idx+1]
		for s < e && (doc.lines[s].flags&lineFlagBlank) != 0 {
			s++
		}
		for e > s && (doc.lines[e-1].flags&lineFlagBlank) != 0 {
			e--
		}
		if e-s >= minMoveLines {
			out = append(out, [3]int{s, e, anchorOld})
		}
	}
	return out
}

func buildCandidate(doc *Doc, lo, hi, anchorOld int) (blockCandidate, bool) {
	cand := blockCandidate{
		doc:       doc,
		start:     lo,
		end:       hi,
		anchorOld: anchorOld,
	}
	for s := range minHashSlots {
		cand.sig[s] = ^uint64(0)
	}

	var rawShingles []uint64
	var nonWSToks []uint64
	var tokBuf []Token
	var rollingTrim uint64 = 0xcbf29ce484222325

	for i := lo; i < hi; i++ {
		ln := doc.lines[i]
		if (ln.flags & lineFlagBlank) != 0 {
			continue
		}
		cand.nonBlank++
		rollingTrim = (rollingTrim ^ ln.hashTrim) * 0x100000001b3
		if (ln.flags & lineFlagBoilerplate) == 0 {
			// Weight full trimmed non-boilerplate lines as strong shingles
			rawShingles = append(rawShingles, ln.hashTrim^0x5555555555555555)
		}
		tokBuf = TokenizeLine(doc.raw[ln.trimStart:ln.trimEnd], tokBuf[:0])
		for _, tk := range tokBuf {
			if tk.Kind != TokenWS {
				cand.tokenCnt++
				nonWSToks = append(nonWSToks, tk.Hash)
			}
		}
	}

	if cand.nonBlank < minMoveLines || cand.tokenCnt < minMoveTokens {
		return cand, false
	}

	// Add lexical token 3-gram shingles so inner variable/expression edits still preserve high overlap!
	for i := 0; i+2 < len(nonWSToks); i++ {
		g := nonWSToks[i]*0x9e3779b185ebca87 ^ nonWSToks[i+1]*0xc2b2ae3d27d4eb4f ^ nonWSToks[i+2]
		rawShingles = append(rawShingles, g)
	}
	if len(rawShingles) == 0 {
		return cand, false
	}

	slices.Sort(rawShingles)
	rawShingles = slices.Compact(rawShingles)
	cand.shingles = rawShingles
	cand.trimHash = rollingTrim

	for _, sh := range rawShingles {
		for s := range minHashSlots {
			v := mix64(sh ^ minHashSeeds[s])
			if v < cand.sig[s] {
				cand.sig[s] = v
			}
		}
	}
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

func detectMovedBlocks(res *DiffResult, minSim float64) {
	// Identify pure deletion regions and pure insertion regions that are NOT adjacent replacements
	// (an in-place modification at the exact same position `del.OldEnd == ins.OldStart` where del & ins
	// sit back-to-back is an in-place edit, NOT a relocation — UNLESS a sub-function inside a multi-function
	// hunk moved to a non-adjacent location!).
	var delCands []blockCandidate
	var insCands []blockCandidate

	for idx := 0; idx < len(res.Spans); idx++ {
		sp := res.Spans[idx]
		switch sp.Kind {
		case OpDelete:
			for _, sub := range splitStructuralSubBlocks(res.OldDoc, sp.OldStart, sp.OldEnd, sp.OldStart) {
				if c, ok := buildCandidate(res.OldDoc, sub[0], sub[1], sub[2]); ok {
					delCands = append(delCands, c)
				}
			}
		case OpInsert:
			for _, sub := range splitStructuralSubBlocks(res.NewDoc, sp.NewStart, sp.NewEnd, sp.OldStart) {
				if c, ok := buildCandidate(res.NewDoc, sub[0], sub[1], sub[2]); ok {
					insCands = append(insCands, c)
				}
			}
		}
	}

	if len(delCands) == 0 || len(insCands) == 0 {
		return
	}

	type pairScore struct {
		dIdx int
		iIdx int
		sim  float64
	}
	var pairs []pairScore

	for di := range delCands {
		dc := &delCands[di]
		for ii := range insCands {
			ic := &insCands[ii]
			// Skip stationary in-place edits at the exact same base line anchor!
			if ic.anchorOld >= dc.start && ic.anchorOld <= dc.end {
				continue
			}

			// O(1) fast check for exact or whitespace-normalized identical move!
			if dc.nonBlank == ic.nonBlank && dc.trimHash == ic.trimHash && checkTrimmedBlockEqual(res.OldDoc, dc.start, dc.end, res.NewDoc, ic.start, ic.end) {
				pairs = append(pairs, pairScore{dIdx: di, iIdx: ii, sim: 1.0})
				continue
			}

			// Fast 32-slot MinHash pre-filter before exact shingle Dice verification:
			est := minHashEstimate(&dc.sig, &ic.sig)
			if est+0.20 < minSim {
				continue
			}
			sim := diceSimilarity(dc.shingles, ic.shingles)
			if sim >= minSim {
				pairs = append(pairs, pairScore{dIdx: di, iIdx: ii, sim: sim})
			}
		}
	}

	if len(pairs) == 0 {
		return
	}

	slices.SortFunc(pairs, func(a, b pairScore) int {
		if c := cmp.Compare(b.sim, a.sim); c != 0 {
			return c
		}
		lenA := delCands[a.dIdx].end - delCands[a.dIdx].start
		lenB := delCands[b.dIdx].end - delCands[b.dIdx].start
		return cmp.Compare(lenB, lenA)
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
		// TrimExact is ONLY true when every non-blank line shifted by the exact same uniform indentation delta
		// (so dedenting a statement out of an `if` in Python/Go is NEVER hidden as "re-indented"!).
		trimExact := exact || (dc.trimHash == ic.trimHash && checkUniformReindentEqual(res.OldDoc, dc.start, dc.end, res.NewDoc, ic.start, ic.end))

		// Compute inner sub-block line alignment for moved+edited blocks:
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
			subOld := &Doc{raw: res.OldDoc.raw, lines: res.OldDoc.lines[dc.start:dc.end]}
			subNew := &Doc{raw: res.NewDoc.raw, lines: res.NewDoc.lines[ic.start:ic.end]}
			inner = diffDocsHistogram(subOld, subNew)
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
}

func checkTrimmedBlockEqual(a *Doc, aLo, aHi int, b *Doc, bLo, bHi int) bool {
	ai, bi := aLo, bLo
	for {
		for ai < aHi && (a.lines[ai].flags&lineFlagBlank) != 0 {
			ai++
		}
		for bi < bHi && (b.lines[bi].flags&lineFlagBlank) != 0 {
			bi++
		}
		if ai == aHi && bi == bHi {
			return true
		}
		if ai == aHi || bi == bHi || !linesEqualTrim(a, ai, b, bi) {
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
		for ai < aHi && (a.lines[ai].flags&lineFlagBlank) != 0 {
			ai++
		}
		for bi < bHi && (b.lines[bi].flags&lineFlagBlank) != 0 {
			bi++
		}
		if ai == aHi && bi == bHi {
			return true
		}
		if ai == aHi || bi == bHi || !linesEqualTrim(a, ai, b, bi) {
			return false
		}
		d := int(b.lines[bi].indent) - int(a.lines[ai].indent)
		if !haveDelta {
			wantDelta = d
			haveDelta = true
		} else if d != wantDelta {
			return false // non-uniform relative indentation change!
		}
		ai++
		bi++
	}
}
