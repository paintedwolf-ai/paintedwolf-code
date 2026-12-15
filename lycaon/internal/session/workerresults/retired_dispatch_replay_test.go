package workerresults

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// A row a published build wrote under a since-retired tool keeps the classes
// its retired declaration names: a replayed dispatch row still opens its
// round's card, while no current class member list offers the retired name.
func TestRetiredToolRowsReplayThroughDeclaredClasses(t *testing.T) {
	cfg, err := nativemanifest.Load()
	if err != nil {
		t.Fatalf("load native tool manifest: %v", err)
	}
	if len(cfg.RetiredToolClasses) == 0 {
		t.Fatal("no retired tool classes declared")
	}
	for tool, classes := range cfg.RetiredToolClasses {
		if _, retired := toolcontract.Retired(tool); !retired {
			t.Errorf("%s: declared retired classes but the retirement catalog does not refuse it", tool)
		}
		row := &api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{
			Tool: tool, ToolCallID: "call-v1", Dispatch: &api.WorkerDispatch{WorkerID: "job-v1", LegID: "leg-1"},
		}}
		if got, want := isRoundDispatchRow(row), slices.Contains(classes, "starts_worker_round"); got != want {
			t.Errorf("%s: replayed dispatch row opens a round = %v, declared %v", tool, got, want)
		}
		if slices.Contains(toolcontract.ClassMembers(toolcontract.ClassStartsWorkerRound), tool) {
			t.Errorf("%s: retired tool listed among current class members", tool)
		}
	}
}
