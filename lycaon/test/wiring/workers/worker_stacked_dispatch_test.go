package workers

import (
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native/command"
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
	if out := f.readOutcome(child, read.ID); out.Status != 0 || out.Stdout != "pending\n" {
		t.Fatalf("review read %+v, want the pending text", out)
	}
}

// readOutcome returns what one command call of a worker's chat settled with.
func (f *workerFlow) readOutcome(child, callID string) command.ProgramOutcome {
	f.t.Helper()
	messages, err := f.h.Sessions.Manager.Runner.Transcript.GetMessages(f.ctx, child)
	testutil.FailErr(f.t, "read worker transcript", err)
	for _, msg := range messages {
		if result := msg.ToolResult; result != nil && result.ToolCallID == callID {
			return f.h.SettledCommandOutcome(f.t, child, result.Content)
		}
	}
	f.t.Fatalf("worker chat %s has no result of call %s", child, callID)
	return command.ProgramOutcome{}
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
	f.wantState("consumer", api.WorkerStateDelivered, workerstate.ReasonUnaccounted)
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

// Each round keeps its own result, so a worker can start from one that its
// producer has since built on.
func TestTaskStacksOnTheRoundThatDeliveredTheResult(t *testing.T) {
	f, first := pendingSource(t, "stacked-earlier-round")
	f.scripts.Push("implementer", writes("source.txt", "corrected\n"), delivers("complete", "Corrected source."))
	f.run("instruct_worker", map[string]any{"worker": "producer", "instructions": "Correct the source."})
	f.drain()
	second := f.result("producer", 2)
	if first.ResultID == second.ResultID || first.JobID == second.JobID {
		t.Fatalf("rounds share a result: first %+v, second %+v", first, second)
	}
	for name, start := range map[string]struct {
		round workerrecords.Round
		want  string
	}{"earlier": {first, "pending\n"}, "newest": {second, "corrected\n"}} {
		args := wiring.TaskToolArgs("implementer", "Copy the source.", name+".txt")
		args["name"] = name
		args["scope"].(map[string]any)["base_overlay_id"] = start.round.ResultID
		_, blocked, err := f.h.Sessions.Manager.Coordinator.Guards.BeforeTool(f.ctx, f.sess, nil, "task", args)
		if err != nil || blocked {
			t.Fatalf("%s result refused: blocked %v, %v", name, blocked, err)
		}
		read := reads("source.txt")
		f.scripts.Push("implementer", read, delivers("complete", "Read source."))
		f.run("task", args)
		f.drain()
		child := f.worker(name).Worker.ChildSessionID
		if out := f.readOutcome(child, read.ID); out.Status != 0 || out.Stdout != start.want {
			t.Fatalf("worker on the %s result read %+v, want %q", name, out, start.want)
		}
	}
}

func TestWorkerRowStacksOnTheNamedResult(t *testing.T) {
	f, first := pendingSource(t, "stacked-row")
	wiring.AttachDefaultAmbient(t, f.h, f.ctx, f.sess.ID)
	testutil.FailErr(t, "orient coordinator", f.h.Workflows.Manager.Fanout.RecordBoardOrientReady(f.ctx, f.sess.ID, "stacked-row"))
	f.run("update_progress", f.h.ProgressUpdateArgs(t, f.ctx, f.sess.ID, "## Progress\n- [x] Changed the source.\n- [ ] Copy the source.\n"))
	insert := func(handle string) string {
		return `sqlite3 "$db/records.db" "INSERT INTO workers(name,agent_type,brief,scope) VALUES ('consumer','implementer','{\"goal\":\"Copy the source.\",\"done_when\":[\"copy.txt has the source.\"]}','{\"mode\":\"write\",\"paths\":[\"copy.txt\"],\"base_overlay_id\":\"` + handle + `\"}')"`
	}
	out := coordinatorReads(t, f.h, f.scripts, f.sess.ID, insert(first.JobID))
	if out.Refusal == nil || out.Refusal.Code != policycode.ResultHandleUnknown.String() || f.workerCount() != 1 {
		t.Fatalf("job used as a result: refusal %+v, workers %d", out.Refusal, f.workerCount())
	}

	f.scripts.Push("implementer", commandCall(uuid.NewString(), "cat source.txt > copy.txt"), delivers("complete", "Copied source."))
	out = coordinatorReads(t, f.h, f.scripts, f.sess.ID, insert(first.ResultID))
	if out.Status != 0 || out.Refusal != nil {
		t.Fatalf("start from selected result: %+v", out)
	}
	f.drain()
	second := f.result("consumer", 1)
	child, ok, err := f.h.Workers.Tasks.ReadTask(f.ctx, second.JobID)
	testutil.FailErr(t, "read consumer job", err)
	if !ok || child.EffectiveScope().BaseOverlayID != first.JobID {
		t.Fatalf("consumer did not record the selected job: %+v", child)
	}
	f.wantPrimary("source.txt", "original\n")
	f.run("promote_overlay", map[string]any{"overlay_id": first.ResultID})
	f.run("promote_overlay", map[string]any{"overlay_id": second.ResultID})
	f.wantPrimary("copy.txt", "pending\n")
}

func TestClosedWorkerAdviceStartsAWorker(t *testing.T) {
	for _, action := range []string{"pending", "promote_overlay", "reject_overlay", "shelve_overlay"} {
		t.Run(action, func(t *testing.T) {
			f, first := pendingSource(t, "closed-producer")
			if action != "pending" {
				change := map[string]any{"overlay_id": first.ResultID}
				if action != "promote_overlay" {
					change["reason"] = "Set this result aside."
				}
				f.run(action, change)
			}
			_, err := f.h.Workers.Records.Close(f.ctx, f.actor, workerrecords.Op{ID: "close"}, first.WorkerID, workerrecords.CloseWithdrawn)
			testutil.FailErr(t, "close producer", err)
			rej := f.refused("instruct_worker", map[string]any{"worker": "producer", "instructions": "Copy the source."}, policycode.InstructWorkerClosed.String())
			base, _ := rej.Data["overlay_id"].(string)
			wantBase := ""
			if action == "pending" {
				wantBase = first.ResultID
			}
			if base != wantBase {
				t.Fatalf("closed worker offered %q, want %q", base, wantBase)
			}

			args := wiring.TaskToolArgs("implementer", "Copy the source.", "copy.txt")
			args["name"] = "consumer"
			if base != "" {
				args["scope"].(map[string]any)["base_overlay_id"] = base
			}
			_, blocked, err := f.h.Sessions.Manager.Coordinator.Guards.BeforeTool(f.ctx, f.sess, nil, "task", args)
			if err != nil || blocked {
				t.Fatalf("replacement worker blocked %v, error %v", blocked, err)
			}
			f.scripts.Push("implementer", commandCall(uuid.NewString(), "cat source.txt > copy.txt"), delivers("complete", "Copied source."))
			f.run("task", args)
			f.drain()
			second := f.result("consumer", 1)
			if action == "pending" {
				f.run("promote_overlay", map[string]any{"overlay_id": first.ResultID})
			}
			f.run("promote_overlay", map[string]any{"overlay_id": second.ResultID})
			want := "original\n"
			if action == "pending" || action == "promote_overlay" {
				want = "pending\n"
			}
			f.wantPrimary("copy.txt", want)
		})
	}
}
