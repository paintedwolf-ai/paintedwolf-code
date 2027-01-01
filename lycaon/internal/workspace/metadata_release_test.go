package workspace

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

func TestWorkerMetadataSurvivesEveryInterruptedRemoval(t *testing.T) {
	ctx := t.Context()
	source := materializedSource(t)
	gittest.InitCommit(t, source, "initial")
	manager := newMaterializedManager(t, enginepaths.WorkerBranchesRootUnder(t.TempDir()), HostSelector(), nil)
	b, err := manager.CreateWorkerWorkspace(ctx, source, "writer")
	testutil.FailErr(t, "prepare worker", err)
	testutil.FailErr(t, "source snapshot", workspacebaseline.SaveBranchSourceSnapshot(b.Root, &workspacebaseline.SourceSnapshot{}))
	TouchBranchUse(manager.placement.stateRoot, b.Root)
	_, err = PublishBranchCheckpoint(ctx, manager.placement.stateRoot, b.Root)
	testutil.FailErr(t, "publish worker", err)
	dir := enginepaths.MetaDirForBranchRoot(b.Root)
	// Model a stop between creating a staging file and replacing its target.
	staged := "." + filepath.Base(jobMetaPath(dir)) + ".0123456789abcdef01234567.tmp"
	testutil.FailErr(t, "stage record", os.WriteFile(filepath.Join(dir, staged), []byte("{"), 0o600))
	actual, err := os.ReadDir(dir)
	testutil.FailErr(t, "inventory worker", err)
	order, err := metadataEntries(dir, disposeMetadata)
	testutil.FailErr(t, "classify files produced by the worker", err)
	if len(order) != len(actual) || len(order) < 2 || order[len(order)-1].Name() != filepath.Base(jobMetaPath(dir)) {
		t.Fatalf("metadata=%v removal order=%v", actual, order)
	}
	record, err := os.ReadFile(jobMetaPath(dir))
	testutil.FailErr(t, "read record", err)
	preparePreviouslyEvictedCopy(t, manager, b.Root)
	testutil.FailErr(t, "release full worker", manager.DestroyWorkerWorkspace(ctx, b))
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("full worker metadata remained: %v", err)
	}

	for stop := 0; stop <= len(order); stop++ {
		t.Run(fmt.Sprintf("after-%d", stop), func(t *testing.T) {
			branches := enginepaths.WorkerBranchesRootUnder(t.TempDir())
			root := enginepaths.JobBranchDir(branches, source, "writer")
			meta := enginepaths.MetaDirForBranchRoot(root)
			testutil.FailErr(t, "restore surviving directory", os.MkdirAll(meta, 0o700))
			for _, entry := range order[stop:] {
				path := filepath.Join(meta, entry.Name())
				if entry.IsDir() {
					testutil.FailErr(t, "restore directory", os.Mkdir(path, 0o700))
					testutil.FailErr(t, "restore data", os.WriteFile(filepath.Join(path, "child"), []byte("data"), 0o600))
				} else {
					data := []byte("data")
					if path == jobMetaPath(meta) {
						data = record
					}
					testutil.FailErr(t, "restore file", os.WriteFile(path, data, 0o600))
				}
			}
			fresh := NewManager(branches, HostSelector(), Filesystem{})
			_, err := fresh.RecoverWorkerViews(t.Context())
			testutil.FailErr(t, "discover surviving records", err)
			none := func(context.Context) (map[string]struct{}, error) { return nil, nil }
			_, err = ReconcileStaleSandboxes(t.Context(), branches, source, fresh.PrepareFolderRelease, testutil.AllBut(none))
			testutil.FailErr(t, "sweep interrupted removal", err)
			if _, err := os.Stat(meta); !os.IsNotExist(err) {
				t.Fatalf("metadata remained after restart: %v", err)
			}
		})
	}
}

func TestDeferredDisposalReleasesItsJournalWithTheMetadata(t *testing.T) {
	ctx := t.Context()
	source := materializedSource(t)
	branches := enginepaths.WorkerBranchesRootUnder(t.TempDir())
	m := newMaterializedManager(t, branches, HostSelector(), nil)
	b, err := m.CreateWorkerWorkspace(ctx, source, "prior")
	testutil.FailErr(t, "prepare prior worker", err)
	id, err := PublishBranchCheckpoint(ctx, m.placement.stateRoot, b.Root)
	testutil.FailErr(t, "publish prior worker", err)
	dir := enginepaths.MetaDirForBranchRoot(b.Root)
	saved := filepath.Join(dir, "saved")
	testutil.FailErr(t, "add unrecognized file", os.WriteFile(saved, []byte("saved"), 0o600))
	preparePreviouslyEvictedCopy(t, m, b.Root)
	testutil.FailErr(t, "release worker", m.DestroyWorkerWorkspace(ctx, b))
	check := func() {
		t.Helper()
		j, err := m.recovery.LoadWorkerJournal("prior")
		if id == "" || err != nil || j.LastPublishedCheckpointID != id {
			t.Fatalf("publication %q, retained checkpoint %q, journal error %v", id, j.LastPublishedCheckpointID, err)
		}
	}
	check()
	testutil.FailErr(t, "resolve retained file", os.Remove(saved))
	none := func(context.Context) (map[string]struct{}, error) { return nil, nil }
	_, err = ReconcileStaleSandboxes(ctx, branches, source, m.PrepareFolderRelease, testutil.AllBut(none))
	testutil.FailErr(t, "clear resolved metadata", err)
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("resolved directory: %v", err)
	}
	m = newMaterializedManager(t, branches, HostSelector(), nil)
	_, err = m.RecoverWorkerViews(ctx)
	testutil.FailErr(t, "restart with prior publication", err)
	checkReleased := func() {
		t.Helper()
		if _, err := m.recovery.LoadWorkerJournal("prior"); !os.IsNotExist(err) {
			t.Fatalf("resolved journal: %v", err)
		}
	}
	checkReleased()
	next, err := m.CreateWorkerWorkspace(ctx, source, "next")
	testutil.FailErr(t, "prepare next worker", err)
	_, err = ReconcileStaleSandboxes(ctx, branches, source, m.PrepareFolderRelease, testutil.AllBut(none))
	testutil.FailErr(t, "sweep next worker", err)
	if _, err := os.Lstat(next.Root); !os.IsNotExist(err) {
		t.Fatalf("next worker remained: %v", err)
	}
	checkReleased()
}

func TestSweepsResolveInterruptedFirstMetadataWrites(t *testing.T) {
	ctx := t.Context()
	branches := enginepaths.WorkerBranchesRootUnder(t.TempDir())
	source := t.TempDir()
	root := enginepaths.JobBranchDir(branches, source, "interrupted")
	dir := enginepaths.MetaDirForBranchRoot(root)
	TouchBranchUse(filepath.Dir(branches), root)
	name := "." + enginepaths.WorkerRecord.Name() + ".0123456789abcdef01234567.tmp"
	testutil.FailErr(t, "leave interrupted write", os.WriteFile(filepath.Join(dir, name), []byte("{"), 0o600))
	m := NewManager(branches, HostSelector(), Filesystem{})
	none := func(context.Context) (map[string]struct{}, error) { return nil, nil }
	_, err := ReconcileStaleSandboxes(ctx, branches, source, m.PrepareFolderRelease, testutil.AllBut(none))
	testutil.FailErr(t, "sweep interrupted first write", err)
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("interrupted write remained: %v", err)
	}
}
