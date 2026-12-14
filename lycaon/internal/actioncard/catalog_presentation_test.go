package actioncard

import (
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpresentation"
)

func TestCatalogPresentationProperties(t *testing.T) {
	for _, name := range toolcontract.ContractNames() {
		if got, want := nounFor(name), toolpresentation.Noun(name); got != want {
			t.Errorf("nounFor(%q) = %q, want %q", name, got, want)
		}
		if got, want := isCommandTool(name), toolcontract.ProgramResultTool(name); got != want {
			t.Errorf("isCommandTool(%q) = %v, want %v", name, got, want)
		}
	}
	for _, name := range toolcontract.FamilyMembers(toolcontract.FamilyPage) {
		if toolpresentation.SessionStep(name) == "" {
			t.Errorf("page tool %q missing session_step", name)
		}
	}
	for _, name := range toolcontract.ToolsByOwner(toolcontract.OwnerTerminals) {
		if toolpresentation.SessionStep(name) == "" {
			t.Errorf("terminal tool %q missing session_step", name)
		}
	}
}
