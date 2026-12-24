package pythoncatalog

import (
	"strings"
	"testing"
)

// Every declared substitute diagnoses its requested names while the image
// does not ship them, offers each alternative it ships, and steps aside once
// the manifest ships the name.
func TestDeclaredSubstitutesFollowTheManifest(t *testing.T) {
	for _, entry := range mustHelpText().guidance.Substitutes {
		var shipped ImageManifest
		managedUse := ""
		for _, offer := range entry.Alternatives {
			if offer.StdlibModule != "" {
				shipped.StdlibCapabilities = append(shipped.StdlibCapabilities, offer.StdlibModule)
				continue
			}
			shipped.Distributions = append(shipped.Distributions, DistributionRecord{Name: offer.Distribution, NormalizedName: offer.Distribution, Imports: []string{offer.Distribution}})
			managedUse += offer.ManagedRequestUse
		}
		for _, name := range entry.Requested {
			for _, managed := range []bool{false, true} {
				got := DiagnoseImport(shipped, name, managed)
				if got.Kind != DiagnosticMissingDistribution || len(got.Available) != len(entry.Alternatives) || !strings.HasSuffix(got.Suggestion, entry.Note) {
					t.Fatalf("%s (managed %v): %+v", name, managed, got)
				}
				if managedUse != "" && strings.Contains(got.Format(), managedUse) != managed {
					t.Fatalf("%s (managed %v): %q", name, managed, got.Format())
				}
			}
			if got := DiagnoseImport(ImageManifest{}, name, false); len(got.Available) != 0 || got.Suggestion == "" {
				t.Fatalf("%s: an empty image offers %+v", name, got)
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
	const helpPages = "pages: {inventory: a, summary: a, no_match: a, packages: a, example: a}\n"
	pages := helpPages + "diagnostics: {format: a, alternatives: a"
	for _, name := range []string{
		"empty_name", "distribution_name", "import_alias", "import_casing", "missing", "omitted", "mutation",
		"script_unadvertised", "script_unreadable", "script_repeated", "script_invalid", "script_absent",
	} {
		pages += ", " + name + ": {message: a}"
	}
	pages += "}\n"
	if _, err := parseDistributionGuidance([]byte(pages)); err != nil {
		t.Fatalf("valid document refused: %v", err)
	}
	if _, err := parseDistributionGuidance([]byte("pages: {inventory: a}\n")); err == nil {
		t.Error("missing pages: accepted")
	}
	if _, err := parseDistributionGuidance([]byte(helpPages)); err == nil {
		t.Error("missing diagnostics: accepted")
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
		"no way out":           "substitutes: [{requested: [x]}]\n",
		"alternative unused":   "substitutes: [{requested: [x], alternatives: [{distribution: y}]}]\n",
		"two alternatives":     "substitutes: [{requested: [x], alternatives: [{distribution: y, stdlib_module: z, use: u}]}]\n",
		"repeated substitute":  "substitutes: [{requested: [x], note: s}, {requested: [x], note: s}]\n",
		"remark without text":  "summaries: {a: s}\nsummary_remarks: {a: {with: b}}\n",
	} {
		if _, err := parseDistributionGuidance([]byte(doc + pages)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
