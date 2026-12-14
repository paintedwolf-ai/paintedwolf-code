package prompts

import (
	"testing"

	"github.com/lycaon/lycaon/internal/toolpresentation"
)

func TestRequestableCapabilitiesCoversEveryDeclaredRole(t *testing.T) {
	for _, role := range toolpresentation.AllRoles() {
		rows := []RequestableToolView{{Name: "synthetic_tool", Role: role}}
		labels := RequestableCapabilities(rows)
		if len(labels) != 1 {
			t.Errorf("RequestableCapabilities(role=%q) = %v, want 1 label", role, labels)
		}
	}
}
