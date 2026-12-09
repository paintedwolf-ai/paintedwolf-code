package prompts

import (
	"fmt"
	"testing"
)

// For every kind plus an undeclared one, with valid and blank refs and an
// unknown top-level key: the catalog loads exactly the declared kinds on
// well-formed refs, and each loaded ref answers only for its own kind.
func TestReaderFreeTemplateCatalogIsClosed(t *testing.T) {
	kinds := append(ReaderFreeKinds(), "undeclared")
	for _, kind := range kinds {
		for _, ref := range []string{"group/template", `" padded"`, `""`} {
			got, err := parseReaderFreeTemplates(fmt.Appendf(nil, "templates:\n  %s: %s\n", ref, kind))
			valid := kind != "undeclared" && ref == "group/template"
			if valid != (err == nil) {
				t.Fatalf("kind %q ref %q: err = %v", kind, ref, err)
			}
			if valid && got[ref] != kind {
				t.Fatalf("kind %q ref %q: loaded %q", kind, ref, got[ref])
			}
		}
	}
	if _, err := parseReaderFreeTemplates([]byte("templates: {}\nextra: true\n")); err == nil {
		t.Fatal("unknown key accepted")
	}
}

// The shipped catalog loads, and each declared ref belongs to exactly one kind.
func TestShippedReaderFreeTemplatesPartitionByKind(t *testing.T) {
	if err := ReaderFreeTemplatesErr(); err != nil {
		t.Fatal(err)
	}
	checks := map[ReaderFreeKind]func(string) bool{
		ReaderFreeUtility:            IsZeroToolUtilityTemplate,
		ReaderFreeStructuralGuidance: IsStructuralGuidanceFragment,
		ReaderFreeStructuralInject:   IsStructuralInjectFragment,
	}
	for _, kind := range ReaderFreeKinds() {
		for _, ref := range ReaderFreeTemplates(kind) {
			for other, is := range checks {
				if is(ref) != (other == kind) {
					t.Fatalf("%q declared %q: %s check = %v", ref, kind, other, is(ref))
				}
			}
		}
	}
}
