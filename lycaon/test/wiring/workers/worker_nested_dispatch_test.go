package workers

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestNestedDispatchProbe(t *testing.T) {
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"write", wiring.TaskToolArgs("implementer", "Fix the helper.", "helper.go")},
		{"read", map[string]any{"agent_type": "implementer", "brief": map[string]any{"goal": "Fix the helper.", "done_when": []any{"done"}}}},
		{"explorer", map[string]any{"agent_type": "path-explorer", "brief": map[string]any{"goal": "Map it.", "done_when": []any{"done"}}, "scope": map[string]any{"mode": "read"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWorkerFlow(t, "nested-"+tc.name)
			f.scripts.Push("implementer", api.ToolCall{ID: "nested-task", Name: "task", Args: tc.args}, delivers("complete", "Done."))
			f.start("parent", "implementer", "Fix the parser.", "parser.go")
			f.drain()
			child := f.worker("parent").Worker.ChildSessionID
			messages, err := f.h.Sessions.Manager.Runner.Transcript.GetMessages(f.ctx, child)
			testutil.FailErr(t, "transcript", err)
			for _, m := range messages {
				if r := m.ToolResult; r != nil && r.ToolCallID == "nested-task" {
					t.Logf("result outcome=%s codes=%v content=%q", r.Outcome, r.Codes, m.Content)
				}
			}
			t.Logf("workers=%d", f.workerCount())
			t.Fail()
		})
	}
}
