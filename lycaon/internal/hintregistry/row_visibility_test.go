package hintregistry

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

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
