package zm_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash/crc32"
	"testing"

	"github.com/townsendmerino/zm"
)

func TestGoldenZMP1CrossPlatformDeterminism(t *testing.T) {
	// Deterministic vectors spanning empty, text edit, moved+edited Go refactor, CRLF/missing-EOF-NL, and binary NUL blobs.
	oldRefactor := []byte(
		"package p\n\n" +
			"func Relocated(x int) int {\n\ta := x + 1\n\tb := a * 2\n\tc := b - 3\n\treturn c\n}\n\n" +
			"func Stay(y int) int {\n\treturn y * 10\n}\n",
	)
	newRefactor := []byte(
		"package p\n\n" +
			"func Stay(y int) int {\n\treturn y * 10\n}\n\n" +
			"func Relocated(x int) int {\n\ta := x + 1\n\tb := a * 20\n\tc := b - 3\n\treturn c\n}\n",
	)

	binOld := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x01, 0x02, 0x03, '\n', 'I', 'E', 'N', 'D', 0x00}
	binNew := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0xFF, 0xFE, '\n', 'I', 'E', 'N', 'D', 0x00}

	type goldenVector struct {
		name       string
		oldB, newB []byte
		opts       []zm.Option
		wantSHA256 string
	}

	vectors := []goldenVector{
		{
			name:       "empty_to_empty",
			oldB:       []byte{},
			newB:       []byte{},
			wantSHA256: "54df946906dfc92a44f8768ce7ee23dbc2f5411cc302a3348ebb4de62dfc4027",
		},
		{
			name:       "single_line_edit",
			oldB:       []byte("alpha\nbeta\ngamma\n"),
			newB:       []byte("alpha\nBETA_V2\ngamma\n"),
			wantSHA256: "dece9406776156f894ebeb249a93369894366cd8a3887c37d92811353a766850",
		},
		{
			name:       "moved_and_edited_function",
			oldB:       oldRefactor,
			newB:       newRefactor,
			wantSHA256: "f6b5b6bcd0ed003c180efd5db35260e92ff7c8fc7479b8b3ebbd3dc3a4f4d676",
		},
		{
			name:       "crlf_to_no_eof_newline",
			oldB:       []byte("line1\r\nline2\r\n"),
			newB:       []byte("line1\r\nline2_no_nl"),
			wantSHA256: "4a62a1ea3d275a99b50007424b3b79426524286832c1981f1b1d913d3c4dccf8",
		},
		{
			name:       "binary_png_with_nuls",
			oldB:       binOld,
			newB:       binNew,
			wantSHA256: "fd940323d8a341038764b3df96359796f52486070e138caee93777698a3f363e",
		},
	}

	crcTbl := crc32.MakeTable(crc32.Castagnoli)
	for _, vec := range vectors {
		t.Run(vec.name, func(t *testing.T) {
			patch, err := zm.CreatePatch(vec.oldB, vec.newB, vec.opts...)
			if err != nil {
				t.Fatalf("CreatePatch: %v", err)
			}
			if len(patch) < 15 || string(patch[:4]) != "ZMP1" {
				t.Fatalf("invalid ZMP1 header on %s", vec.name)
			}
			gotOldCRC := binary.LittleEndian.Uint32(patch[4:8])
			gotNewCRC := binary.LittleEndian.Uint32(patch[8:12])
			if gotOldCRC != crc32.Checksum(vec.oldB, crcTbl) || gotNewCRC != crc32.Checksum(vec.newB, crcTbl) {
				t.Fatalf("CRC-32C header mismatch")
			}

			sum := sha256.Sum256(patch)
			gotHex := hex.EncodeToString(sum[:])
			if gotHex != vec.wantSHA256 {
				t.Fatalf("ZMP1 golden SHA-256 drift on %s:\ngot  %s\nwant %s\n(raw patch len=%d)", vec.name, gotHex, vec.wantSHA256, len(patch))
			}

			out, err := zm.ApplyPatch(vec.oldB, patch)
			if err != nil {
				t.Fatalf("ApplyPatch: %v", err)
			}
			if !bytes.Equal(out, vec.newB) {
				t.Fatalf("ApplyPatch round-trip mismatch")
			}
		})
	}
}
