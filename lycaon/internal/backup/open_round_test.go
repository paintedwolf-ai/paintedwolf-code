package backup_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/backup"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type newestWork string

const (
	workHeld    newestWork = "held"
	workOmitted newestWork = "omitted"
	workMissing newestWork = "reported missing"
)

// The checkpoint of a finished round does not hold what a later round on the
// same branch has written since. A tree may be left to it only when no round is
// open, or when the tree is known to be gone.
func TestBackupNeverSilentlyOmitsTheWorkOfAnOpenRound(t *testing.T) {
	t.Parallel()
	for _, place := range []struct {
		name          string
		otherVolume   bool
		lose          func(t *testing.T, folder, tree string)
		open, settled newestWork
	}{
		{name: "in the state folder", open: workHeld, settled: workOmitted},
		{name: "evicted from the state folder", lose: evictTree, open: workOmitted, settled: workOmitted},
		{name: "on another volume", otherVolume: true, open: workHeld, settled: workOmitted},
		{name: "evicted from another volume", otherVolume: true, lose: evictTree, open: workOmitted, settled: workOmitted},
		{name: "on an absent volume", otherVolume: true, lose: detachVolume, open: workMissing, settled: workOmitted},
	} {
		for _, status := range api.AllWorkerStatusValues() {
			t.Run(place.name+"/"+string(status), func(t *testing.T) {
				t.Parallel()
				fx := setupCheckpointBackupFixture(t)
				_, err := fx.database.ExecContext(t.Context(), `UPDATE worker_jobs SET status='complete' WHERE id='job-cp'`)
				testutil.FailErr(t, "finish the first round", err)
				_, err = fx.database.ExecContext(t.Context(),
					`INSERT INTO worker_jobs(id,project_id,agent_type,prompt,brief,workspace_relpath,status,created_at) VALUES('job-next',?,'implementer','work','work',?,?,'2026-01-02T00:00:00Z')`,
					testdbseed.DefaultProjectID, fx.branchRel, status)
				testutil.FailErr(t, "start the next round", err)

				folder := fx.root
				if place.otherVolume {
					folder = filepath.Join(t.TempDir(), enginepaths.WorkerPlacementDirName(1, fx.root))
				}
				tree := filepath.Join(folder, filepath.FromSlash(fx.branchRel))
				testutil.FailErr(t, "create branch tree", os.MkdirAll(tree, 0o700))
				testutil.FailErr(t, "write the next round's work", os.WriteFile(filepath.Join(tree, "newest.go"), []byte("package newest\n"), 0o600))
				if place.otherVolume {
					meta := workspace.JobMeta{SnapshotComplete: true, Roots: []workspace.JobMetaRoot{{ID: "primary", Label: "primary", Path: "/project", IsPrimary: true}}}
					testutil.FailErr(t, "write layout", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(tree), meta))
					registerPlacedBranch(t, fx.root, folder, strings.TrimPrefix(fx.branchRel, enginepaths.WorkerBranchesDirName+"/"))
				}
				if place.lose != nil {
					place.lose(t, folder, tree)
				}

				_, manifest, err := createArchive(t, t.Context(), backup.CreateOpts{
					ConfigDir: fx.root, DBPath: filepath.Join(fx.root, "store.db"), SQLDB: fx.database, AppVersion: "test", SchemaUserVersion: db.SchemaVersion,
				})
				got := workOmitted
				switch {
				case errors.Is(err, backup.ErrCaptureIncomplete):
					got = workMissing
				case err != nil:
					t.Fatalf("create backup: %v", err)
				case slices.ContainsFunc(manifest.Files, func(file backup.FileEntry) bool { return file.RelPath == fx.branchRel+"/newest.go" }):
					got = workHeld
				}
				want := place.open
				if status == api.WorkerStatusComplete {
					want = place.settled
				}
				if got != want {
					t.Fatalf("newest work was %s, want %s", got, want)
				}
			})
		}
	}
}

func evictTree(t *testing.T, _, tree string) {
	t.Helper()
	testutil.FailErr(t, "evict tree", os.RemoveAll(tree))
}

func detachVolume(t *testing.T, folder, _ string) {
	t.Helper()
	testutil.FailErr(t, "detach volume", os.Rename(folder, folder+"-away"))
}
