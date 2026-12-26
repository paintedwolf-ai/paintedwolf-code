package workers

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerReadsPrivateGitAcrossRounds(t *testing.T) {
	f := newWorkerFlow(t, "worker-private-git")
	const original = "package a\n"
	f.seed("a.go", original)
	gittest.InitCommit(t, f.dir, "initial")
	f.scripts.Push("implementer", writes("a.go", original+"var First = 1\n"), delivers("complete", "First change."))
	f.start("builder", "implementer", "Change a.go.", "a.go")
	f.drain()
	first := f.result("builder", 1)
	lane := f.lane("builder")

	f.scripts.Push("implementer",
		api.ToolCall{ID: "status", Name: "command", Args: map[string]any{"command": "git status --short"}},
		api.ToolCall{ID: "diff", Name: "command", Args: map[string]any{"command": "git diff -- a.go"}},
		delivers("complete", "Reviewed the changes."))
	f.run("instruct_worker", map[string]any{"worker": "builder", "instructions": "Inspect your changes."})
	f.drain()
	second := f.result("builder", 2)
	if first.JobID == second.JobID || f.lane("builder").PreparationRef != lane.PreparationRef {
		t.Fatal("expected different jobs in one worker folder")
	}
	f.wantPrimary("a.go", original)
	child := f.worker("builder").Worker.ChildSessionID
	messages, err := f.h.Sessions.Manager.Runner.Transcript.GetMessages(f.ctx, child)
	testutil.FailErr(t, "read worker transcript", err)
	for id, want := range map[string]string{"status": "M a.go", "diff": "+var First = 1"} {
		t.Run(id, func(t *testing.T) {
			for _, msg := range messages {
				r := msg.ToolResult
				if r == nil || r.ToolCallID != id {
					continue
				}
				out := f.h.SettledCommandOutcome(t, child, r.Content)
				if out.State != "completed" || out.Status != 0 || !strings.Contains(out.Stdout, want) {
					t.Fatalf("worker Git result = %+v", out)
				}
				return
			}
			t.Fatal("worker command has no result")
		})
	}
}
