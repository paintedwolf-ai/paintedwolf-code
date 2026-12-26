package workers

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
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
	meta, err := workspace.LoadJobMeta(enginepaths.MetaDirForBranchRoot(lane.PreparationRef))
	testutil.FailErr(t, "read folder identity", err)
	for name, id := range map[string]string{"first job": first.JobID, "second job": second.JobID, "view": meta.ViewID} {
		t.Run(name, func(t *testing.T) {
			_, finish, managed, err := privategit.PrepareViewGitOperation(f.ctx, lane.PreparationRef, id)
			if finish != nil {
				testutil.FailErr(t, "finish", finish())
			}
			if err != nil || !managed {
				t.Fatalf("private Git managed=%v err=%v", managed, err)
			}
		})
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
	job, ok, err := q.ReadTask(f.ctx, id)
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
				if out.State != "completed" || out.Status != 0 || !strings.Contains(out.Stdout, want) {
					t.Fatalf("worker Git result = %+v; transcript %s", out, r.Content)
				}
				return
			}
			t.Fatal("worker command has no result")
		})
	}
}
