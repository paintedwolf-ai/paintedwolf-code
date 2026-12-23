package readerfactspec

import (
	"fmt"
	"testing"
)

// For every kind plus an undeclared one, with valid and blank refs and an
// unknown top-level key: the catalog parses exactly the declared kinds on
// well-formed refs.
func TestReaderFreeTemplateCatalogIsClosed(t *testing.T) {
	kinds := append(ReaderFreeKinds(), "undeclared")
	for _, kind := range kinds {
		for _, ref := range []string{"group/template", `" padded"`, `""`} {
			got, err := ParseReaderFreeTemplates(fmt.Appendf(nil, "templates:\n  %s: %s\n", ref, kind))
			valid := kind != "undeclared" && ref == "group/template"
			if valid != (err == nil) {
				t.Fatalf("kind %q ref %q: err = %v", kind, ref, err)
			}
			if valid && got[ref] != kind {
				t.Fatalf("kind %q ref %q: parsed %q", kind, ref, got[ref])
			}
		}
	}
	if _, err := ParseReaderFreeTemplates([]byte("templates: {}\nextra: true\n")); err == nil {
		t.Fatal("unknown key accepted")
	}
}
