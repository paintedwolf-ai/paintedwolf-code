package workerruntime

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/branchretention"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Feed the real inventory and sweep two recorded owners of one folder. The
// eviction boundary records which folders qualify without releasing a mount.
func TestRetentionRequiresEveryRoundInTheFolderToBeSealed(t *testing.T) {
	f := newEngineFixture(t)
	first := f.claimMountedRound()
	ctx := t.Context()
	second, err := f.engine.Queue.Enqueue(ctx, api.WorkerTask{
		ProjectID: first.ProjectID, ParentSessionID: first.ParentSessionID,
		AgentType: "implementer", Prompt: "Continue", Brief: "Continue",
	})
	testutil.FailErr(t, "enqueue next job", err)
	_, err = f.database.ExecContext(ctx, `UPDATE worker_jobs SET status = 'running',
		workspace_relpath = (SELECT workspace_relpath FROM worker_jobs WHERE id = ?) WHERE id = ?`, first.ID, second)
	testutil.FailErr(t, "bind next job to same folder", err)
	seal := func(id string) {
		t.Helper()
		_, err := f.database.ExecContext(ctx, `INSERT INTO worker_baselines(id, job_id, created_at)
			SELECT id, id, created_at FROM worker_jobs WHERE id = ?`, id)
		testutil.FailErr(t, "record overlay", err)
		_, err = f.database.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete',
			merge_status = 'pending', workspace_overlay_id = id WHERE id = ?`, id)
		testutil.FailErr(t, "seal job", err)
	}
	deps := f.engine.BranchRetentionDeps()
	deps.Now = func() time.Time { return time.Now().AddDate(0, 0, 1) }
	check := func(want bool) {
		t.Helper()
		jobs, err := deps.Jobs(ctx)
		testutil.FailErr(t, "read folder owners", err)
		state, ok := jobs[enginepaths.BranchNameOf(first.WorkspaceRoot)]
		if !ok || len(jobs) != 1 || state.Sealed != want {
			t.Errorf("folder state = %+v, want one folder sealed=%t", jobs, want)
		}
		count := 0
		deps.Evict = func(_ context.Context, root string) error {
			if root != first.WorkspaceRoot {
				t.Errorf("sweep selected %s instead of %s", root, first.WorkspaceRoot)
			}
			count++
			return nil
		}
		_, err = branchretention.ReclaimSealed(ctx, deps)
		testutil.FailErr(t, "sweep recorded folders", err)
		if count > 1 || (count == 1) != want {
			t.Errorf("sweep selected %d folders, want eviction=%t", count, want)
		}
	}
	seal(second)
	check(false)
	seal(first.ID)
	check(true)
}
