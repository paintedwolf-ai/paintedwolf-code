package workspace

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

type passingConfinement struct{}

func (passingConfinement) Available(context.Context, adapter.ProbeConfig) error    { return nil }
func (passingConfinement) VerifyView(context.Context, *adapter.PreparedView) error { return nil }

func materializedSource(t *testing.T) string {
	t.Helper()
	source, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve source", err)
	old := time.Now().Add(-time.Hour)
	for rel, content := range map[string]string{"main.go": "package main\n", "gone.go": "package gone\n", "kept/untouched.go": "package kept\n"} {
		path := filepath.Join(source, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(path), 0o755))
		testutil.FailErr(t, "write", os.WriteFile(path, []byte(content), 0o644))
		testutil.FailErr(t, "age", os.Chtimes(path, old, old))
	}
	return source
}

func openMaterializedRecovery(t *testing.T, branches string) *recovery.Coordinator {
	t.Helper()
	gitManager, err := OpenPrivateGit(branches)
	testutil.FailErr(t, "open private Git", err)
	return materializedRecoveryWithGit(t, branches, gitManager)
}

func materializedRecoveryWithGit(t *testing.T, branches string, gitManager *privategit.Manager) *recovery.Coordinator {
	t.Helper()
	recoveryDir := filepath.Join(branches, adapterRuntimeDirName, "recovery")
	store, err := checkpoint.NewStore(filepath.Join(recoveryDir, "checkpoints"))
	testutil.FailErr(t, "open store", err)
	coordinator, err := recovery.NewCoordinator(recovery.CoordinatorConfig{
		RootDir: recoveryDir, CheckpointStore: store, GitStore: gitManager.Store(), GitManager: gitManager,
		ProcessCtrl: recovery.RecordedProcessController{},
	})
	testutil.FailErr(t, "open recovery", err)
	return coordinator
}

func newMaterializedManager(t *testing.T, branches string, selector *adapter.Selector, clone adapter.FileCloner) *Manager {
	t.Helper()
	gitManager, err := OpenPrivateGit(branches)
	testutil.FailErr(t, "open private Git", err)
	return NewManager(branches, selector, Filesystem{CloneFile: clone}).WithRecovery(materializedRecoveryWithGit(t, branches, gitManager)).WithPrivateGit(gitManager)
}

func manifestByPath(t *testing.T, store *checkpoint.Store, checkpointID string) map[string]checkpoint.ManifestEntry {
	t.Helper()
	manifest, err := store.LoadManifest(checkpointID)
	testutil.FailErr(t, "load manifest", err)
	out := make(map[string]checkpoint.ManifestEntry, len(manifest.Entries))
	for _, entry := range manifest.Entries {
		out[entry.Path.Rel] = entry
	}
	return out
}

func TestCompletionCheckpointTakesBaseBytesFromThePristineTree(t *testing.T) {
	source := materializedSource(t)
	branches := t.TempDir()
	mgr := newMaterializedManager(t, branches, platform.NewSelector(platform.Config{}), nil)
	binding, err := mgr.CreateWorkerWorkspace(t.Context(), source, "job-base")
	testutil.FailErr(t, "create", err)
	if binding.Selection.Selection.Reason != adapter.SelectionUnderBudget {
		t.Fatalf("selection = %+v", binding.Selection.Selection)
	}
	if binding.View.Materialize.ContentBytesRead > binding.View.Materialize.CopiedBytes {
		t.Fatalf("preparation read more than it copied: %+v", binding.View.Materialize)
	}

	// The source moves on; the base stays what the worker started from.
	testutil.FailErr(t, "source moves", os.WriteFile(filepath.Join(source, "main.go"), []byte("package moved\n"), 0o644))
	testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(binding.Root, "main.go"), []byte("package edited\n"), 0o644))
	testutil.FailErr(t, "delete", os.Remove(filepath.Join(binding.Root, "gone.go")))

	changes, err := InspectBranch(t.Context(), binding.Root, ReviewBranch, BranchEvidence{StateRoot: binding.StateRoot})
	testutil.FailErr(t, "divergence", err)
	if strings.Join(changes.Paths(), ",") != "gone.go,main.go" {
		t.Fatalf("divergence paths=%v", changes.Paths())
	}

	publishedID, err := PublishBranchCheckpoint(t.Context(), mgr.placement.stateRoot, binding.Root)
	testutil.FailErr(t, "publish", err)
	if publishedID == "" {
		t.Fatal("a materialized branch must publish its own checkpoint")
	}
	storeDir, checkpointID, ok := BranchCheckpoint(binding.Root)
	if !ok {
		t.Fatal("the branch names no checkpoint")
	}
	store, err := checkpoint.NewStore(storeDir)
	testutil.FailErr(t, "open store", err)
	entries := manifestByPath(t, store, checkpointID)
	if len(entries) != 2 {
		t.Fatalf("entries = %+v", entries)
	}
	base, err := store.ReadBlob(entries["main.go"].Base.SHA256)
	testutil.FailErr(t, "read base blob", err)
	if string(base) != "package main\n" {
		t.Fatalf("base bytes = %q", base)
	}
	gone, err := store.ReadBlob(entries["gone.go"].Base.SHA256)
	testutil.FailErr(t, "read deleted base blob", err)
	if !entries["gone.go"].Deleted || string(gone) != "package gone\n" {
		t.Fatalf("deletion entry = %+v bytes=%q", entries["gone.go"], gone)
	}
	manifest, err := store.LoadManifest(checkpointID)
	testutil.FailErr(t, "load manifest", err)
	if manifest.Trigger != checkpoint.TriggerWorkerCompletion {
		t.Fatalf("trigger = %s", manifest.Trigger)
	}
	assertPublishedCopyKept(t, mgr, binding)
}

func TestACopyThatPassesItsBudgetMovesOnToTheMount(t *testing.T) {
	source := materializedSource(t)
	mgr, mounted := overBudgetManager(t, t.TempDir())
	binding, err := mgr.CreateWorkerWorkspace(t.Context(), source, "job-overrun")
	testutil.FailErr(t, "create", err)
	t.Cleanup(func() { _ = mgr.DestroyWorkerWorkspace(t.Context(), binding) })
	facts := binding.Selection.Selection
	if binding.Selection.Facts.PreparationKind != adapter.PreparationMounted || !facts.CopyPassedBudget || facts.Reason != adapter.SelectionOverBudgetMounted {
		t.Fatalf("selection = %+v", binding.Selection)
	}
	if mounted.Load() != 1 {
		t.Fatalf("mounted %d times", mounted.Load())
	}
	if _, err := os.Stat(enginepaths.PristineTreeForBranchRoot(binding.Root)); !os.IsNotExist(err) {
		t.Fatalf("the overrun left its pristine tree: %v", err)
	}
}

func TestTheCostIsDeclaredBeforeTheFirstCopy(t *testing.T) {
	source := materializedSource(t)
	denied := adaptertest.NewMounted(adaptertest.MountedConfig{
		AdapterID: adapter.AdapterFUSELinux,
		MountProbeFn: func(context.Context, string, string) (adapter.ReasonCode, string, error) {
			return adapter.ReasonMountDenied, "fixture", errors.New("EPERM")
		},
	})
	selector := adapter.NewSelector("linux", denied, nil, adapter.NewEagerCopyAdapter())
	selector.BudgetFor = func(class adapter.BudgetClass) adapter.BudgetFact {
		return adapter.BudgetFact{Class: class, Limit: 100_000, EntryCost: 1000}
	}
	var declaredBeforeCopy atomic.Bool
	var declared atomic.Int64
	mgr := newMaterializedManager(t, t.TempDir(), selector, func(_ string, dst string) (bool, error) {
		if !strings.HasPrefix(filepath.Base(filepath.Dir(dst)), ".clone-source-probe-") {
			declaredBeforeCopy.Store(declared.Load() > 0)
		}
		return false, nil
	})
	ctx := WithPreparationReporter(t.Context(), func(p PreparationProgress) {
		if p.Stage == "snapshotting_branch" && p.TotalBytes > 0 {
			declared.CompareAndSwap(0, p.TotalBytes)
		}
	})
	binding, err := mgr.CreateWorkerWorkspace(ctx, source, "job-declared")
	testutil.FailErr(t, "create", err)
	t.Cleanup(func() { _ = mgr.DestroyWorkerWorkspace(t.Context(), binding) })
	if !declaredBeforeCopy.Load() {
		t.Fatal("the first copy started before the cost was declared")
	}
	wantBytes := int64(2 * (len("package main\n") + len("package gone\n") + len("package kept\n")))
	if declared.Load() != wantBytes {
		t.Fatalf("declared %d bytes, want %d", declared.Load(), wantBytes)
	}
	facts := binding.Selection.Selection
	if facts.Reason != adapter.SelectionUnderBudget || facts.MountUnavailable != adapter.ReasonNone || facts.DeclaredCost.Partial {
		t.Fatalf("facts = %+v", facts)
	}
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(binding.Root))
	testutil.FailErr(t, "load meta", err)
	if meta.SelectionReason != facts.Reason || meta.DeclaredCost != facts.DeclaredCost || meta.CopiedBytes != wantBytes {
		t.Fatalf("recorded facts = %+v", meta.JobMetaPreparation)
	}
}

func smallDisk(string) (uint64, bool, error) {
	return 16, true, nil
}

func TestAWorkspaceTheDiskCannotHoldIsRefused(t *testing.T) {
	mgr := NewManager(t.TempDir(), platform.NewSelector(platform.Config{}), Filesystem{AvailableStorage: smallDisk})
	_, err := mgr.CreateWorkerWorkspace(t.Context(), materializedSource(t), "job-full")
	var capacity *adapter.WorkspaceCapacityError
	if !errors.As(err, &capacity) || capacity.Available != 16 || !errors.Is(err, ErrWorkspaceStorageExhausted) {
		t.Fatalf("err = %v", err)
	}
}

// A later process finds what a worker changed and committed, in a folder as first made and in one
// rebuilt from its checkpoint.
func TestRestartReDerivesChangesAndRepositoryState(t *testing.T) {
	for name, rebuilt := range map[string]bool{"first folder": false, "rebuilt folder": true} {
		t.Run(name, func(t *testing.T) { requireRestartReDerives(t, rebuilt) })
	}
}

func requireRestartReDerives(t *testing.T, rebuilt bool) {
	t.Helper()
	source := materializedSource(t)
	gittest.InitCommit(t, source, "initial")
	branches := t.TempDir()
	first := newMaterializedManager(t, branches, platform.NewSelector(platform.Config{}), nil)
	binding, err := first.CreateWorkerWorkspace(t.Context(), source, "job-restart")
	testutil.FailErr(t, "create", err)
	root := binding.Root
	if rebuilt {
		testutil.FailErr(t, "draft", os.WriteFile(filepath.Join(root, "main.go"), []byte("package draft\n"), 0o644))
		if sealed, err := PublishBranchCheckpoint(t.Context(), first.placement.stateRoot, root); err != nil || sealed == "" {
			t.Fatalf("seal the folder: sealed=%q err=%v", sealed, err)
		}
		preparePreviouslyEvictedCopy(t, first, root)
		if ok, err := first.RebuildRecoveredBranch(t.Context(), root); err != nil || !ok {
			t.Fatalf("rebuild the folder: rebuilt=%t err=%v", ok, err)
		}
	}
	testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(root, "main.go"), []byte("package edited\n"), 0o644))
	gittest.Run(t, root, "add", "main.go")
	gittest.Run(t, root, "commit", "-m", "worker commit")
	commit := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))

	// Nothing in memory crosses a restart.
	releaseBranchClaimState(root)
	sharedBranchViews.Delete(filepath.Clean(root))
	next := newMaterializedManager(t, branches, platform.NewSelector(platform.Config{}), nil)
	_, err = next.RecoverWorkerViews(t.Context())
	testutil.FailErr(t, "startup recovery", err)

	publishedID, err := PublishBranchCheckpoint(t.Context(), next.placement.stateRoot, root)
	testutil.FailErr(t, "publish after restart", err)
	if publishedID == "" {
		t.Fatal("recovery did not offer the branch")
	}
	storeDir, checkpointID, ok := BranchCheckpoint(root)
	if !ok {
		t.Fatal("no checkpoint after restart")
	}
	store, err := checkpoint.NewStore(storeDir)
	testutil.FailErr(t, "open store", err)
	entries := manifestByPath(t, store, checkpointID)
	if len(entries) != 1 {
		t.Fatalf("recovery re-derived %+v", entries)
	}
	base, err := store.ReadBlob(entries["main.go"].Base.SHA256)
	testutil.FailErr(t, "read base", err)
	if string(base) != "package main\n" {
		t.Fatalf("base = %q", base)
	}
	manifest, err := store.LoadManifest(checkpointID)
	testutil.FailErr(t, "load manifest", err)
	found := false
	for _, oid := range manifest.PrivateGit.Refs {
		found = found || oid == commit
	}
	if !found {
		t.Fatalf("the worker's commit left the checkpoint: refs=%v want %s", manifest.PrivateGit.Refs, commit)
	}
	assertPublishedCopyKept(t, next, &Binding{ID: "job-restart", Root: root})
}

// After a restart several readers can want a folder at once. They all get one view of it, also those that
// found it closed and ask after another has opened it, so its captures take turns.
func TestEveryReaderOfARestartedFolderGetsOneView(t *testing.T) {
	source := materializedSource(t)
	gittest.InitCommit(t, source, "initial")
	branches := t.TempDir()
	first := newMaterializedManager(t, branches, platform.NewSelector(platform.Config{}), nil)
	binding, err := first.CreateWorkerWorkspace(t.Context(), source, "job-restart")
	testutil.FailErr(t, "create", err)
	root := filepath.Clean(binding.Root)
	testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(root, "main.go"), []byte("package edited\n"), 0o644))

	releaseBranchClaimState(root)
	sharedBranchViews.Delete(root)
	next := newMaterializedManager(t, branches, platform.NewSelector(platform.Config{}), nil)
	_, err = next.RecoverWorkerViews(t.Context())
	testutil.FailErr(t, "startup recovery", err)
	branchClaimsMu.RLock()
	closed := branchClaimStates[root]
	branchClaimsMu.RUnlock()
	if closed.reopen == nil {
		t.Fatal("recovery did not offer the folder")
	}

	gone, leave := context.WithCancel(t.Context())
	leave()
	_, _ = closed.reopen(gone)
	const readers = 4
	views := make([]*branchLayeredView, readers)
	errs := make([]error, 2*readers)
	var wg sync.WaitGroup
	for i := range readers {
		wg.Go(func() { views[i], errs[i] = closed.reopen(t.Context()) })
		wg.Go(func() {
			_, errs[readers+i] = PublishBranchCheckpoint(t.Context(), next.placement.stateRoot, root)
		})
	}
	wg.Wait()
	testutil.FailErr(t, "read the folder", errors.Join(errs...))
	late, err := closed.reopen(t.Context())
	testutil.FailErr(t, "read the open folder", err)
	for i, view := range views {
		if view != late {
			t.Fatalf("reader %d has a view of its own", i)
		}
	}
	storeDir, checkpointID, ok := BranchCheckpoint(root)
	if !ok {
		t.Fatal("no checkpoint after restart")
	}
	store, err := checkpoint.NewStore(storeDir)
	testutil.FailErr(t, "open store", err)
	if entries := manifestByPath(t, store, checkpointID); len(entries) != 1 || !entries["main.go"].ContentChanged {
		t.Fatalf("captured %+v, want the edited file", entries)
	}
}

// A restart rebuilds the view's record from the folder, so what the worker did after its last capture
// survives the restart and the Git operation that follows it.
func TestRestartKeepsTheFolderAsTheWorkerLeftIt(t *testing.T) {
	source := materializedSource(t)
	gittest.InitCommit(t, source, "initial")
	branches := t.TempDir()
	first := newMaterializedManager(t, branches, platform.NewSelector(platform.Config{}), nil)
	binding, err := first.CreateWorkerWorkspace(t.Context(), source, "job-restart")
	testutil.FailErr(t, "create", err)
	root := binding.Root
	path := func(name string) string { return filepath.Join(root, name) }
	write := func(name, content string) {
		testutil.FailErr(t, "write "+name, os.WriteFile(path(name), []byte(content), 0o644))
	}
	for _, name := range []string{"main.go", "deleted", "linked", "executable"} {
		write(name, "captured\n")
	}
	testutil.FailErr(t, "delete", os.Remove(path("gone.go")))
	if _, err := PublishBranchCheckpoint(t.Context(), first.placement.stateRoot, root); err != nil {
		t.Fatalf("capture: %v", err)
	}
	write("main.go", "latest!!\n")
	write("gone.go", "back\n")
	testutil.FailErr(t, "delete", os.Remove(path("deleted")))
	testutil.FailErr(t, "delete", os.Remove(path("linked")))
	testutil.FailErr(t, "link", os.Symlink("main.go", path("linked")))
	testutil.FailErr(t, "change mode", os.Chmod(path("executable"), 0o755))

	releaseBranchClaimState(root)
	sharedBranchViews.Delete(filepath.Clean(root))
	next := newMaterializedManager(t, branches, platform.NewSelector(platform.Config{}), nil)
	_, err = next.RecoverWorkerViews(t.Context())
	testutil.FailErr(t, "startup recovery", err)
	requireFolder := func(when string) {
		t.Helper()
		for name, want := range map[string]string{"main.go": "latest!!\n", "gone.go": "back\n", "linked": "latest!!\n", "executable": "captured\n"} {
			raw, err := os.ReadFile(path(name))
			testutil.FailErr(t, "read "+name, err)
			if string(raw) != want {
				t.Fatalf("%s: %s = %q, want %q", when, name, raw, want)
			}
		}
		if _, err := os.Lstat(path("deleted")); !os.IsNotExist(err) {
			t.Fatalf("%s: a deleted file is back: %v", when, err)
		}
		if target, err := os.Readlink(path("linked")); err != nil || target != "main.go" {
			t.Fatalf("%s: link = %q, %v", when, target, err)
		}
		if info, err := os.Lstat(path("executable")); err != nil || info.Mode().Perm() != 0o755 {
			t.Fatalf("%s: mode = %v, %v", when, info, err)
		}
	}
	requireFolder("after restart")
	// The first capture reopens the view, which the Git operation then finds.
	for _, when := range []string{"first capture", "second capture"} {
		if _, err := PublishBranchCheckpoint(t.Context(), next.placement.stateRoot, root); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		_, finish, managed, err := privategit.PrepareViewGitOperation(t.Context(), root, "job-restart")
		testutil.FailErr(t, "prepare Git operation", err)
		if !managed {
			t.Fatal("the reopened view does not serve Git")
		}
		requireFolder(when)
		testutil.FailErr(t, "finish Git operation", finish())
		requireFolder(when)
	}
	storeDir, checkpointID, ok := BranchCheckpoint(root)
	if !ok {
		t.Fatal("no checkpoint after restart")
	}
	store, err := checkpoint.NewStore(storeDir)
	testutil.FailErr(t, "open store", err)
	entries := manifestByPath(t, store, checkpointID)
	if entry, ok := entries["deleted"]; ok && !entry.Deleted {
		t.Fatalf("the checkpoint holds the deleted file: %+v", entry)
	}
	if got := entries["linked"].Final.LinkTarget; got != "main.go" {
		t.Fatalf("captured link = %q", got)
	}
	if got := entries["executable"].Final.Mode.Perm(); got != 0o755 {
		t.Fatalf("captured mode = %v", got)
	}
	for name, want := range map[string]string{"main.go": "latest!!\n", "gone.go": "back\n"} {
		raw, err := store.ReadBlob(entries[name].Final.SHA256)
		testutil.FailErr(t, "read captured "+name, err)
		if string(raw) != want {
			t.Fatalf("checkpoint holds %s = %q, want %q", name, raw, want)
		}
	}
	assertPublishedCopyKept(t, next, &Binding{ID: "job-restart", Root: root})
}

// In a linked worktree and in a submodule .git is a file that names the repository.
func TestAWorkerReopensWhereDotGitIsAFile(t *testing.T) {
	for name, project := range map[string]func(t *testing.T, repository string) string{
		"linked worktree": func(t *testing.T, repository string) string {
			linked := filepath.Join(filepath.Dir(repository), "linked")
			gittest.Run(t, repository, "worktree", "add", "-q", "-b", "topic", linked)
			return linked
		},
		"submodule": func(t *testing.T, repository string) string {
			library := filepath.Join(filepath.Dir(repository), "library")
			testutil.FailErr(t, "mkdir", os.Mkdir(library, 0o755))
			testutil.FailErr(t, "write", os.WriteFile(filepath.Join(library, "lib.go"), []byte("package lib\n"), 0o644))
			gittest.InitCommit(t, library, "library")
			gittest.Run(t, repository, "-c", "protocol.file.allow=always", "submodule", "add", "-q", library, "lib")
			gittest.CommitAll(t, repository, "add the library")
			return repository
		},
	} {
		t.Run(name, func(t *testing.T) {
			parent, err := filepath.EvalSymlinks(t.TempDir())
			testutil.FailErr(t, "resolve", err)
			repository := filepath.Join(parent, "repository")
			testutil.FailErr(t, "mkdir", os.Mkdir(repository, 0o755))
			testutil.FailErr(t, "write", os.WriteFile(filepath.Join(repository, "main.go"), []byte("package main\n"), 0o644))
			gittest.InitCommit(t, repository, "initial")
			source := project(t, repository)

			branches := t.TempDir()
			const job = "job-reopen"
			first := newMaterializedManager(t, branches, platform.NewSelector(platform.Config{}), nil)
			binding, err := first.CreateWorkerWorkspace(t.Context(), source, job)
			testutil.FailErr(t, "create", err)
			root := binding.Root
			testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(root, "main.go"), []byte("package edited\n"), 0o644))
			gittest.Run(t, root, "add", "main.go")
			gittest.Run(t, root, "commit", "-q", "-m", "worker commit")
			commit := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))

			releaseBranchClaimState(root)
			sharedBranchViews.Delete(filepath.Clean(root))
			next := newMaterializedManager(t, branches, platform.NewSelector(platform.Config{}), nil)
			_, err = next.RecoverWorkerViews(t.Context())
			testutil.FailErr(t, "reopen the worker", err)
			handled, err := PublishBranchCheckpoint(t.Context(), next.placement.stateRoot, root)
			testutil.FailErr(t, "publish after reopening", err)
			storeDir, checkpointID, ok := BranchCheckpoint(root)
			if handled == "" || !ok {
				t.Fatalf("the reopened worker published nothing: handled %q, checkpoint %t", handled, ok)
			}
			store, err := checkpoint.NewStore(storeDir)
			testutil.FailErr(t, "open store", err)
			manifest, err := store.LoadManifest(checkpointID)
			testutil.FailErr(t, "load manifest", err)
			if !slices.Contains(slices.Collect(maps.Values(manifest.PrivateGit.Refs)), commit) {
				t.Fatalf("the worker's commit left the checkpoint: refs=%v want %s", manifest.PrivateGit.Refs, commit)
			}
			assertPublishedCopyKept(t, next, &Binding{ID: job, Root: root})
		})
	}
}

// A finished round's result is asked for by the id its round stored. After the checkpoints are lost, the
// start may give that id back only to the content it stood for.
func TestALostCheckpointComesBackOnlyWithItsOwnContent(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(t *testing.T, root string)
		back   bool
	}{
		"untouched": {func(*testing.T, string) {}, true},
		"a file has other content": {func(t *testing.T, root string) {
			testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(root, "main.go"), []byte("package later1\n"), 0o644))
		}, false},
		"a file has another mode": {func(t *testing.T, root string) {
			testutil.FailErr(t, "chmod", os.Chmod(filepath.Join(root, "main.go"), 0o755))
		}, false},
		"a deleted file is there again": {func(t *testing.T, root string) {
			testutil.FailErr(t, "write", os.WriteFile(filepath.Join(root, "gone.go"), []byte("package gone\n"), 0o644))
		}, false},
		"a branch has another commit": {func(t *testing.T, root string) {
			gittest.Run(t, root, "commit", "-q", "--allow-empty", "-m", "later")
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			source := materializedSource(t)
			gittest.InitCommit(t, source, "initial")
			branches := t.TempDir()
			first := newMaterializedManager(t, branches, platform.NewSelector(platform.Config{}), nil)
			binding, err := first.CreateWorkerWorkspace(t.Context(), source, "job-lost")
			testutil.FailErr(t, "create", err)
			root := binding.Root
			testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(root, "main.go"), []byte("package edited\n"), 0o644))
			testutil.FailErr(t, "delete", os.Remove(filepath.Join(root, "gone.go")))
			gittest.Run(t, root, "add", "main.go")
			gittest.Run(t, root, "commit", "-q", "-m", "worker commit")
			if sealed, err := PublishBranchCheckpoint(t.Context(), first.placement.stateRoot, root); err != nil || sealed == "" {
				t.Fatalf("finish the round: sealed=%q err=%v", sealed, err)
			}
			storeDir, stored, ok := BranchCheckpoint(root)
			if !ok {
				t.Fatal("the round published no checkpoint")
			}
			before := checkpointContent(t, storeDir, stored)

			releaseBranchClaimState(root)
			sharedBranchViews.Delete(filepath.Clean(root))
			testutil.FailErr(t, "lose the checkpoints", os.RemoveAll(storeDir))
			tc.change(t, root)
			next := newMaterializedManager(t, branches, platform.NewSelector(platform.Config{}), nil)
			_, err = next.RecoverWorkerViews(t.Context())
			testutil.FailErr(t, "start again", err)

			_, named, ok := BranchCheckpoint(root)
			if !ok || (named == stored) != tc.back {
				t.Fatalf("the folder names checkpoint %q after the start, want the round's %q back: %t", named, stored, tc.back)
			}
			store, err := checkpoint.NewStore(storeDir)
			testutil.FailErr(t, "open store", err)
			if _, err := store.LoadManifest(named); err != nil {
				t.Fatalf("load the named checkpoint: %v", err)
			}
			if !tc.back {
				if _, err := os.Stat(filepath.Join(storeDir, "checkpoints", stored)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("other content stands under the round's checkpoint: %v", err)
				}
			} else if after := checkpointContent(t, storeDir, stored); !reflect.DeepEqual(after, before) {
				t.Fatalf("the checkpoint came back with other content:\n before %+v\n after  %+v", before, after)
			}
			assertPublishedCopyKept(t, next, &Binding{ID: "job-lost", Root: root})
		})
	}
}

// checkpointContent reads what a checkpoint hands over: each path's bytes and mode, and its refs.
func checkpointContent(t *testing.T, storeDir, id string) map[string]string {
	t.Helper()
	store, err := checkpoint.NewStore(storeDir)
	testutil.FailErr(t, "open store", err)
	manifest, err := store.LoadManifest(id)
	testutil.FailErr(t, "load manifest", err)
	content := map[string]string{"HEAD": manifest.PrivateGit.HeadRef}
	for ref, oid := range manifest.PrivateGit.Refs {
		content[ref] = oid
	}
	for _, entry := range manifest.Entries {
		if entry.Deleted {
			content[entry.Path.Rel] = "deleted"
			continue
		}
		raw, err := store.ReadBlob(entry.Final.SHA256)
		testutil.FailErr(t, "read "+entry.Path.Rel, err)
		content[entry.Path.Rel] = entry.Final.Mode.String() + " " + string(raw)
	}
	return content
}

func TestEvictedMaterializedBranchRebuildsFromItsCheckpoint(t *testing.T) {
	source := materializedSource(t)
	mgr := newMaterializedManager(t, t.TempDir(), platform.NewSelector(platform.Config{}), nil)
	binding, err := mgr.CreateWorkerWorkspace(t.Context(), source, "job-evict")
	testutil.FailErr(t, "create", err)
	root := binding.Root
	testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(root, "main.go"), []byte("package edited\n"), 0o644))

	// Eviction before any checkpoint would lose the only copy.
	if err := mgr.EvictWorkerBranch(t.Context(), root, nil); !errors.Is(err, ErrBranchRetained) {
		t.Fatalf("unsealed eviction: %v", err)
	}
	if _, err := PublishBranchCheckpoint(t.Context(), mgr.placement.stateRoot, root); err != nil {
		testutil.FailErr(t, "publish", err)
	}
	if err := mgr.EvictWorkerBranch(t.Context(), root, nil); !errors.Is(err, ErrBranchRetained) {
		t.Fatalf("sealed eviction: %v", err)
	}
	preparePreviouslyEvictedCopy(t, mgr, root)
	rebuilt, err := mgr.RebuildRecoveredBranch(t.Context(), root)
	testutil.FailErr(t, "rebuild", err)
	if !rebuilt {
		t.Fatal("no rebuild")
	}
	raw, err := os.ReadFile(filepath.Join(root, "main.go"))
	testutil.FailErr(t, "read rebuilt", err)
	if string(raw) != "package edited\n" {
		t.Fatalf("rebuilt = %q", raw)
	}
	if present, err := adapter.HasStatManifest(enginepaths.StatManifestForBranchRoot(root)); err != nil || !present {
		t.Fatal("the rebuilt branch has no manifest")
	}
	testutil.FailErr(t, "second edit", os.WriteFile(filepath.Join(root, "kept", "untouched.go"), []byte("package changed\n"), 0o644))
	publishedID, err := PublishBranchCheckpoint(t.Context(), mgr.placement.stateRoot, root)
	testutil.FailErr(t, "publish rebuilt", err)
	if publishedID == "" {
		t.Fatal("the rebuilt view does not publish")
	}
	assertPublishedCopyKept(t, mgr, binding)
}

func TestCanceledWorkKeepsOnlyWhatChanged(t *testing.T) {
	source := materializedSource(t)
	mgr := newMaterializedManager(t, t.TempDir(), platform.NewSelector(platform.Config{}), nil)
	binding, err := mgr.CreateWorkerWorkspace(t.Context(), source, "job-cancel")
	testutil.FailErr(t, "create", err)
	testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(binding.Root, "main.go"), []byte("package edited\n"), 0o644))
	testutil.FailErr(t, "delete", os.Remove(filepath.Join(binding.Root, "gone.go")))
	_, err = mgr.RetainCanceledWork(t.Context(), "job-cancel", binding.Root, "", projectroot.RootRef{ID: projectroot.SingleRootID})
	testutil.FailErr(t, "retain", err)
	records, err := mgr.recovery.ListInterruptedRecords("job-cancel")
	testutil.FailErr(t, "list", err)
	if len(records) != 1 || records[0].UnknownScope || len(records[0].AffectedPaths) != 2 {
		t.Fatalf("records = %+v", records)
	}
	raw, err := os.ReadFile(filepath.Join(records[0].QuarantineDir, "changed", "primary", "main.go"))
	testutil.FailErr(t, "read retained", err)
	if string(raw) != "package edited\n" {
		t.Fatalf("retained = %q", raw)
	}
	if _, err := os.Stat(filepath.Join(records[0].QuarantineDir, "changed", "primary", "kept", "untouched.go")); !os.IsNotExist(err) {
		t.Fatalf("an unchanged file was retained: %v", err)
	}
	if err := mgr.DestroyWorkerWorkspace(t.Context(), binding); !errors.Is(err, ErrBranchRetained) {
		t.Fatalf("discarded an unpublished canceled branch: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(binding.Root, "main.go")); err != nil || string(got) != string(raw) {
		t.Fatalf("canceled edit = %q: %v", got, err)
	}
}

func TestOneMaterializedViewServesEveryRoot(t *testing.T) {
	primary, secondary := materializedSource(t), materializedSource(t)
	roots := []projectroot.RootRef{
		{ID: "p", Label: "primary", Path: primary, IsPrimary: true},
		{ID: "s", Label: "secondary", Path: secondary},
	}
	mgr := newMaterializedManager(t, t.TempDir(), platform.NewSelector(platform.Config{}), nil)
	binding, _, err := mgr.CreateWorkerBranch(t.Context(), roots, "p", "job-roots")
	testutil.FailErr(t, "create", err)
	if len(binding.View.Roots) != 2 {
		t.Fatalf("roots = %+v", binding.View.Roots)
	}
	dir, err := projectroot.BranchDirForID("s")
	testutil.FailErr(t, "branch dir", err)
	testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(binding.Root, dir, "main.go"), []byte("package edited\n"), 0o644))
	publishedID, err := PublishBranchCheckpoint(t.Context(), mgr.placement.stateRoot, binding.Root)
	testutil.FailErr(t, "publish", err)
	if publishedID == "" {
		t.Fatal("not handled")
	}
	storeDir, checkpointID, _ := BranchCheckpoint(binding.Root)
	store, err := checkpoint.NewStore(storeDir)
	testutil.FailErr(t, "open store", err)
	manifest, err := store.LoadManifest(checkpointID)
	testutil.FailErr(t, "load manifest", err)
	if len(manifest.Entries) != 1 || manifest.Entries[0].Path != (layeredfs.QualifiedPath{RootID: "s", Rel: "main.go"}) {
		t.Fatalf("entries = %+v", manifest.Entries)
	}
	assertPublishedCopyKept(t, mgr, binding)
}

func TestABranchWithoutAManifestKeepsItsBaselinePath(t *testing.T) {
	state := t.TempDir()
	root := filepath.Join(state, "proj", "job")
	testutil.FailErr(t, "mkdir", os.MkdirAll(root, 0o755))
	testutil.FailErr(t, "meta", WriteJobMeta(enginepaths.MetaDirForBranchRoot(root), JobMeta{
		Roots: []JobMetaRoot{{ID: "primary", Label: "primary", Path: "/project", IsPrimary: true}}, SnapshotComplete: true,
	}))
	publishedID, err := PublishBranchCheckpoint(t.Context(), state, root)
	if err != nil || publishedID != "" {
		t.Fatalf("published=%v err=%v", publishedID, err)
	}
	checkpoints, formatErr := BranchUsesCheckpoints(root)
	testutil.FailErr(t, "read folder format", formatErr)
	if checkpoints {
		t.Fatal("a retained materialized branch keeps its baseline")
	}
	if _, handled, err := viewChanges(t.Context(), root, ReviewBranch, BranchEvidence{StateRoot: state}); handled || err != nil {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
}

func TestIndexFactsCountACompletelyObservedRoot(t *testing.T) {
	source := materializedSource(t)
	project := "project-" + filepath.Base(source)
	root := sourcecatalog.Root{ID: "primary", Path: source}
	_, err := sourcecatalog.Process().Snapshot(t.Context(), project, []sourcecatalog.Root{root})
	testutil.FailErr(t, "observe", err)
	grants := withIndexFacts(t.Context(), project, []adapter.RootGrant{{RootID: "primary", SourcePath: source, IsPrimary: true}})
	if grants[0].Estimate == nil {
		t.Fatal("a settled catalog supplies no facts")
	}
	want := int64(len("package main\n") + len("package gone\n") + len("package kept\n"))
	if grants[0].Estimate.EstimatedBytes != want || grants[0].Estimate.EstimatedEntries < 3 {
		t.Fatalf("estimate = %+v", grants[0].Estimate)
	}
	if bare := withIndexFacts(t.Context(), "", []adapter.RootGrant{{RootID: "primary", SourcePath: source}}); bare[0].Estimate != nil {
		t.Fatalf("no project should mean no facts: %+v", bare[0].Estimate)
	}
}

// Damage to what the application keeps of one worker leaves the others and the start alone.
func TestDamageToOneWorkerLeavesTheOthersTheirRecovery(t *testing.T) {
	const checkpointID = "checkpoint-that-is-gone"
	for name, damage := range map[string]func(t *testing.T, root string, meta *JobMeta){
		"stat manifest": func(t *testing.T, root string, _ *JobMeta) {
			testutil.FailErr(t, "damage", os.WriteFile(enginepaths.StatManifestForBranchRoot(root), []byte("{"), 0o600))
		},
		"checkpoint": func(t *testing.T, _ string, meta *JobMeta) {
			dir := filepath.Join(meta.CheckpointStoreDir, "checkpoints", checkpointID)
			testutil.FailErr(t, "mkdir", os.MkdirAll(dir, 0o700))
			testutil.FailErr(t, "damage", os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("{"), 0o600))
		},
	} {
		t.Run(name, func(t *testing.T) {
			branches := t.TempDir()
			first := newMaterializedManager(t, branches, platform.NewSelector(platform.Config{}), nil)
			jobs := []string{"job-1", "job-2-damaged", "job-3"}
			roots := make(map[string]string, len(jobs))
			for _, job := range jobs {
				binding, err := first.CreateWorkerWorkspace(t.Context(), materializedSource(t), job)
				testutil.FailErr(t, "create", err)
				roots[job] = binding.Root
				testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(binding.Root, "main.go"), []byte("package edited\n"), 0o644))
				metaDir := enginepaths.MetaDirForBranchRoot(binding.Root)
				meta, err := LoadJobMeta(metaDir)
				testutil.FailErr(t, "load meta", err)
				meta.LastPublishedCheckpointID, meta.CheckpointStoreDir = checkpointID, t.TempDir()
				if job == "job-2-damaged" {
					damage(t, binding.Root, &meta)
				}
				testutil.FailErr(t, "write meta", WriteJobMeta(metaDir, meta))
				releaseBranchClaimState(binding.Root)
				sharedBranchViews.Delete(filepath.Clean(binding.Root))
			}

			next := newMaterializedManager(t, branches, platform.NewSelector(platform.Config{}), nil)
			_, err := next.RecoverWorkerViews(t.Context())
			testutil.FailErr(t, "startup recovery", err)
			for _, job := range jobs {
				storeDir, id, ok := BranchCheckpoint(roots[job])
				if job == "job-2-damaged" {
					if id != checkpointID {
						t.Errorf("the damaged worker names checkpoint %q, want %q as before", id, checkpointID)
					}
					continue
				}
				if _, _, err := checkpoint.OpenStoredManifest(storeDir, id); !ok || id == checkpointID || err != nil {
					t.Errorf("%s has no checkpoint after the start: %q", job, id)
				}
			}
			got, err := os.ReadFile(filepath.Join(roots["job-2-damaged"], "main.go"))
			if err != nil || string(got) != "package edited\n" {
				t.Errorf("the damaged worker's file: %q, err %v", got, err)
			}
		})
	}
}

func TestMaterializedBranchRecoveryFailsClosedOnMissingGitObjectsOrSymlinkEscape(t *testing.T) {
	source := materializedSource(t)
	gittest.InitCommit(t, source, "initial")
	branches := t.TempDir()
	first := newMaterializedManager(t, branches, platform.NewSelector(platform.Config{}), nil)
	binding, err := first.CreateWorkerWorkspace(t.Context(), source, "job-fail-closed")
	testutil.FailErr(t, "create", err)
	root := binding.Root
	testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(root, "main.go"), []byte("package edited\n"), 0o644))
	gittest.Run(t, root, "add", "main.go")
	gittest.Run(t, root, "commit", "-m", "worker commit")

	metaDir := enginepaths.MetaDirForBranchRoot(root)
	meta, err := LoadJobMeta(metaDir)
	testutil.FailErr(t, "load meta", err)
	meta.LastPublishedCheckpointID = "cp-prior-valid"
	meta.CheckpointStoreDir = filepath.Join(t.TempDir(), "missing-store")
	testutil.FailErr(t, "write meta", WriteJobMeta(metaDir, meta))

	// Remove all Git object sources (trunk, worktree .git/objects, and adapter retained stores).
	testutil.FailErr(t, "remove trunk", os.RemoveAll(source))
	testutil.FailErr(t, "remove worktree objects", os.RemoveAll(filepath.Join(root, ".git", "objects")))
	testutil.FailErr(t, "mkdir empty worktree objects", os.MkdirAll(filepath.Join(root, ".git", "objects", "info"), 0o700))
	makeAllWritable := func(dir string) {
		_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, wErr error) error {
			if wErr == nil {
				_ = os.Chmod(p, 0o700)
			}
			return nil
		})
	}
	makeAllWritable(filepath.Join(branches, adapterRuntimeDirName))
	testutil.FailErr(t, "remove adapter runtime stores", os.RemoveAll(filepath.Join(branches, adapterRuntimeDirName)))

	releaseBranchClaimState(root)
	sharedBranchViews.Delete(filepath.Clean(root))
	next := newMaterializedManager(t, branches, platform.NewSelector(platform.Config{}), nil)
	_, err = next.RecoverWorkerViews(t.Context())
	testutil.FailErr(t, "startup recovery", err)
	var unreadable *BranchUnreadableError
	if _, err := PublishBranchCheckpoint(t.Context(), next.placement.stateRoot, root); !errors.Is(err, recovery.ErrIncompleteCheckpoint) || !errors.As(err, &unreadable) || unreadable.Root != root {
		t.Fatalf("publishing with missing Git objects: err = %v, want ErrIncompleteCheckpoint naming %s", err, root)
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := PublishBranchCheckpoint(ended, next.placement.stateRoot, root); err == nil || errors.As(err, &unreadable) {
		t.Fatalf("a call that ended says the worker's files cannot be read back: %v", err)
	}
	afterMeta, err := LoadJobMeta(metaDir)
	testutil.FailErr(t, "reload meta", err)
	if afterMeta.LastPublishedCheckpointID != "cp-prior-valid" {
		t.Fatalf("failed recovery wiped LastPublishedCheckpointID: got %q, want cp-prior-valid", afterMeta.LastPublishedCheckpointID)
	}

	for _, rel := range []string{"../escape", "linked"} {
		if rel == "linked" {
			testutil.FailErr(t, "link worktree", os.Symlink(t.TempDir(), filepath.Join(root, rel)))
		}
		if _, err := confinedWorktree(root, root, rel); !errors.Is(err, recovery.ErrIncompleteCheckpoint) {
			t.Fatalf("worktree %s: %v, want ErrIncompleteCheckpoint", rel, err)
		}
	}
}

func TestReleaseNeedsCompleteRepository(t *testing.T) {
	for _, name := range []string{"index.lock", "refs/heads/main.lock", "HEAD.lock", "packed-refs.lock", "HEAD"} {
		t.Run(name, func(t *testing.T) {
			source := materializedSource(t)
			gittest.InitCommit(t, source, "initial")
			mgr := newMaterializedManager(t, t.TempDir(), platform.NewSelector(platform.Config{}), nil)
			binding, err := mgr.CreateWorkerWorkspace(t.Context(), source, "job-release")
			testutil.FailErr(t, "create", err)
			root := binding.Root
			path := filepath.Join(root, ".git", name)
			head := filepath.Join(root, ".git", "HEAD")
			original, err := os.ReadFile(head)
			testutil.FailErr(t, "read HEAD", err)
			if name == "HEAD" {
				testutil.FailErr(t, "remove HEAD", os.Remove(head))
			} else {
				testutil.FailErr(t, "lock", os.WriteFile(path, []byte("unfinished"), 0o600))
			}
			evidence := BranchEvidence{StateRoot: mgr.placement.stateRoot}
			_, err = InspectBranch(t.Context(), root, ReleaseSavedBranch, evidence)
			if !errors.Is(err, privategit.ErrUnstableRepository) {
				t.Fatalf("expected refusal from repository inspection, got %v", err)
			}
			meta, err := ReadBranchMeta(mgr.placement.stateRoot, root)
			testutil.FailErr(t, "read release", err)
			if meta.Release != nil {
				t.Fatal("recorded release")
			}
			if name == "HEAD" {
				if _, err := os.Lstat(head); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("missing HEAD changed: %v", err)
				}
				testutil.FailErr(t, "restore HEAD", os.WriteFile(head, original, 0o600))
			} else {
				if data, err := os.ReadFile(path); err != nil || string(data) != "unfinished" {
					t.Fatalf("lock changed: %q, %v", data, err)
				}
				testutil.FailErr(t, "unlock", os.Remove(path))
			}
			_, err = InspectBranch(t.Context(), root, ReleaseSavedBranch, evidence)
			testutil.FailErr(t, "release complete repository", err)
		})
	}
}
