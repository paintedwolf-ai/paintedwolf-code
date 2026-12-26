package workers

import (
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func pendingSource(t *testing.T, project string) (*workerFlow, workerrecords.Round) {
	t.Helper()
	f := newWorkerFlow(t, project)
	f.seed("source.txt", "original\n")
	f.scripts.Push("implementer", writes("source.txt", "pending\n"), delivers("complete", "Changed source."))
	f.start("producer", "implementer", "Change the source.", "source.txt")
	f.drain()
	first := f.result("producer", 1)
	f.account("Changed the source.")
	if first.JobID == first.ResultID || first.JobID == "" {
		t.Fatalf("expected distinct job and result handles, got %+v", first)
	}
	return f, first
}

func TestReadTaskUsesReviewOfForPendingChanges(t *testing.T) {
	f, first := pendingSource(t, "read-task")
	args := wiring.TaskToolArgs("code-reviewer", "Review source.txt.")
	args["name"] = "reader"
	args["scope"] = map[string]any{"mode": "read", "base_overlay_id": first.ResultID}
	_, _, err := f.h.Sessions.Manager.Coordinator.Guards.BeforeTool(f.ctx, f.sess, nil, "task", args)
	check := func(rej *toolrejection.ToolReject) {
		t.Helper()
		if rej == nil || rej.Code != policycode.ToolArgsInvalid || rej.Data["field"] != "scope.base_overlay_id" ||
			rej.Data["reason"] != "base_overlay_requires_write_scope" || rej.Data["read_worker_with_base"] != true {
			t.Errorf("read task with a base = %+v, want a write-scope rejection", rej)
		}
	}
	check(toolrejection.AsToolReject(err))
	check(f.refused("task", args, policycode.ToolArgsInvalid.String()))
	if n := f.workerCount(); n != 1 {
		t.Fatalf("refusal left %d workers, want only the producer", n)
	}

	args["scope"] = map[string]any{"mode": "read"}
	args["review_of"] = first.ResultID
	read := reads("source.txt")
	f.scripts.Push("code-reviewer", read, delivers("complete", "Reviewed source."))
	f.run("task", args)
	f.drain()
	f.wantPrimary("source.txt", "original\n")
	child := f.worker("reader").Worker.ChildSessionID
	messages, err := f.h.Sessions.Manager.Runner.Transcript.GetMessages(f.ctx, child)
	testutil.FailErr(t, "read reviewer transcript", err)
	for _, msg := range messages {
		if result := msg.ToolResult; result != nil && result.ToolCallID == read.ID {
			out := f.h.SettledCommandOutcome(t, child, result.Content)
			if out.Status != 0 || out.Stdout != "pending\n" {
				t.Fatalf("review read %+v, want the pending text", out)
			}
			return
		}
	}
	t.Fatal("reviewer did not read the file")
}

func TestTaskStacksOnTheNamedResult(t *testing.T) {
	f, first := pendingSource(t, "stacked-task")
	stack := func(name, handle string) (map[string]any, error) {
		args := wiring.TaskToolArgs("implementer", "Copy the source.", "copy.txt")
		args["name"] = name
		args["scope"].(map[string]any)["base_overlay_id"] = handle
		_, blocked, err := f.h.Sessions.Manager.Coordinator.Guards.BeforeTool(f.ctx, f.sess, nil, "task", args)
		if blocked && err == nil {
			t.Fatalf("base %q blocked without a rejection", handle)
		}
		return args, err
	}
	_, err := stack("consumer", first.JobID)
	if rej := toolrejection.AsToolReject(err); rej == nil || rej.Code != policycode.ResultHandleUnknown {
		t.Errorf("job used as result: got %v, want unknown result", err)
	}
	args, err := stack("consumer", first.ResultID)
	testutil.FailErr(t, "admit consumer on pending result", err)

	// A base can land between the guard and execution of another call.
	stale, err := stack("late", first.ResultID)
	testutil.FailErr(t, "admit before landing", err)

	copySource := api.ToolCall{ID: uuid.NewString(), Name: "command", Args: map[string]any{"command": "cat source.txt > copy.txt"}}
	f.scripts.Push("implementer", copySource, delivers("complete", "Copied source."))
	f.run("task", args)
	f.drain()
	f.wantState("consumer", workerstate.Delivered, workerstate.ReasonUnaccounted)
	second := f.result("consumer", 1)
	f.wantPrimary("source.txt", "original\n")
	f.run("promote_overlay", map[string]any{"overlay_id": first.ResultID})
	rej := f.refused("task", stale, policycode.OverlayBaseNotPending.String())
	if rej.Data["base_overlay_id"] != first.ResultID || f.workerCount() != 2 {
		t.Fatalf("late task rejection = %+v, workers = %d", rej, f.workerCount())
	}
	f.run("promote_overlay", map[string]any{"overlay_id": second.ResultID})
	f.wantPrimary("copy.txt", "pending\n")
}
