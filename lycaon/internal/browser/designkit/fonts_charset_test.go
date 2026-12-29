package designkit

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/andybalholm/brotli"
	"github.com/lycaon/lycaon/internal/testutil"
)

// woff2Tables holds decoded cmap (codepoint -> nonzero glyph ID) and name metadata.
type woff2Tables struct {
	cmap map[rune]uint32
	name map[uint16][]string
}

func (u *woff2Tables) Has(r rune) bool {
	return u.cmap[r] != 0
}

func (u *woff2Tables) GlyphID(r rune) uint32 {
	return u.cmap[r]
}

// parseWOFF2Tables decompresses a WOFF2 stream and extracts raw cmap and name tables.
func parseWOFF2Tables(data []byte) (*woff2Tables, error) {
	if len(data) < 48 {
		return nil, fmt.Errorf("woff2 data too short (%d bytes)", len(data))
	}
	if string(data[:4]) != "wOF2" {
		return nil, fmt.Errorf("invalid woff2 magic %q", string(data[:4]))
	}

	numTables := binary.BigEndian.Uint16(data[12:14])
	offset := 48

	type tableEntry struct {
		tagIdx       byte
		customTag    string
		streamLength uint32
	}

	readBase128 := func() (uint32, error) {
		var res uint32
		for i := 0; i < 5; i++ {
			if offset >= len(data) {
				return 0, io.ErrUnexpectedEOF
			}
			b := data[offset]
			offset++
			res = (res << 7) | uint32(b&0x7f)
			if (b & 0x80) == 0 {
				return res, nil
			}
		}
		return res, nil
	}

	tables := make([]tableEntry, numTables)
	for i := 0; i < int(numTables); i++ {
		if offset >= len(data) {
			return nil, io.ErrUnexpectedEOF
		}
		flags := data[offset]
		offset++
		tagIdx := flags & 0x3f
		var customTag string
		if tagIdx == 63 {
			if offset+4 > len(data) {
				return nil, io.ErrUnexpectedEOF
			}
			customTag = string(data[offset : offset+4])
			offset += 4
		}
		origLen, err := readBase128()
		if err != nil {
			return nil, err
		}
		streamLen := origLen
		transformVersion := (flags >> 6) & 0x03
		hasTransformLen := (tagIdx == 10 || tagIdx == 11) && transformVersion != 3 ||
			(tagIdx != 10 && tagIdx != 11) && transformVersion != 0
		if hasTransformLen {
			streamLen, err = readBase128()
			if err != nil {
				return nil, err
			}
		}
		tables[i] = tableEntry{
			tagIdx:       tagIdx,
			customTag:    customTag,
			streamLength: streamLen,
		}
	}

	totalCompressedSize := int(binary.BigEndian.Uint32(data[20:24]))
	if offset+totalCompressedSize > len(data) {
		return nil, fmt.Errorf("compressed stream exceeds data: offset=%d, compressed=%d, len=%d", offset, totalCompressedSize, len(data))
	}

	brotliReader := brotli.NewReader(bytes.NewReader(data[offset : offset+totalCompressedSize]))
	decompressed, err := io.ReadAll(brotliReader)
	if err != nil {
		return nil, fmt.Errorf("brotli decompression failed: %w", err)
	}

	var streamOffset uint32
	var cmapData, nameData []byte
	for _, t := range tables {
		size := t.streamLength
		end := int(streamOffset) + int(size)
		if end <= len(decompressed) && int(streamOffset) <= end {
			slice := decompressed[streamOffset:end]
			switch {
			case t.tagIdx == 0 || t.customTag == "cmap":
				cmapData = slice
			case t.tagIdx == 5 || t.customTag == "name":
				nameData = slice
			}
		}
		streamOffset += size
	}

	if len(cmapData) < 4 {
		return nil, fmt.Errorf("cmap table not found or too short")
	}
	cmap, err := parseOpenTypeCmap(cmapData)
	if err != nil {
		return nil, err
	}
	names := parseOpenTypeNameTable(nameData)
	return &woff2Tables{cmap: cmap, name: names}, nil
}

// parseOpenTypeCmap resolves actual nonzero Unicode glyph IDs from Format 4
// (delta and glyphIdArray offset) and Format 12 subtables.
func parseOpenTypeCmap(cmapData []byte) (map[rune]uint32, error) {
	if len(cmapData) < 4 {
		return nil, fmt.Errorf("cmap table too short (%d bytes)", len(cmapData))
	}
	chars := make(map[rune]uint32)
	numSubtables := int(binary.BigEndian.Uint16(cmapData[2:4]))
	for i := 0; i < numSubtables; i++ {
		entryOffset := 4 + i*8
		if entryOffset+8 > len(cmapData) {
			break
		}
		platformID := binary.BigEndian.Uint16(cmapData[entryOffset : entryOffset+2])
		encodingID := binary.BigEndian.Uint16(cmapData[entryOffset+2 : entryOffset+4])
		// Only Unicode cmap subtables (Platform 0 Unicode, or Platform 3 Windows Unicode BMP/full).
		if platformID != 0 && !(platformID == 3 && (encodingID == 1 || encodingID == 10)) {
			continue
		}
		subOffset := int(binary.BigEndian.Uint32(cmapData[entryOffset+4 : entryOffset+8]))
		if subOffset < 0 || subOffset+6 > len(cmapData) {
			continue
		}
		format := binary.BigEndian.Uint16(cmapData[subOffset : subOffset+2])
		switch format {
		case 4:
			parseCmapFormat4(cmapData[subOffset:], chars)
		case 12:
			parseCmapFormat12(cmapData[subOffset:], chars)
		}
	}
	return chars, nil
}

func parseCmapFormat4(sub []byte, chars map[rune]uint32) {
	if len(sub) < 14 {
		return
	}
	segCountX2 := int(binary.BigEndian.Uint16(sub[6:8]))
	if segCountX2%2 != 0 || segCountX2 == 0 {
		return
	}
	segCount := segCountX2 / 2
	endCodesOff := 14
	startCodesOff := endCodesOff + segCount*2 + 2
	idDeltaOff := startCodesOff + segCount*2
	idRangeOff := idDeltaOff + segCount*2
	if idRangeOff+segCount*2 > len(sub) {
		return
	}
	for s := 0; s < segCount; s++ {
		endCode := binary.BigEndian.Uint16(sub[endCodesOff+s*2 : endCodesOff+s*2+2])
		startCode := binary.BigEndian.Uint16(sub[startCodesOff+s*2 : startCodesOff+s*2+2])
		if startCode > endCode || endCode == 0xffff {
			continue
		}
		idDelta := int16(binary.BigEndian.Uint16(sub[idDeltaOff+s*2 : idDeltaOff+s*2+2]))
		rangeOffPos := idRangeOff + s*2
		idRangeOffset := binary.BigEndian.Uint16(sub[rangeOffPos : rangeOffPos+2])
		for c := uint32(startCode); c <= uint32(endCode); c++ {
			var glyphID uint16
			if idRangeOffset == 0 {
				glyphID = uint16(int32(c) + int32(idDelta))
			} else {
				glyphAddr := rangeOffPos + int(idRangeOffset) + 2*int(c-uint32(startCode))
				if glyphAddr < 0 || glyphAddr+2 > len(sub) {
					continue
				}
				raw := binary.BigEndian.Uint16(sub[glyphAddr : glyphAddr+2])
				if raw != 0 {
					glyphID = uint16(int32(raw) + int32(idDelta))
				}
			}
			if glyphID != 0 {
				chars[rune(c)] = uint32(glyphID)
			}
		}
	}
}

func parseCmapFormat12(sub []byte, chars map[rune]uint32) {
	if len(sub) < 16 {
		return
	}
	numGroups := binary.BigEndian.Uint32(sub[12:16])
	maxGroups := uint32((len(sub) - 16) / 12)
	if numGroups > maxGroups {
		numGroups = maxGroups
	}
	for g := uint32(0); g < numGroups; g++ {
		grp := 16 + int(g)*12
		startChar := binary.BigEndian.Uint32(sub[grp : grp+4])
		endChar := binary.BigEndian.Uint32(sub[grp+4 : grp+8])
		startGlyph := binary.BigEndian.Uint32(sub[grp+8 : grp+12])
		if startChar > endChar || startChar > 0x10ffff {
			continue
		}
		if endChar > 0x10ffff {
			endChar = 0x10ffff
		}
		for c := startChar; c <= endChar; c++ {
			glyphID := startGlyph + (c - startChar)
			if glyphID != 0 {
				chars[rune(c)] = glyphID
			}
		}
	}
}

// parseOpenTypeNameTable decodes English/Unicode family names from an OpenType name table.
func parseOpenTypeNameTable(nameData []byte) map[uint16][]string {
	out := make(map[uint16][]string)
	if len(nameData) < 6 {
		return out
	}
	count := int(binary.BigEndian.Uint16(nameData[2:4]))
	storageOff := int(binary.BigEndian.Uint16(nameData[4:6]))
	if storageOff > len(nameData) {
		return out
	}
	for i := 0; i < count; i++ {
		rec := 6 + i*12
		if rec+12 > len(nameData) {
			break
		}
		platformID := binary.BigEndian.Uint16(nameData[rec : rec+2])
		encodingID := binary.BigEndian.Uint16(nameData[rec+2 : rec+4])
		nameID := binary.BigEndian.Uint16(nameData[rec+6 : rec+8])
		length := int(binary.BigEndian.Uint16(nameData[rec+8 : rec+10]))
		strOff := storageOff + int(binary.BigEndian.Uint16(nameData[rec+10:rec+12]))
		if strOff < storageOff || strOff+length > len(nameData) || length == 0 {
			continue
		}
		raw := nameData[strOff : strOff+length]
		var decoded string
		switch {
		case platformID == 0 || (platformID == 3 && (encodingID == 1 || encodingID == 10)):
			if length%2 != 0 {
				continue
			}
			u16 := make([]uint16, length/2)
			for j := range u16 {
				u16[j] = binary.BigEndian.Uint16(raw[j*2 : j*2+2])
			}
			decoded = strings.TrimSpace(string(utf16.Decode(u16)))
		case platformID == 1 && encodingID == 0:
			decoded = strings.TrimSpace(string(raw))
		default:
			continue
		}
		if decoded != "" {
			out[nameID] = append(out[nameID], decoded)
		}
	}
	return out
}

func parseWOFF2Cmap(data []byte) (*woff2Tables, error) {
	return parseWOFF2Tables(data)
}

func normalizeFontName(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

// evidencedFamilyAliases lists the exact variable-font default-instance or
// optical-size family names present in the bundled WOFF2 name tables (ID 16/1).
// Arbitrary suffix words are intentionally rejected so unrelated faces sharing
// a prefix (e.g., "Inter Unrelated") cannot pass as a catalog family.
var evidencedFamilyAliases = map[string]map[string]bool{
	"dm sans":       {"dm sans 9pt": true},
	"inter":         {"inter variable": true},
	"source sans 3": {"source sans 3 extralight": true},
	"space grotesk": {"space grotesk light": true},
}

func decodedNameMatchesFamily(decoded, catalogFamily string) bool {
	normDecoded := normalizeFontName(decoded)
	normCatalog := normalizeFontName(catalogFamily)
	if normDecoded == normCatalog {
		return true
	}
	return evidencedFamilyAliases[normCatalog][normDecoded]
}

// authoritativeFamilyNames returns OpenType typographic family (ID 16) when
// present, otherwise font family (ID 1), and only falls back to full display
// name (ID 4) when neither family record exists.
func authoritativeFamilyNames(nameTable map[uint16][]string) []string {
	if len(nameTable[16]) > 0 {
		return nameTable[16]
	}
	if len(nameTable[1]) > 0 {
		return nameTable[1]
	}
	return nameTable[4]
}

// matchDecodedFaceToFamily verifies that every authoritative family record
// matches catalogFamily (returning its normalized canonical name), so a display
// name (ID 4) can never mask a contradicting family record (ID 16 / ID 1).
func matchDecodedFaceToFamily(nameTable map[uint16][]string, catalogFamily string) (string, error) {
	auth := authoritativeFamilyNames(nameTable)
	if len(auth) == 0 {
		return "", fmt.Errorf("no decodable OpenType name records")
	}
	for _, name := range auth {
		if !decodedNameMatchesFamily(name, catalogFamily) {
			return "", fmt.Errorf("authoritative OpenType family %q does not match published family %q", name, catalogFamily)
		}
	}
	return normalizeFontName(auth[0]), nil
}

// TestBundledFontFacesMatchCatalogFamilies decodes internal OpenType name records
// for every shipped WOFF2 asset to detect swapped faces across the catalog.
func TestBundledFontFacesMatchCatalogFamilies(t *testing.T) {
	catalogFonts := GetCatalog().Fonts
	seenDecoded := make(map[string]string, len(catalogFonts))

	for _, family := range catalogFonts {
		f, ok := LookupFont(family)
		if !ok {
			t.Fatalf("catalog font %q cannot be resolved", family)
		}
		data, err := FontFile(f.File)
		testutil.FailErr(t, "read "+f.File, err)
		tables, err := parseWOFF2Tables(data)
		testutil.FailErr(t, "parse WOFF2 tables for "+f.File, err)

		matchedName, err := matchDecodedFaceToFamily(tables.name, f.Family)
		if err != nil {
			t.Fatalf("%s (%s): %v", f.Family, f.File, err)
		}

		if prev, dup := seenDecoded[matchedName]; dup {
			t.Fatalf("%s (%s): decoded face name %q collides with %s", f.Family, f.File, matchedName, prev)
		}
		seenDecoded[matchedName] = f.Family

		// Ensure this asset's authoritative family name does not match any other catalog family.
		for _, other := range catalogFonts {
			if other == f.Family {
				continue
			}
			if _, otherErr := matchDecodedFaceToFamily(tables.name, other); otherErr == nil {
				t.Errorf("%s (%s): authoritative OpenType family %q unexpectedly matches other catalog family %q", f.Family, f.File, matchedName, other)
			}
		}
	}
}

func TestDecodedFaceNameMatchingControls(t *testing.T) {
	t.Run("rejects same-prefix decoys absent from catalog", func(t *testing.T) {
		for _, tc := range []struct {
			decoded string
			catalog string
		}{
			{"Inter Unrelated", "Inter"},
			{"Inter Display", "Inter"},
			{"DM Sans Display", "DM Sans"},
			{"Space Grotesk Mono", "Space Grotesk"},
			{"Source Sans 3 Condensed", "Source Sans 3"},
		} {
			if decodedNameMatchesFamily(tc.decoded, tc.catalog) {
				t.Errorf("expected same-prefix decoy %q to be rejected for %q", tc.decoded, tc.catalog)
			}
			if _, err := matchDecodedFaceToFamily(map[uint16][]string{1: {tc.decoded}}, tc.catalog); err == nil {
				t.Errorf("expected matchDecodedFaceToFamily to reject decoy %q for %q", tc.decoded, tc.catalog)
			}
		}
	})

	t.Run("rejects contradictory authoritative family even when display name matches", func(t *testing.T) {
		// Typographic family (ID 16) contradicts full display name (ID 4).
		if _, err := matchDecodedFaceToFamily(map[uint16][]string{
			16: {"Unrelated Family"},
			1:  {"Inter"},
			4:  {"Inter"},
		}, "Inter"); err == nil {
			t.Fatalf("expected contradicting ID 16 to be rejected despite matching ID 1/4")
		}
		// Font family (ID 1) contradicts full display name (ID 4).
		if _, err := matchDecodedFaceToFamily(map[uint16][]string{
			1: {"Other Sans"},
			4: {"Inter"},
		}, "Inter"); err == nil {
			t.Fatalf("expected contradicting ID 1 to be rejected despite matching ID 4")
		}
	})

	t.Run("accepts evidenced aliases for their own family only", func(t *testing.T) {
		for _, tc := range []struct {
			alias   string
			catalog string
			other   string
		}{
			{"Inter Variable", "Inter", "DM Sans"},
			{"DM Sans 9pt", "DM Sans", "Inter"},
			{"Source Sans 3 ExtraLight", "Source Sans 3", "Source Serif 4"},
			{"Space Grotesk Light", "Space Grotesk", "Fraunces"},
		} {
			if _, err := matchDecodedFaceToFamily(map[uint16][]string{1: {tc.alias}, 4: {tc.alias}}, tc.catalog); err != nil {
				t.Errorf("expected evidenced alias %q to match %q: %v", tc.alias, tc.catalog, err)
			}
			if _, err := matchDecodedFaceToFamily(map[uint16][]string{1: {tc.alias}}, tc.other); err == nil {
				t.Errorf("expected alias %q to be rejected for unrelated family %q", tc.alias, tc.other)
			}
		}
	})
}

func buildCmapTable(subtables ...[]byte) []byte {
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.BigEndian, uint16(0)) // version
	_ = binary.Write(&buf, binary.BigEndian, uint16(len(subtables)))
	offset := uint32(4 + len(subtables)*8)
	for _, sub := range subtables {
		_ = binary.Write(&buf, binary.BigEndian, uint16(3)) // Windows
		_ = binary.Write(&buf, binary.BigEndian, uint16(1)) // Unicode BMP
		_ = binary.Write(&buf, binary.BigEndian, offset)
		offset += uint32(len(sub))
	}
	for _, sub := range subtables {
		buf.Write(sub)
	}
	return buf.Bytes()
}

// TestCmapParserRejectsZeroGlyphHolesAndMalformedInput verifies format 4 delta/offset
// and format 12 group glyph resolution, rejecting zero-glyph holes while keeping mapped neighbors.
func TestCmapParserRejectsZeroGlyphHolesAndMalformedInput(t *testing.T) {
	t.Run("format 4 idDelta zero-glyph hole vs mapped neighbors", func(t *testing.T) {
		// Range U+2500..U+2502 with idDelta = -0x2501 so:
		// U+2500 -> 0xFFFF (nonzero), U+2501 -> 0x0000 (hole!), U+2502 -> 0x0001 (nonzero).
		var sub bytes.Buffer
		_ = binary.Write(&sub, binary.BigEndian, uint16(4))  // format
		_ = binary.Write(&sub, binary.BigEndian, uint16(32)) // length
		_ = binary.Write(&sub, binary.BigEndian, uint16(0))  // language
		_ = binary.Write(&sub, binary.BigEndian, uint16(4))  // segCountX2 (2 segs)
		_ = binary.Write(&sub, binary.BigEndian, uint16(4))  // searchRange
		_ = binary.Write(&sub, binary.BigEndian, uint16(1))  // entrySelector
		_ = binary.Write(&sub, binary.BigEndian, uint16(0))  // rangeShift
		_ = binary.Write(&sub, binary.BigEndian, []uint16{0x2502, 0xffff})
		_ = binary.Write(&sub, binary.BigEndian, uint16(0)) // reservedPad
		_ = binary.Write(&sub, binary.BigEndian, []uint16{0x2500, 0xffff})
		delta := uint16(0x10000 - 0x2501)
		_ = binary.Write(&sub, binary.BigEndian, []uint16{delta, 1})
		_ = binary.Write(&sub, binary.BigEndian, []uint16{0, 0})

		chars, err := parseOpenTypeCmap(buildCmapTable(sub.Bytes()))
		testutil.FailErr(t, "parse format 4 idDelta", err)
		if chars[0x2500] == 0 {
			t.Errorf("expected U+2500 to map to nonzero glyph, got 0")
		}
		if chars[0x2501] != 0 {
			t.Errorf("expected U+2501 zero-glyph hole to be unmapped, got glyph %d", chars[0x2501])
		}
		if chars[0x2502] == 0 {
			t.Errorf("expected U+2502 to map to nonzero glyph, got 0")
		}
	})

	t.Run("format 4 idRangeOffset glyphIdArray zero-glyph hole vs mapped neighbors", func(t *testing.T) {
		// Range U+2712..U+2714 with idRangeOffset pointing into glyphIdArray [41, 0, 43].
		var sub bytes.Buffer
		_ = binary.Write(&sub, binary.BigEndian, uint16(4))  // format
		_ = binary.Write(&sub, binary.BigEndian, uint16(38)) // length
		_ = binary.Write(&sub, binary.BigEndian, uint16(0))  // language
		_ = binary.Write(&sub, binary.BigEndian, uint16(4))  // segCountX2 (2 segs)
		_ = binary.Write(&sub, binary.BigEndian, uint16(4))
		_ = binary.Write(&sub, binary.BigEndian, uint16(1))
		_ = binary.Write(&sub, binary.BigEndian, uint16(0))
		_ = binary.Write(&sub, binary.BigEndian, []uint16{0x2714, 0xffff})
		_ = binary.Write(&sub, binary.BigEndian, uint16(0))
		_ = binary.Write(&sub, binary.BigEndian, []uint16{0x2712, 0xffff})
		_ = binary.Write(&sub, binary.BigEndian, []uint16{0, 1})
		// idRangeOffset for seg 0 is 4 bytes (skips seg 0 + seg 1 = 4 bytes to glyphIdArray[0]).
		_ = binary.Write(&sub, binary.BigEndian, []uint16{4, 0})
		_ = binary.Write(&sub, binary.BigEndian, []uint16{41, 0, 43})

		chars, err := parseOpenTypeCmap(buildCmapTable(sub.Bytes()))
		testutil.FailErr(t, "parse format 4 idRangeOffset", err)
		if chars[0x2712] != 41 {
			t.Errorf("U+2712 glyph = %d, want 41", chars[0x2712])
		}
		if chars[0x2713] != 0 {
			t.Errorf("U+2713 zero-glyph hole must be unmapped, got %d", chars[0x2713])
		}
		if chars[0x2714] != 43 {
			t.Errorf("U+2714 glyph = %d, want 43", chars[0x2714])
		}
	})

	t.Run("format 12 group with startGlyphID 0 excludes hole and maps neighbor", func(t *testing.T) {
		var sub bytes.Buffer
		_ = binary.Write(&sub, binary.BigEndian, uint16(12)) // format
		_ = binary.Write(&sub, binary.BigEndian, uint16(0))  // reserved
		_ = binary.Write(&sub, binary.BigEndian, uint32(28)) // length
		_ = binary.Write(&sub, binary.BigEndian, uint32(0))  // language
		_ = binary.Write(&sub, binary.BigEndian, uint32(1))  // numGroups
		_ = binary.Write(&sub, binary.BigEndian, uint32(0x1f600))
		_ = binary.Write(&sub, binary.BigEndian, uint32(0x1f601))
		_ = binary.Write(&sub, binary.BigEndian, uint32(0)) // startGlyphID = 0 -> hole at 0x1f600, glyph 1 at 0x1f601

		chars, err := parseOpenTypeCmap(buildCmapTable(sub.Bytes()))
		testutil.FailErr(t, "parse format 12", err)
		if chars[0x1f600] != 0 {
			t.Errorf("U+1F600 zero-glyph hole must be unmapped, got %d", chars[0x1f600])
		}
		if chars[0x1f601] != 1 {
			t.Errorf("U+1F601 glyph = %d, want 1", chars[0x1f601])
		}
	})

	t.Run("bounded malformed cmap inputs do not panic or allocate unboundedly", func(t *testing.T) {
		if _, err := parseOpenTypeCmap([]byte{0, 0}); err == nil {
			t.Fatal("expected error for truncated cmap header")
		}
		// Malformed format 12 claiming 1_000_000 groups in a 28-byte buffer with out-of-range endChar.
		var sub bytes.Buffer
		_ = binary.Write(&sub, binary.BigEndian, uint16(12))
		_ = binary.Write(&sub, binary.BigEndian, uint16(0))
		_ = binary.Write(&sub, binary.BigEndian, uint32(28))
		_ = binary.Write(&sub, binary.BigEndian, uint32(0))
		_ = binary.Write(&sub, binary.BigEndian, uint32(1_000_000))
		_ = binary.Write(&sub, binary.BigEndian, uint32(0x110000))
		_ = binary.Write(&sub, binary.BigEndian, uint32(0xffffffff))
		_ = binary.Write(&sub, binary.BigEndian, uint32(1))
		chars, err := parseOpenTypeCmap(buildCmapTable(sub.Bytes()))
		testutil.FailErr(t, "bounded malformed format 12", err)
		if len(chars) != 0 {
			t.Errorf("expected 0 mapped chars from out-of-Unicode group, got %d", len(chars))
		}
	})
}

// TestJetBrainsMonoContainsTerminalAndBoxDrawing asserts box-drawing, block element, arrow, and symbol glyph coverage.
func TestJetBrainsMonoContainsTerminalAndBoxDrawing(t *testing.T) {
	data, err := FontFile("JetBrainsMono.woff2")
	testutil.FailErr(t, "read JetBrainsMono.woff2", err)

	unpacker, err := parseWOFF2Cmap(data)
	testutil.FailErr(t, "parse WOFF2 cmap", err)

	requiredBoxDrawing := []struct {
		char rune
		name string
	}{
		{'─', "U+2500 box light horizontal"},
		{'━', "U+2501 box heavy horizontal"},
		{'│', "U+2502 box light vertical"},
		{'┌', "U+250C box light down and right"},
		{'┐', "U+2510 box light down and left"},
		{'└', "U+2514 box light up and right"},
		{'┘', "U+2518 box light up and left"},
		{'┼', "U+253C box light vertical and horizontal"},
		{'═', "U+2550 box double horizontal"},
		{'║', "U+2551 box double vertical"},
	}

	for _, tc := range requiredBoxDrawing {
		if !unpacker.Has(tc.char) {
			t.Errorf("JetBrainsMono.woff2 missing required box-drawing glyph %s (%c)", tc.name, tc.char)
		}
	}

	requiredBlockElements := []struct {
		char rune
		name string
	}{
		{'█', "U+2588 full block"},
		{'▀', "U+2580 upper half block"},
		{'▄', "U+2584 lower half block"},
	}

	for _, tc := range requiredBlockElements {
		if !unpacker.Has(tc.char) {
			t.Errorf("JetBrainsMono.woff2 missing required block element glyph %s (%c)", tc.name, tc.char)
		}
	}

	requiredSymbols := []struct {
		char rune
		name string
	}{
		{'←', "U+2190 leftwards arrow"},
		{'↑', "U+2191 upwards arrow"},
		{'→', "U+2192 rightwards arrow"},
		{'↓', "U+2193 downwards arrow"},
		{'✓', "U+2713 check mark"},
	}

	for _, tc := range requiredSymbols {
		if !unpacker.Has(tc.char) {
			t.Errorf("JetBrainsMono.woff2 missing required symbol glyph %s (%c)", tc.name, tc.char)
		}
	}

	if len(unpacker.cmap) < 1000 {
		t.Fatalf("JetBrainsMono.woff2 contains only %d mapped glyphs, expected complete character set (>1000)", len(unpacker.cmap))
	}
}

// TestInterContainsCompleteExtendedCharSet asserts Latin Extended, Greek, Cyrillic, and symbol glyph coverage.
func TestInterContainsCompleteExtendedCharSet(t *testing.T) {
	data, err := FontFile("Inter.woff2")
	testutil.FailErr(t, "read Inter.woff2", err)

	unpacker, err := parseWOFF2Cmap(data)
	testutil.FailErr(t, "parse WOFF2 cmap", err)

	requiredGlyphs := []struct {
		char rune
		name string
	}{
		{'Ā', "U+0100 Latin capital A with macron"},
		{'А', "U+0410 Cyrillic capital A"},
		{'Α', "U+0391 Greek capital Alpha"},
		{'→', "U+2192 rightwards arrow"},
		{'✓', "U+2713 check mark"},
	}

	for _, tc := range requiredGlyphs {
		if !unpacker.Has(tc.char) {
			t.Errorf("Inter.woff2 missing required glyph %s (%c)", tc.name, tc.char)
		}
	}

	if len(unpacker.cmap) < 2000 {
		t.Fatalf("Inter.woff2 contains only %d mapped glyphs, expected complete character set (>2000)", len(unpacker.cmap))
	}
}
