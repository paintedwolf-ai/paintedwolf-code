package releasecontract

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestAgentVocabularyRequiresStableSignaturesAndRetirementSuccessors(t *testing.T) {
	for _, tc := range []struct {
		name, oldType, newType, want string
		removed, retired, missing    bool
	}{
		{name: "unchanged", oldType: "bool", newType: "bool"},
		{name: "type change", oldType: "bool", newType: "string", want: "signature"},
		{name: "undeclared removal", oldType: "bool", removed: true, want: "without a named successor"},
		{name: "named retirement", oldType: "bool", removed: true, retired: true},
		{name: "missing successor", oldType: "bool", removed: true, retired: true, missing: true, want: "unavailable successor"},
		{name: "reused name", oldType: "bool", newType: "bool", retired: true, want: "was reused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := map[string]factSignature{"old": {Name: "old", Type: tc.oldType}}
			after := map[string]factSignature{"new": {Name: "new", Type: "bool"}}
			if !tc.removed {
				after["old"] = factSignature{Name: "old", Type: tc.newType}
			}
			retired := map[string]retirementSuccessors{}
			if tc.retired {
				retired["old"] = retirementSuccessors{Names: []string{"new"}}
			}
			if tc.missing {
				delete(after, "new")
			}
			err := checkVocabulary("host fact", before, after, retired, keepsReleasedFact, nil)
			if tc.want == "" {
				testutil.FailErr(t, "check fact lineage", err)
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("lineage=%v, want %s", err, tc.want)
			}
		})
	}
	if err := checkVocabulary("rejection code", map[string]codeSignature{}, map[string]codeSignature{}, map[string]retirementSuccessors{"OLD": {}}, sameSignature, nil); err == nil {
		t.Fatal("retirement without successor passed")
	}
}

func TestReleasedCodeKeepsItsChannelNotItsSource(t *testing.T) {
	released := map[string]codeSignature{"EXAMPLE": {Category: "gate", Emit: "guard:first"}}
	for name, tc := range map[string]struct {
		current codeSignature
		keeps   bool
	}{
		"another source":   {codeSignature{Category: "gate", Emit: "guard:second"}, true},
		"another channel":  {codeSignature{Category: "gate", Emit: "rule:first"}, false},
		"another category": {codeSignature{Category: "other", Emit: "guard:first"}, false},
		"another severity": {codeSignature{Category: "gate", Severity: "high", Emit: "guard:first"}, false},
	} {
		err := checkVocabulary("rejection code", released, map[string]codeSignature{"EXAMPLE": tc.current}, nil, keepsReleasedCode, nil)
		if (err == nil) != tc.keeps {
			t.Errorf("%s: %v, want kept=%t", name, err, tc.keeps)
		}
	}
}

func TestReleasedFactKeepsItsTypeAndMeaning(t *testing.T) {
	released := map[string]factSignature{
		"described":   {Name: "described", Type: "bool", Observation: "released"},
		"retyped":     {Name: "retyped", Type: "bool"},
		"reworded":    {Name: "reworded", Type: "bool", Observation: "released"},
		"undescribed": {Name: "undescribed", Type: "bool"},
	}
	current := map[string]factSignature{
		"described":   released["described"],
		"retyped":     {Name: "retyped", Type: "string", Observation: "added"},
		"reworded":    {Name: "reworded", Type: "bool", Observation: "changed"},
		"undescribed": {Name: "undescribed", Type: "bool", Observation: "added"},
	}
	err := checkVocabulary("host fact", released, current, nil, keepsReleasedFact, nil)
	if err == nil {
		t.Fatal("changed facts passed")
	}
	for name, changed := range map[string]bool{"described": false, "retyped": true, "reworded": true, "undescribed": false} {
		if named := strings.Contains(err.Error(), "host fact "+name+" "); named != changed {
			t.Errorf("fact %s named=%t, want %t: %v", name, named, changed, err)
		}
	}
}

func TestAgentVocabularyReadsStructuredDeclarations(t *testing.T) {
	tree := treeRelease{capabilityPath: []byte("host_facts:\n - name: observed\n   type: bool\n   observation: host\n"), "schemas/guidance_registry.json": []byte(`{"hint_codes":{"EXAMPLE":{"category":"gate","emit":"reject","severity":"error","summary":"display copy"}}}`)}
	facts, err := factVocabulary(tree)
	testutil.FailErr(t, "read facts", err)
	if facts["observed"].Observation != "host" || facts["observed"].Type != "bool" {
		t.Fatalf("signature=%+v", facts)
	}
	codes, err := codeVocabulary(tree)
	testutil.FailErr(t, "read codes", err)
	if codes["EXAMPLE"].Category != "gate" || codes["EXAMPLE"].Emit != "reject" {
		t.Fatalf("missing structured rejection code signature: %+v", codes["EXAMPLE"])
	}
	tree[capabilityPath] = append(tree[capabilityPath], []byte(" - name: observed\n   type: string\n")...)
	if _, err := factVocabulary(tree); err == nil {
		t.Fatal("duplicate fact passed")
	}
	tree["schemas/guidance_registry.json"] = []byte("invalid")
	if _, err := codeVocabulary(tree); err == nil {
		t.Fatal("malformed registry passed")
	}
	delete(tree, capabilityPath)
	if _, err := factVocabulary(tree); err == nil {
		t.Fatal("missing capability document passed")
	}
}

func TestRetirementCatalogIsClosedAndVersioned(t *testing.T) {
	for _, raw := range []string{
		`{}`, `{"format_version":2,"facts":{},"rejection_codes":{}}`,
		`{"format_version":2,"facts":{},"rejection_codes":{},"extra":true}`,
		`{"format_version":2,"vocabularies":{"host_facts":{},"tools":{},"workflow_terms":{},"anchors":{},"themes":{},"theme_keys":{},"virtual_roots":{}}} {}`,
		`{"format_version":2,"vocabularies":{"host_facts":{},"rejection_codes":{},"tools":{},"workflow_terms":{},"anchors":{},"themes":{}}}`,
		`{"format_version":3,"vocabularies":{"host_facts":{},"rejection_codes":{},"tools":{},"workflow_terms":{},"anchors":{},"themes":{},"theme_keys":{},"virtual_roots":{}}}`,
	} {
		if _, err := parseRetirements([]byte(raw)); err == nil {
			t.Fatalf("invalid retirement catalog passed: %s", raw)
		}
	}
	_, err := parseRetirements([]byte(`{"format_version":2,"vocabularies":{"host_facts":{},"tools":{},"workflow_terms":{},"anchors":{},"themes":{},"theme_keys":{},"virtual_roots":{}}}`))
	testutil.FailErr(t, "parse closed retirement catalog", err)
	// The released catalog keeps the format it shipped with.
	before := treeRelease{"schemas/agent-public-retirements.json": []byte(`{"format_version":1,"vocabularies":{"host_facts":{"paintedwolf.forgotten":["paintedwolf.successor"]},"rejection_codes":{},"tools":{},"workflow_terms":{},"anchors":{},"themes":{}}}`)}
	after := treeRelease{"schemas/agent-public-retirements.json": []byte(`{"format_version":2,"vocabularies":{"host_facts":{},"tools":{},"workflow_terms":{},"anchors":{},"themes":{},"theme_keys":{},"virtual_roots":{}}}`)}
	if err := checkAgentVocabulary(t.Context(), before, after); err == nil || !strings.Contains(err.Error(), "released retirement") {
		t.Fatalf("retirement removal: %v", err)
	}
	if err := checkAgentVocabulary(t.Context(), before, before); err == nil || !strings.Contains(err.Error(), "must use format") {
		t.Fatalf("candidate kept the released format: %v", err)
	}
}

func TestHostFactRetiresIntoThePortableVocabulary(t *testing.T) {
	before := map[string]factSignature{"paintedwolf.gone": {Name: "paintedwolf.gone", Type: "int"}}
	retired := map[string]retirementSuccessors{"paintedwolf.gone": {Names: []string{"same_code_reject_run"}}}
	if err := checkVocabulary("host fact", before, map[string]factSignature{}, retired, keepsReleasedFact, oarcopy.IsPortableFact); err != nil {
		t.Fatalf("portable successor refused: %v", err)
	}
	if err := checkVocabulary("host fact", before, map[string]factSignature{}, retired, keepsReleasedFact, nil); err == nil {
		t.Fatal("successor outside the vocabulary was accepted")
	}
}

func TestCompatibilityOnlyHostFactsRequireReleasedSignatureAndDiagnosticOnly(t *testing.T) {
	before := map[string]factSignature{
		"paintedwolf.hunk_count": {Name: "paintedwolf.hunk_count", Type: "string"},
	}
	for _, tc := range []struct {
		name    string
		current map[string]factDeclaration
		want    string
	}{
		{
			name: "valid released diagnostic compatibility fact",
			current: map[string]factDeclaration{
				"paintedwolf.hunk_count": {
					Name:              "paintedwolf.hunk_count",
					Type:              "string",
					Diagnostic:        true,
					CompatibilityOnly: true,
				},
			},
		},
		{
			name: "newly invented compatibility marker rejected",
			current: map[string]factDeclaration{
				"paintedwolf.invented": {
					Name:              "paintedwolf.invented",
					Type:              "string",
					Diagnostic:        true,
					CompatibilityOnly: true,
				},
			},
			want: "without a released baseline signature",
		},
		{
			name: "incompatible signature rejected",
			current: map[string]factDeclaration{
				"paintedwolf.hunk_count": {
					Name:              "paintedwolf.hunk_count",
					Type:              "int",
					Diagnostic:        true,
					CompatibilityOnly: true,
				},
			},
			want: "signature differing from released baseline",
		},
		{
			name: "non-diagnostic marker rejected",
			current: map[string]factDeclaration{
				"paintedwolf.hunk_count": {
					Name:              "paintedwolf.hunk_count",
					Type:              "string",
					CompatibilityOnly: true,
				},
			},
			want: "without diagnostic-only classification",
		},
		{
			name: "review_detail binding rejected",
			current: map[string]factDeclaration{
				"paintedwolf.hunk_count": {
					Name:              "paintedwolf.hunk_count",
					Type:              "string",
					Diagnostic:        true,
					CompatibilityOnly: true,
					ReviewDetail:      "hunk_count",
				},
			},
			want: "without diagnostic-only classification",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkCompatibilityOnlyFacts(before, tc.current)
			if tc.want == "" {
				testutil.FailErr(t, "checkCompatibilityOnlyFacts", err)
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("checkCompatibilityOnlyFacts = %v, want %q", err, tc.want)
			}
		})
	}
}
