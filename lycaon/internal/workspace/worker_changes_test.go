package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestComputeWorkerTreeChangesUnsupportedAndHelpers(t *testing.T) {
	unregistered := t.TempDir()
	_, err := ComputeWorkerTreeChanges(t.Context(), "", unregistered, []projectroot.RootRef{{ID: "r1", Label: "repo", Path: unregistered, IsPrimary: true}})
	var unreadable *BranchUnreadableError
	if !errors.As(err, &unreadable) || unreadable.Root != unregistered || errors.Is(err, ErrWorkerTreeChangesUnsupported) {
		t.Fatalf("missing worker record: %v", err)
	}
	state := t.TempDir()
	root := filepath.Join(state, "proj", "job")
	testutil.FailErr(t, "create legacy worker", os.MkdirAll(root, 0o750))
	testutil.FailErr(t, "record legacy worker", WriteJobMeta(enginepaths.MetaDirForBranchRoot(root), JobMeta{
		Roots: []JobMetaRoot{{ID: "r1", Label: "repo", Path: unregistered, IsPrimary: true}}, SnapshotComplete: true,
	}))
	if _, err := ComputeWorkerTreeChanges(t.Context(), state, root, []projectroot.RootRef{{ID: "r1", Label: "repo", Path: unregistered, IsPrimary: true}}); !errors.Is(err, ErrWorkerTreeChangesUnsupported) {
		t.Fatalf("worker with a separate baseline: %v", err)
	}

	// cleanWorkerRel edge cases.
	for in, want := range map[string]string{
		"":              "",
		"   ":           "   ",
		".":             "",
		"/":             "",
		"..":            "",
		"../escape.txt": "",
		"/src/a.go":     "src/a.go",
		"src/./b.go":    "src/b.go",
	} {
		if got := cleanWorkerRel(in); got != want {
			t.Errorf("cleanWorkerRel(%q) = %q, want %q", in, got, want)
		}
	}

	// formatRenamedFrom edge cases (nil, empty, same root, cross root).
	roots := []projectroot.RootRef{
		{ID: "r1", Label: "primary", Path: "/p1", IsPrimary: true},
		{ID: "r2", Label: "secondary", Path: "/p2", IsPrimary: false},
	}
	if got := formatRenamedFrom(roots, "r1", nil); got != "" {
		t.Errorf("formatRenamedFrom(nil) = %q, want empty", got)
	}
	if got := formatRenamedFrom(roots, "r1", &layeredfs.QualifiedPath{RootID: "r1", Rel: "."}); got != "" {
		t.Errorf("formatRenamedFrom(dot) = %q, want empty", got)
	}
	if got := formatRenamedFrom(roots, "r1", &layeredfs.QualifiedPath{RootID: "r1", Rel: "src/old.go"}); got != "src/old.go" {
		t.Errorf("formatRenamedFrom(same root) = %q, want src/old.go", got)
	}
	if got := formatRenamedFrom(roots, "r1", &layeredfs.QualifiedPath{RootID: "r2", Rel: "lib/old.go"}); got != "@secondary/lib/old.go" {
		t.Errorf("formatRenamedFrom(cross root) = %q, want @secondary/lib/old.go", got)
	}
}

func TestComputeWorkerTreeChangesMaterializedBranch(t *testing.T) {
	state, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve state", err)
	t.Setenv("LYCAON_CONFIG_DIR", state)

	source := t.TempDir()
	for name, body := range map[string]string{
		"edit.txt": "before\n",
		"gone.txt": "gone\n",
		"kept.txt": "kept\n",
	} {
		testutil.FailErr(t, "seed "+name, os.WriteFile(filepath.Join(source, name), []byte(body), 0o644))
	}

	mgr := NewManager(enginepaths.WorkerBranchesRootUnder(state), platform.NewSelector(platform.Config{}), Filesystem{})
	binding, err := mgr.CreateWorkerWorkspace(context.Background(), source, "job-worker-changes")
	testutil.FailErr(t, "create materialized branch", err)
	t.Cleanup(func() { _ = mgr.DestroyWorkerWorkspace(context.Background(), binding) })

	rootID := "primary"
	if binding.View != nil && len(binding.View.Roots) > 0 && binding.View.Roots[0].RootID != "" {
		rootID = binding.View.Roots[0].RootID
	}
	roots := []projectroot.RootRef{{ID: rootID, Label: "primary", Path: binding.Root, IsPrimary: true}}

	// 1. Clean branch reports zero files and zero deletions.
	beforeCalls := workerChangedPathsCalls.Load()
	cleanSet, err := ComputeWorkerTreeChanges(t.Context(), state, binding.Root, roots)
	testutil.FailErr(t, "clean changes", err)
	if len(cleanSet.Files) != 0 || cleanSet.Deleted != 0 || cleanSet.UnmappedChanges != 0 {
		t.Fatalf("clean materialized branch = %+v, want empty", cleanSet)
	}
	if workerChangedPathsCalls.Load() <= beforeCalls {
		t.Fatal("expected ChangedPathsCalls counter to increment")
	}

	// 2. Edit, add, delete, and create a directory (directories must never be marked).
	testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(binding.Root, "edit.txt"), []byte("after\n"), 0o644))
	testutil.FailErr(t, "add", os.WriteFile(filepath.Join(binding.Root, "new.txt"), []byte("new\n"), 0o644))
	testutil.FailErr(t, "delete", os.Remove(filepath.Join(binding.Root, "gone.txt")))
	testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(binding.Root, "empty-dir"), 0o755))

	set, err := ComputeWorkerTreeChanges(t.Context(), state, binding.Root, roots)
	testutil.FailErr(t, "mutated changes", err)
	if set.Deleted != 1 || set.UnmappedChanges != 0 {
		t.Fatalf("mutated summary: deleted=%d unmapped=%d, want deleted=1 unmapped=0 (files=%+v)", set.Deleted, set.UnmappedChanges, set.Files)
	}
	if len(set.Files) != 2 ||
		set.Files[0] != (WorkerFileChange{RootID: rootID, Path: "edit.txt", Kind: WorkerChangeChanged}) ||
		set.Files[1] != (WorkerFileChange{RootID: rootID, Path: "new.txt", Kind: WorkerChangeChanged}) {
		t.Fatalf("mutated files = %+v, want edit.txt and new.txt as changed", set.Files)
	}

	// 3. Unmapped root IDs are counted in UnmappedChanges rather than guessed.
	unmappedRoots := []projectroot.RootRef{{ID: "other-root", Label: "other", Path: binding.Root, IsPrimary: true}}
	unmappedSet, err := ComputeWorkerTreeChanges(t.Context(), state, binding.Root, unmappedRoots)
	testutil.FailErr(t, "unmapped changes", err)
	if len(unmappedSet.Files) != 0 || unmappedSet.UnmappedChanges == 0 {
		t.Fatalf("unmapped set = %+v, want 0 files and unmapped_changes > 0", unmappedSet)
	}
}

func TestComputeWorkerTreeChangesLayeredConsumerBranch(t *testing.T) {
	trunk := t.TempDir()
	for name, body := range map[string]string{
		"edit.txt":     "before\n",
		"gone.txt":     "gone\n",
		"move_src.txt": "moved body\n",
	} {
		testutil.FailErr(t, "seed "+name, os.WriteFile(filepath.Join(trunk, name), []byte(body), 0o644))
	}

	branchRoot := t.TempDir()
	cleanRoot, err := cleanBranchRoot(branchRoot)
	testutil.FailErr(t, "clean branch root", err)

	const rootID = "r1"
	spec := []layeredfs.RootSpec{{ID: rootID, Label: "primary", TrunkPath: trunk, IsPrimary: true}}
	core, err := layeredfs.New(layeredfs.Config{ViewID: "view-layered-changes", BackingDir: t.TempDir(), Roots: spec})
	testutil.FailErr(t, "new core", err)
	t.Cleanup(func() { _ = core.ReleaseView() })

	eng, err := consumer.NewEngine(consumer.EngineConfig{
		ViewID:           "view-layered-changes",
		Roots:            spec,
		MountedRootPaths: map[string]string{rootID: cleanRoot},
		BackingDir:       t.TempDir(),
		Core:             core,
	})
	testutil.FailErr(t, "new consumer engine", err)
	consumer.RegisterBranchEngine(cleanRoot, eng)
	t.Cleanup(func() { consumer.UnregisterEngine(eng) })

	sharedBranchViews.Store(cleanRoot, branchViewState{
		views: []*adapter.PreparedView{{ViewID: "view-layered-changes", Core: core}},
	})
	t.Cleanup(func() { sharedBranchViews.Delete(cleanRoot) })

	// Perform layered mutations: added, modified, deleted (base), ephemeral create+delete, renamed, and directory.
	added := []string{"added.txt", " ", "z", " z", "z "}
	for _, name := range added {
		_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: rootID, Rel: name}, []byte(name+"\n"), 0o644)
		testutil.FailErr(t, "write added", err)
	}
	_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: rootID, Rel: "edit.txt"}, []byte("after\n"), 0o644)
	testutil.FailErr(t, "write edit", err)
	testutil.FailErr(t, "unlink gone", core.Unlink(layeredfs.QualifiedPath{RootID: rootID, Rel: "gone.txt"}, false))
	_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: rootID, Rel: "ephemeral.txt"}, []byte("tmp\n"), 0o644)
	testutil.FailErr(t, "write ephemeral", err)
	testutil.FailErr(t, "unlink ephemeral", core.Unlink(layeredfs.QualifiedPath{RootID: rootID, Rel: "ephemeral.txt"}, false))
	testutil.FailErr(t, "rename", core.Rename(
		layeredfs.QualifiedPath{RootID: rootID, Rel: "move_src.txt"},
		layeredfs.QualifiedPath{RootID: rootID, Rel: "move_dst.txt"},
	))
	_, err = core.Mkdir(layeredfs.QualifiedPath{RootID: rootID, Rel: "newdir"}, 0o755)
	testutil.FailErr(t, "mkdir", err)

	roots := []projectroot.RootRef{{ID: rootID, Label: "primary", Path: cleanRoot, IsPrimary: true}}
	beforeDiv := workerDivergenceCalls.Load()
	set, err := ComputeWorkerTreeChanges(t.Context(), "", cleanRoot, roots)
	testutil.FailErr(t, "layered changes", err)
	if workerDivergenceCalls.Load() <= beforeDiv {
		t.Fatal("expected ComputeDivergenceCalls counter to increment")
	}
	if set.Deleted != 1 || set.UnmappedChanges != 0 {
		t.Fatalf("layered summary: deleted=%d unmapped=%d, want deleted=1 unmapped=0 (files=%+v)", set.Deleted, set.UnmappedChanges, set.Files)
	}
	byPath := make(map[string]WorkerFileChange, len(set.Files))
	for _, f := range set.Files {
		if _, ok := byPath[f.Path]; ok {
			t.Fatalf("repeated change for %q", f.Path)
		}
		byPath[f.Path] = f
	}
	for _, name := range added {
		if got := byPath[name]; got.Kind != WorkerChangeAdded || got.RootID != rootID {
			t.Fatalf("%q = %+v, want added in %s", name, got, rootID)
		}
	}
	if got := byPath["edit.txt"]; got.Kind != WorkerChangeChanged {
		t.Fatalf("edit.txt = %+v, want changed", got)
	}
	if got := byPath["move_dst.txt"]; got.Kind != WorkerChangeRenamed || got.RenamedFrom != "move_src.txt" {
		t.Fatalf("move_dst.txt = %+v, want renamed from move_src.txt", got)
	}
	if _, hasDir := byPath["newdir"]; hasDir {
		t.Fatalf("directory newdir must never be marked as a changed file: %+v", set.Files)
	}

	// Unmapped root IDs on layered branch are counted in UnmappedChanges.
	unmapped, err := ComputeWorkerTreeChanges(t.Context(), "", cleanRoot, []projectroot.RootRef{{ID: "other", Label: "other", Path: cleanRoot, IsPrimary: true}})
	testutil.FailErr(t, "layered unmapped", err)
	if len(unmapped.Files) != 0 || unmapped.UnmappedChanges == 0 {
		t.Fatalf("layered unmapped = %+v, want 0 files and unmapped_changes > 0", unmapped)
	}
}
