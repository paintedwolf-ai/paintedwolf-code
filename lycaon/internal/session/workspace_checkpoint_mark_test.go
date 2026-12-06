package session_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func publishNamedCheckpoint(
	t *testing.T,
	store *checkpoint.Store,
	bind func(string),
	primary string,
	checkpointID string,
	mutate func(*layeredfs.Core),
) checkpoint.Manifest {
	t.Helper()
	core, err := layeredfs.New(layeredfs.Config{
		ViewID:     "view-" + checkpointID,
		BackingDir: t.TempDir(),
		Roots:      []layeredfs.RootSpec{{ID: "primary", TrunkPath: primary, IsPrimary: true}},
	})
	testutil.FailErr(t, "New Core", err)
	t.Cleanup(func() { _ = core.ReleaseView() })
	mutate(core)
	pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		WorkerID:         "job-mark",
		TaskID:           "job-mark",
		ProjectID:        testdbseed.DefaultProjectID,
		SourceGeneration: "gen-1",
		Core:             core,
		Store:            store,
	})
	testutil.FailErr(t, "NewPublisher", err)
	res, err := pub.Publish(t.Context(), checkpoint.PublishRequest{
		CheckpointID: checkpointID,
		Trigger:      checkpoint.TriggerWorkerCompletion,
	})
	testutil.FailErr(t, "Publish "+checkpointID, err)
	bind(checkpointID)
	return res.Manifest
}

func countAppliedEntries(t *testing.T) *atomic.Int64 {
	t.Helper()
	var applied atomic.Int64
	restore := session.SetApplyManifestEntryHookForTest(func(_ *checkpoint.Store, _ string, _ checkpoint.ManifestEntry, apply func() error) error {
		applied.Add(1)
		return apply()
	})
	t.Cleanup(restore)
	return &applied
}

func TestSyncTaskCheckpointSkipsWhenMarkedAndRebuildsAfterClear(t *testing.T) {
	primary, overlay := t.TempDir(), t.TempDir()
	store, bind := recoveryStoreFor(t, overlay, primary)
	manifest := publishNamedCheckpoint(t, store, bind, primary, "chk-a", func(core *layeredfs.Core) {
		_, err := core.Mkdir(layeredfs.QualifiedPath{RootID: "primary", Rel: "dir"}, 0o755)
		testutil.FailErr(t, "mkdir dir", err)
		for i := range 5 {
			rel := fmt.Sprintf("dir/f%d.txt", i)
			_, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: rel}, []byte(fmt.Sprintf("v-%d\n", i)), 0o644)
			testutil.FailErr(t, "write "+rel, err)
		}
	})
	scope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	task := &api.WorkerTask{
		ID: "job-mark", ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: primary, WorkspaceRoot: overlay, WorkspaceRootID: "primary", Scope: &scope,
	}
	roots := []projectroot.RootRef{{ID: "primary", Label: "primary", Path: primary, IsPrimary: true}}

	applied := countAppliedEntries(t)
	testutil.FailErr(t, "first sync", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != int64(len(manifest.Entries)) {
		t.Fatalf("first sync applied %d entries, want %d", got, len(manifest.Entries))
	}
	if !session.WorkspaceAtCheckpoint(task, "chk-a") {
		t.Fatal("WorkspaceAtCheckpoint = false after successful sync")
	}

	applied.Store(0)
	testutil.FailErr(t, "second sync", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != 0 {
		t.Fatalf("marked sync applied %d entries, want 0", got)
	}

	testutil.FailErr(t, "clear mark", session.ClearWorkspaceCheckpointMark(task))
	if session.WorkspaceAtCheckpoint(task, "chk-a") {
		t.Fatal("WorkspaceAtCheckpoint = true after ClearWorkspaceCheckpointMark")
	}

	applied.Store(0)
	testutil.FailErr(t, "sync after clear", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != int64(len(manifest.Entries)) {
		t.Fatalf("sync after clear applied %d entries, want %d", got, len(manifest.Entries))
	}

	applied.Store(0)
	testutil.FailErr(t, "sync after remark", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != 0 {
		t.Fatalf("sync after remark applied %d entries, want 0", got)
	}
}

func TestSyncTaskCheckpointRebuildsWhenWorkspaceRemovedOrRecreatedAtSamePath(t *testing.T) {
	primary := t.TempDir()
	overlay := filepath.Join(t.TempDir(), "ws-same-path")
	testutil.FailErr(t, "mkdir overlay", os.MkdirAll(overlay, 0o755))
	store, bind := recoveryStoreFor(t, overlay, primary)
	manifest := publishNamedCheckpoint(t, store, bind, primary, "chk-recreate", func(core *layeredfs.Core) {
		_, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "a.txt"}, []byte("exact-a\n"), 0o644)
		testutil.FailErr(t, "write a.txt", err)
		_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "b.txt"}, []byte("exact-b\n"), 0o644)
		testutil.FailErr(t, "write b.txt", err)
	})
	scope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	task := &api.WorkerTask{
		ID: "job-mark", ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: primary, WorkspaceRoot: overlay, WorkspaceRootID: "primary", Scope: &scope,
	}
	roots := []projectroot.RootRef{{ID: "primary", Label: "primary", Path: primary, IsPrimary: true}}

	applied := countAppliedEntries(t)
	testutil.FailErr(t, "initial sync", session.SyncTaskCheckpointToWorkspace(task, roots))
	if !session.WorkspaceAtCheckpoint(task, "chk-recreate") {
		t.Fatal("expected mark after initial sync")
	}

	// Case 1: workspace directory removed behind host's back.
	testutil.FailErr(t, "remove workspace", os.RemoveAll(overlay))
	if session.WorkspaceAtCheckpoint(task, "chk-recreate") {
		t.Fatal("WorkspaceAtCheckpoint = true after workspace removal")
	}
	applied.Store(0)
	testutil.FailErr(t, "rebuild after removal", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != int64(len(manifest.Entries)) {
		t.Fatalf("rebuild after removal applied %d entries, want %d", got, len(manifest.Entries))
	}

	// Case 2: workspace directory removed and recreated empty at the exact same path.
	testutil.FailErr(t, "remove workspace for recreate", os.RemoveAll(overlay))
	testutil.FailErr(t, "recreate empty workspace at same path", os.MkdirAll(overlay, 0o755))
	if session.WorkspaceAtCheckpoint(task, "chk-recreate") {
		t.Fatal("WorkspaceAtCheckpoint = true after workspace directory recreated at same path")
	}
	applied.Store(0)
	testutil.FailErr(t, "rebuild after recreate", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != int64(len(manifest.Entries)) {
		t.Fatalf("rebuild after recreate applied %d entries, want %d", got, len(manifest.Entries))
	}
	if raw, err := os.ReadFile(filepath.Join(overlay, "a.txt")); err != nil || string(raw) != "exact-a\n" {
		t.Fatalf("a.txt after recreate rebuild = %q, %v", raw, err)
	}

	// Case 3: workspace directory removed and recreated with stale/decoy files at the exact same path.
	testutil.FailErr(t, "remove workspace for decoy", os.RemoveAll(overlay))
	testutil.FailErr(t, "recreate workspace for decoy", os.MkdirAll(overlay, 0o755))
	testutil.FailErr(t, "write decoy a.txt", os.WriteFile(filepath.Join(overlay, "a.txt"), []byte("stale-decoy\n"), 0o644))
	if session.WorkspaceAtCheckpoint(task, "chk-recreate") {
		t.Fatal("WorkspaceAtCheckpoint = true after workspace recreated with decoy content")
	}
	applied.Store(0)
	testutil.FailErr(t, "rebuild after decoy recreate", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != int64(len(manifest.Entries)) {
		t.Fatalf("rebuild after decoy recreate applied %d entries, want %d", got, len(manifest.Entries))
	}
	if raw, err := os.ReadFile(filepath.Join(overlay, "a.txt")); err != nil || string(raw) != "exact-a\n" {
		t.Fatalf("a.txt after decoy rebuild = %q, %v", raw, err)
	}
	// Following sync should skip again.
	applied.Store(0)
	testutil.FailErr(t, "skip after rebuild", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != 0 {
		t.Fatalf("sync after rebuild applied %d entries, want 0", got)
	}
}

func TestSyncTaskCheckpointInterruptedSwitchABForcesRebuildForA(t *testing.T) {
	primary := t.TempDir()
	overlay := filepath.Join(t.TempDir(), "ws-switch")
	testutil.FailErr(t, "mkdir overlay", os.MkdirAll(overlay, 0o755))
	store, bind := recoveryStoreFor(t, overlay, primary)

	manifestA := publishNamedCheckpoint(t, store, bind, primary, "chk-A", func(core *layeredfs.Core) {
		for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
			_, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: name}, []byte("from-A:"+name+"\n"), 0o644)
			testutil.FailErr(t, "write A "+name, err)
		}
	})
	_ = publishNamedCheckpoint(t, store, bind, primary, "chk-B", func(core *layeredfs.Core) {
		for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
			_, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: name}, []byte("from-B:"+name+"\n"), 0o644)
			testutil.FailErr(t, "write B "+name, err)
		}
	})

	scope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	task := &api.WorkerTask{
		ID: "job-mark", ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: primary, WorkspaceRoot: overlay, WorkspaceRootID: "primary", Scope: &scope,
	}
	roots := []projectroot.RootRef{{ID: "primary", Label: "primary", Path: primary, IsPrimary: true}}

	// Establish workspace cleanly at checkpoint A and verify it is marked.
	bind("chk-A")
	testutil.FailErr(t, "sync A", session.SyncTaskCheckpointToWorkspace(task, roots))
	if !session.WorkspaceAtCheckpoint(task, "chk-A") {
		t.Fatal("expected workspace marked at chk-A")
	}

	// Switch to checkpoint B, letting the first entry mutate the workspace before failing partway.
	bind("chk-B")
	errPartial := errors.New("injected partial sync failure")
	var mutatedEntries atomic.Int64
	restoreFail := session.SetApplyManifestEntryHookForTest(func(_ *checkpoint.Store, _ string, _ checkpoint.ManifestEntry, apply func() error) error {
		n := mutatedEntries.Add(1)
		if n == 1 {
			return apply()
		}
		return errPartial
	})
	err := session.SyncTaskCheckpointToWorkspace(task, roots)
	restoreFail()
	if !errors.Is(err, errPartial) {
		t.Fatalf("switch A->B error = %v, want %v", err, errPartial)
	}
	if mutatedEntries.Load() < 2 {
		t.Fatalf("expected partial mutation before failure, saw %d calls", mutatedEntries.Load())
	}

	// Neither A nor B may be trusted as marked after an interrupted A->B sync.
	bind("chk-A")
	if session.WorkspaceAtCheckpoint(task, "chk-A") {
		t.Fatal("stale mark for chk-A survived interrupted A->B sync")
	}
	bind("chk-B")
	if session.WorkspaceAtCheckpoint(task, "chk-B") {
		t.Fatal("partial sync for chk-B erroneously marked workspace at chk-B")
	}

	// A later request for A MUST force a full rebuild and restore exact checkpoint A bytes.
	bind("chk-A")
	applied := countAppliedEntries(t)
	testutil.FailErr(t, "rebuild A after failed B", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != int64(len(manifestA.Entries)) {
		t.Fatalf("request for A after interrupted A->B applied %d entries, want full rebuild %d", got, len(manifestA.Entries))
	}
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		got, err := os.ReadFile(filepath.Join(overlay, name))
		testutil.FailErr(t, "read "+name, err)
		want := "from-A:" + name + "\n"
		if string(got) != want {
			t.Fatalf("%s after rebuild A = %q, want %q", name, got, want)
		}
	}
	// Once rebuilt cleanly, subsequent A sync skips.
	applied.Store(0)
	testutil.FailErr(t, "subsequent A sync", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != 0 {
		t.Fatalf("subsequent A sync applied %d entries, want 0", got)
	}
}

func TestSyncTaskCheckpointConcurrentAccessSerializesMarkAndSync(t *testing.T) {
	primary := t.TempDir()
	overlay := filepath.Join(t.TempDir(), "ws-concurrent")
	testutil.FailErr(t, "mkdir overlay", os.MkdirAll(overlay, 0o755))
	store, bind := recoveryStoreFor(t, overlay, primary)

	_ = publishNamedCheckpoint(t, store, bind, primary, "chk-conc-A", func(core *layeredfs.Core) {
		_, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "shared.txt"}, []byte("conc-A\n"), 0o644)
		testutil.FailErr(t, "write conc-A", err)
	})
	_ = publishNamedCheckpoint(t, store, bind, primary, "chk-conc-B", func(core *layeredfs.Core) {
		_, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "shared.txt"}, []byte("conc-B\n"), 0o644)
		testutil.FailErr(t, "write conc-B", err)
	})
	bind("chk-conc-A")

	scope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	task := &api.WorkerTask{
		ID: "job-mark", ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: primary, WorkspaceRoot: overlay, WorkspaceRootID: "primary", Scope: &scope,
	}
	roots := []projectroot.RootRef{{ID: "primary", Label: "primary", Path: primary, IsPrimary: true}}

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for range 10 {
				if id%3 == 0 {
					if err := session.ClearWorkspaceCheckpointMark(task); err != nil {
						t.Errorf("concurrent clear: %v", err)
					}
				}
				_ = session.WorkspaceAtCheckpoint(task, "chk-conc-A")
				if err := session.SyncTaskCheckpointToWorkspace(task, roots); err != nil {
					t.Errorf("concurrent sync: %v", err)
				}
			}
		}(i)
	}
	wg.Wait()

	testutil.FailErr(t, "final sync", session.SyncTaskCheckpointToWorkspace(task, roots))
	if raw, err := os.ReadFile(filepath.Join(overlay, "shared.txt")); err != nil || string(raw) != "conc-A\n" {
		t.Fatalf("shared.txt after concurrent sync = %q, %v", raw, err)
	}
	if !session.WorkspaceAtCheckpoint(task, "chk-conc-A") {
		t.Fatal("expected workspace cleanly marked at chk-conc-A after concurrent sync")
	}
}

func TestSyncTaskCheckpointRestartInvalidatesSurvivingWorkspaceWithMutatedNonAnchorFile(t *testing.T) {
	primary := t.TempDir()
	overlay := filepath.Join(t.TempDir(), "ws-restart")
	testutil.FailErr(t, "mkdir overlay", os.MkdirAll(overlay, 0o755))
	store, bind := recoveryStoreFor(t, overlay, primary)

	manifest := publishNamedCheckpoint(t, store, bind, primary, "chk-restart", func(core *layeredfs.Core) {
		_, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "anchor.txt"}, []byte("anchor-v1\n"), 0o644)
		testutil.FailErr(t, "write anchor", err)
		_, err = core.Mkdir(layeredfs.QualifiedPath{RootID: "primary", Rel: "nested"}, 0o755)
		testutil.FailErr(t, "mkdir nested", err)
		_, err = core.Mkdir(layeredfs.QualifiedPath{RootID: "primary", Rel: "nested/sub"}, 0o755)
		testutil.FailErr(t, "mkdir nested/sub", err)
		_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "nested/sub/non-anchor.txt"}, []byte("nested-exact\n"), 0o644)
		testutil.FailErr(t, "write nested", err)
	})
	scope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	task := &api.WorkerTask{
		ID: "job-mark", ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: primary, WorkspaceRoot: overlay, WorkspaceRootID: "primary", Scope: &scope,
	}
	roots := []projectroot.RootRef{{ID: "primary", Label: "primary", Path: primary, IsPrimary: true}}

	applied := countAppliedEntries(t)
	testutil.FailErr(t, "initial sync", session.SyncTaskCheckpointToWorkspace(task, roots))
	if !session.WorkspaceAtCheckpoint(task, "chk-restart") {
		t.Fatal("expected workspace marked before restart")
	}

	// Simulate engine restart while workspace directory, anchor file, and on-disk mark all survive,
	// and a nested non-anchor file is mutated in-place while the process is down.
	session.SimulateEngineRestartForTest()
	nestedPath := filepath.Join(overlay, "nested", "sub", "non-anchor.txt")
	testutil.FailErr(t, "mutate nested non-anchor while down", os.WriteFile(nestedPath, []byte("corrupt-while-down\n"), 0o644))

	if session.WorkspaceAtCheckpoint(task, "chk-restart") {
		t.Fatal("WorkspaceAtCheckpoint = true across engine restart")
	}

	applied.Store(0)
	testutil.FailErr(t, "sync after restart", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != int64(len(manifest.Entries)) {
		t.Fatalf("sync after restart applied %d entries, want full rebuild %d", got, len(manifest.Entries))
	}
	if raw, err := os.ReadFile(nestedPath); err != nil || string(raw) != "nested-exact\n" {
		t.Fatalf("nested non-anchor after restart rebuild = %q, %v", raw, err)
	}

	applied.Store(0)
	testutil.FailErr(t, "second sync after restart", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != 0 {
		t.Fatalf("second sync after restart applied %d entries, want 0", got)
	}
}

func TestSyncTaskCheckpointRefusesMutationOnNonENOENTInvalidationFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}
	primary := t.TempDir()
	overlay := filepath.Join(t.TempDir(), "ws-inval-err")
	testutil.FailErr(t, "mkdir overlay", os.MkdirAll(overlay, 0o755))
	store, bind := recoveryStoreFor(t, overlay, primary)

	manifestA := publishNamedCheckpoint(t, store, bind, primary, "chk-inval-A", func(core *layeredfs.Core) {
		_, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "file.txt"}, []byte("from-A\n"), 0o644)
		testutil.FailErr(t, "write A", err)
	})
	_ = publishNamedCheckpoint(t, store, bind, primary, "chk-inval-B", func(core *layeredfs.Core) {
		_, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "file.txt"}, []byte("from-B\n"), 0o644)
		testutil.FailErr(t, "write B", err)
	})

	scope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	task := &api.WorkerTask{
		ID: "job-mark", ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: primary, WorkspaceRoot: overlay, WorkspaceRootID: "primary", Scope: &scope,
	}
	roots := []projectroot.RootRef{{ID: "primary", Label: "primary", Path: primary, IsPrimary: true}}

	bind("chk-inval-A")
	testutil.FailErr(t, "sync A", session.SyncTaskCheckpointToWorkspace(task, roots))
	if !session.WorkspaceAtCheckpoint(task, "chk-inval-A") {
		t.Fatal("expected mark at chk-inval-A")
	}

	// Make the mark directory read-only so os.Remove returns a non-ENOENT permission error.
	markPath := session.WorkspaceCheckpointMarkPathForTest(task)
	markDir := filepath.Dir(markPath)
	testutil.FailErr(t, "chmod mark dir read-only", os.Chmod(markDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(markDir, 0o700) })

	// Switching to B must fail before mutating any workspace file.
	bind("chk-inval-B")
	applied := countAppliedEntries(t)
	if err := session.SyncTaskCheckpointToWorkspace(task, roots); err == nil {
		t.Fatal("expected SyncTaskCheckpointToWorkspace to fail on non-ENOENT mark removal error")
	}
	if got := applied.Load(); got != 0 {
		t.Fatalf("sync mutated %d entries despite failed invalidation, want 0", got)
	}
	if raw, err := os.ReadFile(filepath.Join(overlay, "file.txt")); err != nil || string(raw) != "from-A\n" {
		t.Fatalf("workspace mutated despite failed invalidation: %q, %v", raw, err)
	}

	// The old mark A must also be immediately unusable (in-memory generation dropped).
	bind("chk-inval-A")
	if session.WorkspaceAtCheckpoint(task, "chk-inval-A") {
		t.Fatal("old mark remained usable after failed on-disk removal")
	}

	// Once permissions are restored, requesting A forces a full rebuild.
	testutil.FailErr(t, "restore mark dir perms", os.Chmod(markDir, 0o700))
	applied.Store(0)
	testutil.FailErr(t, "rebuild A after restore", session.SyncTaskCheckpointToWorkspace(task, roots))
	if got := applied.Load(); got != int64(len(manifestA.Entries)) {
		t.Fatalf("rebuild A applied %d entries, want %d", got, len(manifestA.Entries))
	}
}
