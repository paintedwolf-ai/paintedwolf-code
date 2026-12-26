package worker

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestFileCriteriaUseTheWorkersDirectory(t *testing.T) {
	project, private := t.TempDir(), t.TempDir()
	write := func(dir, file, body string) {
		t.Helper()
		testutil.FailErr(t, "write "+file, os.WriteFile(filepath.Join(dir, file), []byte(body), 0o600))
	}
	for _, dir := range []string{project, private} {
		write(dir, "mine.txt", "base")
		write(dir, "theirs.txt", "base")
		gittest.InitCommit(t, dir, "baseline")
	}
	write(project, "theirs.txt", "the person")
	write(private, "mine.txt", "the worker")
	q := newTestQueue(t, 1, testdbseed.DefaultProjectID)
	deps := plantest.Deps(workerrecords.New(q.db))
	deps.GitDiff = workerplan.NewGitDiffAdapter(git.NewManager())
	plan := plantest.New(t, deps)
	for _, test := range []struct {
		name, root, review string
		mode               api.TaskScopeMode
		mine, theirs       bool
	}{
		{"review", private, "subject", api.TaskScopeModeRead, true, false},
		{"write", private, "", api.TaskScopeModeWrite, true, false},
		{"project", "", "", api.TaskScopeModeRead, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			job := &api.WorkerTask{ID: "job", WorkspacePath: project, WorkspaceRoot: test.root, ReviewOf: test.review, Scope: &api.TaskScope{Mode: test.mode}}
			q.SetRoundDeliveryHooks(func(ctx context.Context, _ *api.WorkerTask, dir string, _ bool, _ string, paths []string, _ *api.WorkerChangeReport) string {
				results, err := plan.EvaluateCriteria(ctx, workerplan.DeliveryInput{Worker: workerrecords.Worker{Criteria: []string{"file:modified:mine.txt", "file:modified:theirs.txt"}}, ProjectDir: dir, ModifiedPaths: paths})
				testutil.FailErr(t, "judge both files", err)
				if len(results) != 2 || results[0].Passed != test.mine || results[1].Passed != test.theirs {
					t.Errorf("directory %q, changes %v, outcomes %+v, want mine %t and theirs %t", dir, paths, results, test.mine, test.theirs)
				}
				return workerrecords.EncodeCriteriaOutcomes(results)
			}, nil)
			if q.evaluateRoundCriteria(t.Context(), job, true, "done", nil) == "" {
				t.Fatal("delivery did not evaluate either file")
			}
		})
	}
}
