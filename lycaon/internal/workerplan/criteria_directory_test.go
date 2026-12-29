package workerplan_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCloseoutUsesTheDeliveredRoundsFolder(t *testing.T) {
	env := newPlanEnv(t)
	deps := env.deps()
	deps.GitDiff = workerplan.NewGitDiffAdapter(git.NewManager())
	svc, err := workerplan.New(deps)
	testutil.FailErr(t, "plan service", err)
	w := env.worker(t, workerrecords.WorkerSpec{Name: "writer", Criteria: []string{"file:modified:work.txt"}})
	env.startRound(t, w.ID, "job")
	env.settleRound(t, "job")
	project, private := t.TempDir(), t.TempDir()
	write := func(dir, body string) {
		testutil.FailErr(t, "write work", os.WriteFile(filepath.Join(dir, "work.txt"), []byte(body), 0o600))
	}
	for _, dir := range []string{project, private} {
		write(dir, "before")
		gittest.InitCommit(t, dir, "baseline")
	}
	task := &api.WorkerTask{ID: "job", Status: api.WorkerStatusComplete, WorkspacePath: project, WorkspaceRoot: private, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}
	env.jobs[task.ID] = task
	for _, edit := range []struct {
		name, person, worker string
		want                 bool
	}{
		{"only person", "changed", "before", false},
		{"only worker", "before", "changed", true},
	} {
		t.Run(edit.name, func(t *testing.T) {
			write(project, edit.person)
			write(private, edit.worker)
			verdict, err := svc.CheckSessionCloseout(t.Context(), env.coord.SessionID)
			testutil.FailErr(t, "closeout", err)
			if verdict.OK != edit.want {
				t.Fatalf("verdict %+v, want OK %t", verdict, edit.want)
			}
		})
	}

	task.WorkspaceRoot = ""
	if _, err := svc.CheckSessionCloseout(t.Context(), env.coord.SessionID); err == nil {
		t.Fatal("the worker folder was released, yet the file criterion got an answer")
	}
	task.Result = &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"work.txt"}}}
	verdict, err := svc.CheckSessionCloseout(t.Context(), env.coord.SessionID)
	testutil.FailErr(t, "use the recorded change after release", err)
	if !verdict.OK {
		t.Fatalf("report was ignored: %+v", verdict)
	}
	offline := errors.New("round unavailable")
	deps.Jobs = unreadJob{offline}
	svc, err = workerplan.New(deps)
	testutil.FailErr(t, "plan with unreadable job", err)
	if _, err := svc.CheckSessionCloseout(t.Context(), env.coord.SessionID); !errors.Is(err, offline) {
		t.Fatalf("closeout error = %v, want the job read error", err)
	}
}

type unreadJob struct{ err error }

func (u unreadJob) ReadTask(context.Context, string) (*api.WorkerTask, bool, error) {
	return nil, false, u.err
}

func TestFileCriteriaNeedTheRoundsOwnEvidence(t *testing.T) {
	env := newPlanEnv(t)
	deps := env.deps()
	deps.GitDiff = workerplan.NewGitDiffAdapter(git.NewManager())
	svc, err := workerplan.New(deps)
	testutil.FailErr(t, "plan service", err)
	folder := t.TempDir()
	in := workerplan.DeliveryInput{Worker: workerrecords.Worker{Criteria: []string{"file:modified:work.txt"}}, ProjectDir: folder}
	out, err := svc.EvaluateCriteria(t.Context(), in)
	testutil.FailErr(t, "folder outside Git", err)
	if len(out) != 1 || out[0].Detail != "file_unmodified" || out[0].Passed {
		t.Fatalf("without a report: %+v", out)
	}
	in.ProjectDir = filepath.Join(folder, "missing")
	if _, err := svc.EvaluateCriteria(t.Context(), in); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing worker folder error = %v", err)
	}
	read := &api.TaskScope{Mode: api.TaskScopeModeRead}
	for _, job := range []api.WorkerTask{{Scope: read, ReviewOf: "reviewed"}, {Scope: read, WorkspaceBaselinePath: "old"}, {Scope: read, WorkspaceOverlayPath: "sealed"}, {Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}, {}} {
		job.WorkspacePath = folder
		in.ProjectDir = workerplan.CriteriaDirectory(&job)
		if _, err := svc.EvaluateCriteria(t.Context(), in); err == nil {
			t.Fatalf("credited a project reading for %+v", job)
		}
	}
}
