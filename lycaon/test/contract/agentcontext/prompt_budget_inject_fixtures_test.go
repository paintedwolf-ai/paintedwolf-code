package contract

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/promptunit"
)

func TestPromptBudgetBoardOrientationMatchesHosts(t *testing.T) {
	t.Parallel()
	var sawCoordinator, sawWorker bool
	for _, spec := range PromptBudgetInjectMatrix {
		if spec.Template != "inject/board-orientation.md" {
			continue
		}
		for _, host := range spec.Hosts {
			switch host {
			case promptunit.HostCoordinator:
				sawCoordinator = true
				if !strings.Contains(spec.Fixture, "RenderBoardOrientationInject") {
					t.Errorf("coordinator board fixture %q should measure RenderBoardOrientationInject, got %q", spec.ID, spec.Fixture)
				}
			case promptunit.HostWorker:
				sawWorker = true
				if !strings.Contains(spec.Fixture, "RenderWorkerBoardInject") {
					t.Errorf("worker board fixture %q should measure RenderWorkerBoardInject, got %q", spec.ID, spec.Fixture)
				}
			}
		}
	}
	if !sawCoordinator {
		t.Error("PromptBudgetInjectMatrix missing coordinator host coverage for inject/board-orientation.md")
	}
	if !sawWorker {
		t.Error("PromptBudgetInjectMatrix missing worker host coverage for inject/board-orientation.md")
	}
}
