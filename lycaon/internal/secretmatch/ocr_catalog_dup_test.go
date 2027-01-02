package secretmatch

import (
	"strings"
	"testing"
)

func TestParseOCRConfusionCatalogRefusesRepeatedGlyphInSameClass(t *testing.T) {
	t.Parallel()
	valid := []byte("version: 1\nclasses:\n  - reason: zero vs O\n    glyphs: [\"0\", \"O\"]\n")
	if _, err := parseOCRConfusions(valid); err != nil {
		t.Fatalf("valid catalog rejected: %v", err)
	}
	sameClassDup := []byte("version: 1\nclasses:\n  - reason: duplicate in same class\n    glyphs: [\"0\", \"0\"]\n")
	if _, err := parseOCRConfusions(sameClassDup); err == nil || !strings.Contains(err.Error(), "listed twice") {
		t.Fatalf("same-class duplicate glyph err = %v, want 'listed twice'", err)
	}
	crossClassDup := []byte("version: 1\nclasses:\n  - reason: first\n    glyphs: [\"0\", \"O\"]\n  - reason: second\n    glyphs: [\"O\", \"Q\"]\n")
	if _, err := parseOCRConfusions(crossClassDup); err == nil || !strings.Contains(err.Error(), "listed twice") {
		t.Fatalf("cross-class duplicate glyph err = %v, want 'listed twice'", err)
	}
}
