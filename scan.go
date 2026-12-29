// Package zm implements a zero-dependency, SIMD-accelerated, move- and structure-aware
// source diff, CRC-32C-verified patch, cross-file refactor analyzer, and conflict-free 3-way merge engine.
package zm

import (
	"bytes"
	"errors"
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

const (
	lineFlagBlank uint8 = 1 << iota
	lineFlagBoilerplate
	lineFlagTopDecl
)

type lineInfo struct {
	start     int    // inclusive byte offset in Doc.raw
	end       int    // exclusive byte offset (includes trailing '\n' if present)
	trimStart int    // inclusive byte offset of horizontal-whitespace-trimmed content
	trimEnd   int    // exclusive byte offset of trimmed content (excludes '\r' and '\n')
	hashExact uint64 // 64-bit hash of raw[start:end]
	hashTrim  uint64 // 64-bit hash of raw[trimStart:trimEnd]
	indent    uint16 // visual column indent of first non-whitespace byte (tab = 4)
	flags     uint8
}

// Doc holds the SIMD-indexed line table over an immutable byte slice.
type Doc struct {
	raw   []byte
	lines []lineInfo
}

// NumLines returns the number of lines in d.
func (d *Doc) NumLines() int { return len(d.lines) }

// LineBytes returns the exact raw slice (including trailing '\n' if present) for line i.
func (d *Doc) LineBytes(i int) []byte {
	ln := d.lines[i]
	return d.raw[ln.start:ln.end]
}

// LineTrimmed returns the trimmed content (without leading/trailing whitespace or newline) for line i.
func (d *Doc) LineTrimmed(i int) []byte {
	ln := d.lines[i]
	return d.raw[ln.trimStart:ln.trimEnd]
}

// RangeBytes returns the contiguous raw slice covering lines [lo, hi).
func (d *Doc) RangeBytes(lo, hi int) []byte {
	if lo >= hi || lo >= len(d.lines) {
		return nil
	}
	return d.raw[d.lines[lo].start:d.lines[hi-1].end]
}

// ScanDoc indexes raw into a line and structural metadata table using 64-byte SIMD newline bitmasks.
func ScanDoc(raw []byte) *Doc {
	if len(raw) == 0 {
		return &Doc{raw: raw}
	}
	estLines := max(16, len(raw)/36)
	lines := make([]lineInfo, 0, estLines)

	lineStart := 0
	i := 0
	n := len(raw)
	for i+64 <= n {
		m := simd.ClassifyBlock64((*[64]byte)(raw[i : i+64]))
		nls := m.Newlines
		for nls != 0 {
			bit := bits.TrailingZeros64(nls)
			end := i + bit + 1
			lines = append(lines, makeLineInfo(raw, lineStart, end))
			lineStart = end
			nls &^= uint64(1) << uint(bit)
		}
		i += 64
	}
	if i < n {
		m := simd.ClassifyTail(raw[i:])
		nls := m.Newlines
		for nls != 0 {
			bit := bits.TrailingZeros64(nls)
			end := i + bit + 1
			lines = append(lines, makeLineInfo(raw, lineStart, end))
			lineStart = end
			nls &^= uint64(1) << uint(bit)
		}
	}
	if lineStart < n {
		lines = append(lines, makeLineInfo(raw, lineStart, n))
	}
	return &Doc{raw: raw, lines: lines}
}

func makeLineInfo(raw []byte, start, end int) lineInfo {
	ts := start
	var indent uint16
	for ts < end {
		c := raw[ts]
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
	te := end
	for te > ts {
		c := raw[te-1]
		if c == '\n' || c == '\r' || c == ' ' || c == '\t' {
			te--
		} else {
			break
		}
	}

	var flags uint8
	trim := raw[ts:te]
	if len(trim) == 0 {
		flags |= lineFlagBlank | lineFlagBoilerplate
		indent = 0
	} else {
		if isBoilerplateTrim(trim) {
			flags |= lineFlagBoilerplate
		}
		if indent == 0 && isTopLevelDecl(trim) {
			flags |= lineFlagTopDecl
		}
	}

	return lineInfo{
		start:     start,
		end:       end,
		trimStart: ts,
		trimEnd:   te,
		hashExact: simd.HashBytes64(raw[start:end]),
		hashTrim:  simd.HashBytes64(trim),
		indent:    indent,
		flags:     flags,
	}
}

func isBoilerplateTrim(t []byte) bool {
	if len(t) <= 3 {
		switch string(t) {
		case "{", "}", "};", "},", ")", ");", "),", "]", "];", "],", "//", "#":
			return true
		}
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
	for _, p := range topDeclPrefixes {
		if bytes.HasPrefix(trim, p) {
			return true
		}
	}
	return false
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

// TokenizeLine splits a single line into lexical tokens (whitespace, words/numbers, string literals,
// multi-char operators, and punctuation), preserving 100% lossless concatenation (`join(tokens) == line`).
func TokenizeLine(line []byte, dst []Token) []Token {
	dst = dst[:0]
	i := 0
	n := len(line)
	for i < n {
		c := line[i]
		// 1. Whitespace run (including '\r', '\n')
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			start := i
			i++
			for i < n && (line[i] == ' ' || line[i] == '\t' || line[i] == '\r' || line[i] == '\n') {
				i++
			}
			raw := line[start:i]
			dst = append(dst, Token{Raw: raw, Hash: simd.HashBytes64(raw), Kind: TokenWS})
			continue
		}
		// 2. Identifier or number word
		if isWordByte(c) {
			start := i
			i++
			for i < n && isWordByte(line[i]) {
				i++
			}
			raw := line[start:i]
			dst = append(dst, Token{Raw: raw, Hash: simd.HashBytes64(raw), Kind: TokenWord})
			continue
		}
		// 3. Quoted string/char literal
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
			dst = append(dst, Token{Raw: raw, Hash: simd.HashBytes64(raw), Kind: TokenString})
			continue
		}
		// 4. Common 2-char operators
		if i+1 < n {
			two := string(line[i : i+2])
			switch two {
			case "==", "!=", "<=", ">=", ":=", "->", "=>", "&&", "||", "+=", "-=", "*=", "/=", "<<", ">>", "::", "//", "/*", "*/":
				raw := line[i : i+2]
				dst = append(dst, Token{Raw: raw, Hash: simd.HashBytes64(raw), Kind: TokenPunct})
				i += 2
				continue
			}
		}
		raw := line[i : i+1]
		dst = append(dst, Token{Raw: raw, Hash: simd.HashBytes64(raw), Kind: TokenPunct})
		i++
	}
	return dst
}

func isWordByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c >= 0x80
}
