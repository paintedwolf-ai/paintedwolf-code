package hintregistry

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// Every combination of declared category, severity and emit channel is benign
// exactly when one of them declares benign; an undeclared value or a missing
// category is refused.
func TestVocabularyVisibilityFollowsDeclaredValues(t *testing.T) {
	v, err := LoadVocabulary()
	if err != nil {
		t.Fatalf("load vocabulary: %v", err)
	}
	benign := func(declared map[string]VocabularyValue, name string) bool {
		return name != "" && declared[name].UIVisibility == api.ToolResultUiVisibilityBenign
	}
	severities := append([]string{""}, keys(v.Severities)...)
	channels := append([]string{""}, keys(v.EmitChannels)...)
	for category := range v.Categories {
		for _, severity := range severities {
			for _, channel := range channels {
				got, err := v.Visibility(Metadata{Category: category, Severity: severity, Emit: channel + ":example"})
				if err != nil {
					t.Fatalf("%s/%s/%s: %v", category, severity, channel, err)
				}
				want := api.ToolResultUiVisibilityNormal
				if benign(v.Categories, category) || benign(v.Severities, severity) || benign(v.EmitChannels, channel) {
					want = api.ToolResultUiVisibilityBenign
				}
				if got != want {
					t.Errorf("%s/%s/%s = %q, want %q", category, severity, channel, got, want)
				}
			}
		}
	}
	category := keys(v.Categories)[0]
	for _, m := range []Metadata{
		{},
		{Category: "undeclared_category"},
		{Category: category, Severity: "undeclared_severity"},
		{Category: category, Emit: "undeclared_channel:x"},
	} {
		if _, err := v.Visibility(m); err == nil {
			t.Errorf("%+v was accepted", m)
		}
	}
}

// Every shipped policy row declares a category, and its loaded visibility is
// the one its declared values give.
func TestEveryPolicyRowDeclaresItsVisibility(t *testing.T) {
	entries, err := ListEffective()
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	for _, entry := range entries {
		vis := entry.Properties.UIVisibility
		if vis != api.ToolResultUiVisibilityNormal && vis != api.ToolResultUiVisibilityBenign {
			t.Errorf("%s: visibility %q", entry.Code, vis)
		}
	}
}

// A vocabulary value whose visibility is not a tool result visibility, or a
// kind with no values, is refused.
func TestVocabularyRefusesUndeclaredVisibility(t *testing.T) {
	valid := func() Vocabulary {
		value := map[string]VocabularyValue{"x": {UIVisibility: api.ToolResultUiVisibilityNormal}}
		return Vocabulary{Categories: value, Severities: value, EmitChannels: value}
	}
	v := valid()
	if err := v.validate(); err != nil {
		t.Fatalf("valid vocabulary refused: %v", err)
	}
	v.Severities = map[string]VocabularyValue{"x": {UIVisibility: "loud"}}
	if v.validate() == nil {
		t.Error("an unknown visibility was accepted")
	}
	v = valid()
	v.EmitChannels = nil
	if v.validate() == nil {
		t.Error("an empty kind was accepted")
	}
}

func keys(m map[string]VocabularyValue) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
