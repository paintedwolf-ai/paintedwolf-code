package workertest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

// NewBranch reserves a branch inside the fixture's installation.
func NewBranch(t testing.TB, database db.Handle) string {
	t.Helper()
	branch, err := ReserveBranch(database)
	testutil.FailErr(t, "create worker branch", err)
	return branch
}

// ReserveBranch reserves a branch inside the installation's branch root.
func ReserveBranch(database db.Handle) (string, error) {
	root := enginepaths.WorkerBranchesRootUnder(db.DataDir(database))
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", err
	}
	return os.MkdirTemp(root, "fixture-") //nolint:usetesting // a branch lives inside the installation's branch root
}

// BindBranch captures and persists a branch through the production store.
func BindBranch(t testing.TB, database db.Handle, jobID, branch string) {
	t.Helper()
	testutil.FailErr(t, "bind worker branch", Bind(t.Context(), database, jobID, branch))
}

// Bind captures the branch's baseline and binds it to the job through the
// production store.
func Bind(ctx context.Context, database db.Handle, jobID, branch string) error {
	roots, err := workspace.LoadBranchRoots(branch)
	if err != nil {
		return fmt.Errorf("load branch topology: %w", err)
	}
	root := db.DataDir(database)
	baselines := workspacebaseline.New(database, sourceblob.New(filepath.Join(root, "source-content")), filepath.Join(root, "worker-baselines"))
	baseline, err := baselines.Capture(ctx, jobID, workspacebaseline.Branch(roots, branch))
	if err != nil {
		return fmt.Errorf("capture worker baseline: %w", err)
	}
	bound, err := worker.NewSQLStore(database).SetWorkerWorkspace(ctx, jobID, branch, baseline)
	if err != nil {
		return fmt.Errorf("bind worker branch: %w", err)
	}
	if !bound {
		return errors.New("worker branch was not bound")
	}
	return nil
}
