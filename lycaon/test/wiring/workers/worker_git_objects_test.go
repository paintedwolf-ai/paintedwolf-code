package workers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerGitObjectSourceFile(t *testing.T) {
	f := newWorkerFlow(t, "worker-object-sources")
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	f.seed("a.go", "package a\n")
	gittest.InitCommit(t, f.dir, "initial")
	const rel = ".git/objects/info/alternates"
	const marker = "# local folder check"
	change := writes(rel, marker+"\n")
	read := reads(rel)
	f.scripts.Push("implementer", change, read, delivers("complete", "Checked the project metadata."))
	task := api.WorkerTask{
		ParentSessionID: f.sess.ID, Prompt: "Change a.go.", Brief: "Change a.go.", AgentType: "implementer",
		Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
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
	messages, err := f.h.Sessions.Manager.Runner.Transcript.GetMessages(f.ctx, job.ChildSessionID)
	testutil.FailErr(t, "read worker transcript", err)
	var changeSeen, readSeen bool
	for _, msg := range messages {
		r := msg.ToolResult
		if r == nil || (r.ToolCallID != change.ID && r.ToolCallID != read.ID) {
			continue
		}
		out := f.h.SettledCommandOutcome(t, job.ChildSessionID, r.Content)
		if r.ToolCallID == change.ID {
			changeSeen = true
			if out.State != "rejected" || out.StopCode != policycode.GitInternalsWriteDenied.String() {
				t.Fatalf("worker write = %+v", out)
			}
		} else {
			readSeen = true
			if out.State != "completed" || out.Status != 0 || strings.TrimSpace(out.Stdout) == marker || !filepath.IsAbs(strings.TrimSpace(out.Stdout)) {
				t.Fatalf("worker metadata read = %+v", out)
			}
		}
	}
	if _, err := os.Lstat(filepath.Join(f.dir, rel)); !os.IsNotExist(err) {
		t.Fatalf("project metadata changed or unavailable: %v", err)
	}
	if !changeSeen || !readSeen {
		t.Fatal("worker commands did not both settle")
	}
}
