package workerplan_test

import (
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
			verdict, err := svc.CheckSessionCloseout(t.Context(), env.coord.SessionID, project)
			testutil.FailErr(t, "closeout", err)
			if verdict.OK != edit.want {
				t.Fatalf("verdict %+v, want OK %t", verdict, edit.want)
			}
		})
	}
}
