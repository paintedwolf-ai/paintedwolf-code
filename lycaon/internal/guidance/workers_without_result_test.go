package guidance_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/pkg/api"
)

// The note before a wait speaks of workers that began and have not reported, as
// the results and the workers' own messages record it, whatever card follows.
func TestWorkersWithoutResultReadsWhatTheRowsRecorded(t *testing.T) {
	started := func(waiting bool) api.Message {
		return api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "command", WorkerStarts: []api.WorkerDispatch{{WorkerID: "one", Waiting: waiting}}}}
	}
	ended := api.Message{Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Visibility: api.MessageVisibilityInternal, WorkerSummary: &api.WorkerSummaryMeta{WorkerID: "one"}}
	card := api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Dispatch: &api.WorkerDispatch{WorkerID: "one"}}}
	for name, tc := range map[string]struct {
		history []api.Message
		want    bool
	}{
		"none":               {nil, false},
		"began":              {[]api.Message{started(false)}, true},
		"waits for others":   {[]api.Message{started(true)}, false},
		"ended":              {[]api.Message{started(false), ended}, false},
		"card after its end": {[]api.Message{started(false), ended, card}, false},
	} {
		if got := guidance.WorkersWithoutResult(tc.history); got != tc.want {
			t.Errorf("%s: %t, want %t", name, got, tc.want)
		}
	}
}
