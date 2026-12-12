package main

import (
	"errors"
	"fmt"
	"math"
	"unicode"
	"unicode/utf8"
)

var errValueOutOfRange = errors.New("grammar value out of target range")

func checkedUint8(field string, v int) (uint8, error) {
	if v < 0 || v > math.MaxUint8 {
		return 0, fmt.Errorf("%w: %s value %d outside uint8 [0, %d]", errValueOutOfRange, field, v, math.MaxUint8)
	}
	return uint8(v), nil
}

func checkedUint16(field string, v int) (uint16, error) {
	if v < 0 || v > math.MaxUint16 {
		return 0, fmt.Errorf("%w: %s value %d outside uint16 [0, %d]", errValueOutOfRange, field, v, math.MaxUint16)
	}
	return uint16(v), nil
}

func checkedUint32(field string, v int) (uint32, error) {
	if v < 0 || int64(v) > math.MaxUint32 {
		return 0, fmt.Errorf("%w: %s value %d outside uint32 [0, %d]", errValueOutOfRange, field, v, uint32(math.MaxUint32))
	}
	return uint32(v), nil
}

func checkedInt16(field string, v int) (int16, error) {
	if v < math.MinInt16 || v > math.MaxInt16 {
		return 0, fmt.Errorf("%w: %s value %d outside int16 [%d, %d]", errValueOutOfRange, field, v, math.MinInt16, math.MaxInt16)
	}
	return int16(v), nil
}

func checkedUnicodeScalar(v uint64) (rune, bool) {
	if v > uint64(unicode.MaxRune) {
		return 0, false
	}
	r := rune(v)
	if !utf8.ValidRune(r) {
		return 0, false
	}
	return r, true
}

func validateExtractedGrammar(g *ExtractedGrammar) error {
	if g == nil {
		return nil
	}
	for _, item := range []struct {
		field string
		val   int
	}{
		{"symbol_count", g.SymbolCount},
		{"token_count", g.TokenCount},
		{"external_token_count", g.ExternalTokenCount},
		{"state_count", g.StateCount},
		{"large_state_count", g.LargeStateCount},
		{"field_count", g.FieldCount},
		{"production_id_count", g.ProductionIDCount},
	} {
		if _, err := checkedUint32(item.field, item.val); err != nil {
			return err
		}
	}
	for i, e := range g.FieldMapEntries {
		if _, err := checkedUint16(fmt.Sprintf("field_map_entries[%d].field_id", i), e.FieldID); err != nil {
			return err
		}
		if _, err := checkedUint8(fmt.Sprintf("field_map_entries[%d].child_index", i), e.ChildIndex); err != nil {
			return err
		}
	}
	for i, lm := range g.LexModes {
		if _, err := checkedUint16(fmt.Sprintf("lex_modes[%d].lex_state", i), lm.LexState); err != nil {
			return err
		}
		if _, err := checkedUint16(fmt.Sprintf("lex_modes[%d].external_lex_state", i), lm.ExternalLexState); err != nil {
			return err
		}
		if _, err := checkedUint16(fmt.Sprintf("lex_modes[%d].reserved_word_set_id", i), lm.ReservedWordSetID); err != nil {
			return err
		}
	}
	if _, err := checkedUint16("max_reserved_word_set_size", g.MaxReservedWordSetSize); err != nil {
		return err
	}
	if g.KeywordCaptureToken != 0 {
		if _, err := checkedUint16("keyword_capture_token", g.KeywordCaptureToken); err != nil {
			return err
		}
	}
	for _, item := range []struct {
		field string
		val   int
	}{
		{"metadata.major_version", g.LanguageMetadataMajor},
		{"metadata.minor_version", g.LanguageMetadataMinor},
		{"metadata.patch_version", g.LanguageMetadataPatch},
	} {
		if _, err := checkedUint8(item.field, item.val); err != nil {
			return err
		}
	}
	return nil
}
