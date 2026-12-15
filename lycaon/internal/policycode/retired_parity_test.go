package policycode

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"gopkg.in/yaml.v3"
)

// Every shipped retired code must appear in the generated stock map with its
// exact declared UI visibility.
func TestGeneratedStockMatchesRetiredPolicyCatalog(t *testing.T) {
	raw, err := config.ReadEmbedded(config.RetiredPolicyCodes)
	testutil.FailErr(t, "config.ReadEmbedded failed", err)

	var doc struct {
		RetiredCodes map[string]struct {
			UIVisibility api.ToolResultUiVisibility `yaml:"ui_visibility"`
		} `yaml:"retired_codes"`
	}
	testutil.FailErr(t, "yaml.Unmarshal failed", yaml.Unmarshal(raw, &doc))
	if len(doc.RetiredCodes) == 0 {
		t.Fatal("retired policy catalog declared no retired codes")
	}

	declaredVisibilities := api.AllToolResultUiVisibilityValues()
	for id, entry := range doc.RetiredCodes {
		if !slices.Contains(declaredVisibilities, entry.UIVisibility) {
			t.Errorf("retired %s declares invalid ui_visibility %q", id, entry.UIVisibility)
			continue
		}
		got, ok := stock[id]
		if !ok {
			t.Errorf("retired %s missing from generated stock map", id)
			continue
		}
		if got.id != id || got.visibility != entry.UIVisibility {
			t.Errorf("generated stock[%q] = %+v, want {id:%q visibility:%q}", id, got, id, entry.UIVisibility)
		}
	}
}
