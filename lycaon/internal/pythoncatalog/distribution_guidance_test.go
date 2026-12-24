package pythoncatalog

import (
	"strings"
	"testing"
)

// Every declared substitute diagnoses its requested names while the image
// does not ship them, lists only shipped imports, and steps aside once the
// manifest ships the name.
func TestDeclaredSubstitutesFollowTheManifest(t *testing.T) {
	guidance := mustHelpText().guidance
	for _, entry := range guidance.Substitutes {
		shipped := ImageManifest{}
		for _, name := range entry.AvailableImports {
			shipped.Distributions = append(shipped.Distributions, DistributionRecord{Name: name, NormalizedName: NormalizeDistributionName(name), Imports: []string{name}})
		}
		for _, name := range entry.Requested {
			for _, managed := range []bool{false, true} {
				got := DiagnoseImport(shipped, name, managed)
				want := len(entry.AvailableImports) + len(entry.AvailableStdlib)
				if got.Kind != DiagnosticMissingDistribution || len(got.Available) != want || !strings.HasPrefix(got.Suggestion, entry.Suggestion) {
					t.Fatalf("%s (managed %v): %+v", name, managed, got)
				}
				if managed != strings.HasSuffix(got.Suggestion, entry.ManagedRequestSuggestion) && entry.ManagedRequestSuggestion != "" {
					t.Fatalf("%s (managed %v): managed suggestion %q", name, managed, got.Suggestion)
				}
			}
			if got := DiagnoseImport(ImageManifest{}, name, false); len(got.Available) != len(entry.AvailableStdlib) {
				t.Fatalf("%s: unshipped imports listed as available: %+v", name, got.Available)
			}
			own := ImageManifest{Distributions: []DistributionRecord{{Name: name, NormalizedName: NormalizeDistributionName(name), Imports: []string{name}}}}
			if _, ok := diagnoseSubstitute(own, name, false); ok {
				t.Fatalf("%s is reported as a substitute while the manifest ships it", name)
			}
		}
	}
	if _, ok := diagnoseSubstitute(ImageManifest{}, "not-a-declared-substitute", false); ok {
		t.Fatal("an undeclared name diagnosed as a substitute")
	}
}

// A guidance document breaking any declared rule is refused at load.
func TestDistributionGuidanceRefusesInvalidDeclarations(t *testing.T) {
	const pages = "pages: {inventory: a, summary: a, no_match: a, packages: a, example: a}\n"
	if _, err := parseDistributionGuidance([]byte(pages)); err != nil {
		t.Fatalf("valid document refused: %v", err)
	}
	if _, err := parseDistributionGuidance([]byte("pages: {inventory: a}\n")); err == nil {
		t.Error("missing pages: accepted")
	}
	if _, err := parseDistributionGuidance([]byte(strings.Replace(pages, "summary: a", "summary: '{% if %}'", 1))); err == nil {
		t.Error("broken template: accepted")
	}
	for name, doc := range map[string]string{
		"unnamed highlight":    "highlights: [{title: A, distributions: [undeclared]}]\n",
		"unknown field":        "summaries: {}\nextra: 1\n",
		"unnormalized summary": "summaries: {Foo_Bar: x}\n",
		"empty guidance":       "guidance: {requests: {text: \"\"}}\n",
		"uppercase alias":      "import_aliases: {Foo: foo}\n",
		"remark without text":  "summaries: {a: s}\nsummary_remarks: {a: {with: b}}\n",
		"undeclared absence":   "substitutes: [{requested: [x], absence: gone, suggestion: s}]\n",
		"repeated substitute":  "substitutes: [{requested: [x], absence: omitted, suggestion: s}, {requested: [x], absence: omitted, suggestion: s}]\n",
	} {
		if _, err := parseDistributionGuidance([]byte(doc + pages)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
