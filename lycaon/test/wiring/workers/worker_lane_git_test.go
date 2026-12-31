package workers

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestWorkerReadsPrivateGitAcrossRounds(t *testing.T) {
	f := newWorkerFlow(t, "worker-private-git")
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	const original = "package a\n"
	f.seed("a.go", original)
	gittest.InitCommit(t, f.dir, "initial")
	f.scripts.Push("implementer", writes("a.go", original+"var First = 1\n"),
		api.ToolCall{ID: "first", Name: "command", Args: map[string]any{"command": "git status --short"}},
		delivers("complete", "First change."))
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
	checkGitResults(t, f, child, map[string]string{"first": "M a.go", "status": "M a.go", "diff": "+var First = 1"})
}

func TestWorkerReadsPrivateGitWithoutRound(t *testing.T) {
	f := newWorkerFlow(t, "direct-private-git")
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	f.seed("a.go", "package a\n")
	gittest.InitCommit(t, f.dir, "initial")
	f.scripts.Push("implementer", writes("a.go", "package a\nvar First = 1\n"),
		api.ToolCall{ID: "status", Name: "command", Args: map[string]any{"command": "git status --short"}},
		delivers("complete", "First change."))
	task := api.WorkerTask{
		ParentSessionID: f.sess.ID, Prompt: "Change a.go.", Brief: "Change a.go.", AgentType: "implementer",
		Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"a.go"}},
	}
	testutil.FailErr(t, "worker defaults", worker.ApplyEnqueueDefaults(
		&task, project.ProjectScope{ProjectID: f.sess.ProjectID, WorkspacePath: f.dir}, worker.DefaultWorkersConfig(),
	))
	q := f.h.Workers.Queue
	id, err := q.Enqueue(f.ctx, task)
	testutil.FailErr(t, "enqueue", err)
	f.drain()
	job, ok, err := f.h.Workers.Tasks.ReadTask(f.ctx, id)
	testutil.FailErr(t, "read job", err)
	if !ok || job.ChildSessionID == "" {
		t.Fatal("direct job has no child session")
	}
	f.wantPrimary("a.go", "package a\n")
	checkGitResults(t, f, job.ChildSessionID, map[string]string{"status": "M a.go"})
}

func checkGitResults(t *testing.T, f *workerFlow, child string, expected map[string]string) {
	t.Helper()
	messages, err := f.h.Sessions.Manager.Runner.Transcript.GetMessages(f.ctx, child)
	testutil.FailErr(t, "read worker transcript", err)
	for id, want := range expected {
		t.Run(id, func(t *testing.T) {
			for _, msg := range messages {
				r := msg.ToolResult
				if r == nil || r.ToolCallID != id {
					continue
				}
				out := f.h.SettledCommandOutcome(t, child, r.Content)
				if out.State != "completed" || out.Status != 0 || !strings.Contains(out.Stdout, want) || (id == "restored" && out.Stdout != want) {
					t.Fatalf("worker Git result = %+v", out)
				}
				return
			}
			t.Fatal("worker command has no result")
		})
	}
}

func TestWorkerGitPreservesEditsAndResult(t *testing.T) {
	const (
		original = "package a\n"
		first    = original + "var First = 1\n"
		second   = original + "var Second = 2\n"
	)
	command := func(id, cmd string) api.ToolCall {
		return api.ToolCall{ID: id, Name: "command", Args: map[string]any{"command": cmd}}
	}
	restore := command("restore", "git restore -- a.go")
	restored := command("restored", "cat a.go")
	status := command("status", "git status --short")
	for _, tc := range []struct {
		name  string
		start api.ToolCall
		next  []api.ToolCall
		want  string
	}{
		{"edited again", writes("a.go", first), []api.ToolCall{writes("a.go", second), status}, second},
		{"edited after restore", writes("a.go", first), []api.ToolCall{restore, restored, writes("a.go", second), status}, second},
		{"recreated", command("remove", "rm a.go"), []api.ToolCall{writes("a.go", second), status}, second},
		{"same bytes after restore", writes("a.go", first), []api.ToolCall{restore, restored, writes("a.go", first)}, first},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWorkerFlow(t, "worker-git-edit")
			admissiontest.Enable(t)
			t.Setenv("LYCAON_SANDBOX", "on")
			f.seed("a.go", original)
			gittest.InitCommit(t, f.dir, "initial")
			f.scripts.Push("implementer", tc.start, delivers("complete", "First change."))
			f.start("builder", "implementer", "Change a.go.", "a.go")
			f.drain()
			round := f.result("builder", 1)
			if round.CheckpointID == "" {
				t.Fatal("first change was not captured")
			}
			f.scripts.Push("implementer", append(tc.next, command("contents", "cat a.go"), delivers("complete", "Revised a.go."))...)
			f.run("instruct_worker", map[string]any{"worker": "builder", "instructions": "Revise a.go."})
			f.drain()
			result := f.result("builder", 2)
			f.wantPrimary("a.go", original)
			expected := map[string]string{"contents": tc.want}
			for _, call := range tc.next {
				if call.ID == "restored" {
					expected[call.ID] = original
				} else if call.ID == "restore" || call.ID == "status" {
					expected[call.ID] = ""
				}
			}
			checkGitResults(t, f, f.worker("builder").Worker.ChildSessionID, expected)
			f.run("promote_overlay", map[string]any{"overlay_id": result.ResultID})
			f.wantPrimary("a.go", tc.want)
		})
	}
}

func TestWorkerGitAfterRestartAndInASealedReview(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	state := t.TempDir()
	wiring.CleanupBundledRuntime(t, filepath.Join(state, "config"))
	const name = "review-private-git"
	const original = "package a\n"
	const first = original + "var Version = 1\n"
	const second = original + "var Version = 2\n"
	var sessionID, subject string
	if !t.Run("publish first round", func(t *testing.T) {
		f := openWorkerFlow(t, state, name, "")
		sessionID = f.sess.ID
		f.seed("a.go", original)
		gittest.InitCommit(t, f.dir, "initial")
		f.scripts.Push("implementer", writes("a.go", first), delivers("complete", "First change."))
		f.start("builder", "implementer", "Change a.go.", "a.go")
		f.drain()
		subject = f.result("builder", 1).ResultID
	}) {
		return
	}
	f := openWorkerFlow(t, state, name, sessionID)
	diff := api.ToolCall{ID: "inspect", Name: "command", Args: map[string]any{"command": "git diff -- a.go"}}
	f.scripts.Push("code-reviewer", diff, delivers("complete", "Checked the first version."))
	f.run("task", map[string]any{
		"name": "reviewer", "agent_type": "code-reviewer", "review_of": subject,
		"scope": map[string]any{"mode": "read"},
		"brief": map[string]any{"goal": "Review a.go.", "done_when": []any{"The change is inspected."}},
	})
	f.scripts.Push("implementer", writes("a.go", second), diff, delivers("complete", "Updated the version."))
	f.run("instruct_worker", map[string]any{"worker": "builder", "instructions": "Revise a.go."})
	f.drain()
	checkGitResults(t, f, f.worker("reviewer").Worker.ChildSessionID, map[string]string{"inspect": "+var Version = 1"})
	checkGitResults(t, f, f.worker("builder").Worker.ChildSessionID, map[string]string{"inspect": "+var Version = 2"})
	f.wantPrimary("a.go", original)
	f.run("promote_overlay", map[string]any{"overlay_id": f.result("builder", 2).ResultID})
	f.wantPrimary("a.go", second)
}
