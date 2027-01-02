package upgradefixture

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/harnessfixture"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerFixtureReconstructsAfterOriginalWorkspaceRemoval(t *testing.T) {
	dataDir, root := t.TempDir(), t.TempDir()
	database := testdbfixture.OpenPath(t, filepath.Join(dataDir, "store.db"))
	projects := project.NewSQLRegistry(database)
	testutil.FailErr(t, "write baseline", os.WriteFile(filepath.Join(root, "README.md"), []byte("base\n"), 0o600))
	attached, err := projects.Create(t.Context(), project.CreateParams{Roots: []project.AttachRootParams{{Path: root}}})
	testutil.FailErr(t, "attach fixture project", err)
	sessions := store.NewSQL(database)
	parent, err := sessions.Sessions.Create(t.Context(), api.CreateSessionRequest{WorkspaceRootID: attached.Roots[0].ID}, attached.ID)
	testutil.FailErr(t, "create fixture session", err)
	services := worker.NewSQLServices(database, 2)
	queue := services.Queue
	queue.Branches.SetBaselineStore(sourceledger.New(database, filepath.Join(dataDir, "source-content"), sourceledger.Timing{}).Baselines)
	queue.Branches.SetProjectStore(projects)
	rootDir := enginepaths.WorkerRecoveryRootUnder(dataDir)
	installed := filepath.Join(rootDir, "checkpoints")
	checkpoints, err := checkpoint.NewStore(installed)
	testutil.FailErr(t, "open checkpoint store", err)
	coordinator, err := recovery.NewCoordinator(recovery.CoordinatorConfig{
		RootDir: filepath.Join(rootDir, "state"), CheckpointStore: checkpoints,
	})
	testutil.FailErr(t, "open worker recovery", err)
	manager := workspace.NewManager(enginepaths.WorkerBranchesRootUnder(dataDir), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	queue.Branches.SetWorkerWorkspaceManager(manager.WithRecovery(coordinator))
	prepared, err := harnessfixture.Prepare(t.Context(), queue, services.Tasks, queue.Branches, workerrecords.New(database), sessions.Sessions, parent, attached.Roots[0], sessions.Transcript, harnessfixture.Setup{
		Overlays: []harnessfixture.Overlay{{Label: "Retained history", Files: map[string]string{"README.md": "changed\n", "new.txt": "new\n"}}},
	}, nil)
	testutil.FailErr(t, "complete fixture worker", err)
	evidence := WorkerEvidence{JobID: prepared.Overlays[0].JobID, ParentSessionID: parent.ID, ChildSessionID: prepared.Overlays[0].ChildSessionID, Baseline: map[string]string{"README.md": digest([]byte("base\n"))}, Overlay: map[string]string{"README.md": digest([]byte("changed\n")), "new.txt": digest([]byte("new\n"))}}
	task, ok := services.Tasks.Get(evidence.JobID)
	if !ok {
		t.Fatal("completed worker missing")
	}
	testutil.FailErr(t, "remove original external project", os.RemoveAll(root))
	testutil.FailErr(t, "remove rebuildable branch tree", os.RemoveAll(task.WorkspaceRoot))
	readOnly, err := db.OpenReadOnly(t.Context(), filepath.Join(dataDir, "store.db"))
	testutil.FailErr(t, "open read-only verification database", err)
	defer func() { _ = readOnly.Close() }()
	verify := func() error {
		return VerifyWorkerHistory(t.Context(), readOnly, dataDir, attached.ID, evidence)
	}
	testutil.FailErr(t, "reconstruct retained worker", verify())
	meta, err := workspace.ReadBranchMeta(dataDir, task.WorkspaceRoot)
	testutil.FailErr(t, "read publication", err)
	if meta.LastPublishedCheckpointID == "" || meta.LastPublishedCheckpointDigest == "" {
		t.Fatal("worker did not publish a checkpoint with its digest")
	}
	if meta.CheckpointStoreDir != installed {
		t.Fatalf("unexpected fixture store %q", meta.CheckpointStoreDir)
	}
	original := filepath.Join(t.TempDir(), "original")
	meta.CheckpointStoreDir = original
	dir := enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot)
	testutil.FailErr(t, "record source location", workspace.WriteJobMeta(dir, meta))
	testutil.FailErr(t, "leave only the original", os.Rename(installed, original))
	if err := verify(); !errors.Is(err, checkpoint.ErrCheckpointNotFound) {
		t.Errorf("missing restored checkpoint with healthy original: %v", err)
	}
	if _, err := os.Lstat(installed); !os.IsNotExist(err) {
		t.Fatalf("verification created the absent store: %v", err)
	}
	testutil.FailErr(t, "restore checkpoint without original", os.Rename(original, installed))
	if err := verify(); err != nil {
		t.Errorf("verify restored checkpoint without original: %v", err)
	}
	if _, err := os.Lstat(original); !os.IsNotExist(err) {
		t.Errorf("verification wrote to the original location: %v", err)
	}
	correct := meta.LastPublishedCheckpointDigest
	meta.LastPublishedCheckpointDigest = digest([]byte("a different publication"))
	testutil.FailErr(t, "replace expected digest", workspace.WriteJobMeta(dir, meta))
	if err := verify(); !errors.Is(err, checkpoint.ErrContentChanged) {
		t.Errorf("wrong restored checkpoint digest: %v", err)
	}
	meta.LastPublishedCheckpointDigest = correct
	testutil.FailErr(t, "restore expected digest", workspace.WriteJobMeta(dir, meta))
	expected := evidence.Overlay["new.txt"]
	evidence.Overlay["new.txt"] = digest([]byte("wrong\n"))
	if err := verify(); err == nil {
		t.Fatal("changed semantic expectation passed")
	}
	evidence.Overlay["new.txt"] = expected
	testutil.FailErr(t, "remove worker record", os.Rename(dir, filepath.Join(t.TempDir(), "record")))
	if err := verify(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing worker record: %v", err)
	}
}

type earlierFormatBranches struct{ *workspace.Manager }

func (e earlierFormatBranches) CreateWorkerBranch(_ context.Context, roots []projectroot.RootRef, _, jobID string) (*workspace.Binding, workspace.SandboxLayout, error) {
	root := filepath.Join(e.BranchBase(), enginepaths.ProjectKey(roots[0].Path), jobID)
	if err := os.MkdirAll(root, 0o750); err != nil {
		return nil, workspace.SandboxLayout{}, err
	}
	if err := filepath.WalkDir(roots[0].Path, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(roots[0].Path, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(root, rel), 0o750)
		}
		if d.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(target, filepath.Join(root, rel))
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(root, rel), raw, 0o644)
	}); err != nil {
		return nil, workspace.SandboxLayout{}, err
	}
	meta := workspace.JobMeta{SnapshotComplete: true}
	for _, r := range roots {
		meta.Roots = append(meta.Roots, workspace.JobMetaRoot{ID: r.ID, Path: r.Path, Label: r.Label, IsPrimary: r.IsPrimary})
	}
	if err := workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(root), meta); err != nil {
		return nil, workspace.SandboxLayout{}, err
	}
	return &workspace.Binding{ID: jobID, Root: root}, workspace.SandboxLayout{Roots: roots}, nil
}

func TestWorkerFixtureReconstructsWithoutPublication(t *testing.T) {
	dataDir, root := t.TempDir(), t.TempDir()
	database := testdbfixture.OpenPath(t, filepath.Join(dataDir, "store.db"))
	projects := project.NewSQLRegistry(database)
	testutil.FailErr(t, "write baseline", os.WriteFile(filepath.Join(root, "README.md"), []byte("base\n"), 0o600))
	attached, err := projects.Create(t.Context(), project.CreateParams{Roots: []project.AttachRootParams{{Path: root}}})
	testutil.FailErr(t, "attach fixture project", err)
	sessions := store.NewSQL(database)
	parent, err := sessions.Sessions.Create(t.Context(), api.CreateSessionRequest{WorkspaceRootID: attached.Roots[0].ID}, attached.ID)
	testutil.FailErr(t, "create fixture session", err)
	services := worker.NewSQLServices(database, 2)
	queue := services.Queue
	queue.Branches.SetBaselineStore(sourceledger.New(database, filepath.Join(dataDir, "source-content"), sourceledger.Timing{}).Baselines)
	queue.Branches.SetProjectStore(projects)
	manager := workspace.NewManager(enginepaths.WorkerBranchesRootUnder(dataDir), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	queue.Branches.SetWorkerWorkspaceManager(earlierFormatBranches{manager})
	prepared, err := harnessfixture.Prepare(t.Context(), queue, services.Tasks, queue.Branches, workerrecords.New(database), sessions.Sessions, parent, attached.Roots[0], sessions.Transcript, harnessfixture.Setup{
		Overlays: []harnessfixture.Overlay{{Label: "Retained legacy history", Files: map[string]string{"README.md": "changed\n", "new.txt": "new\n"}}},
	}, nil)
	testutil.FailErr(t, "complete legacy fixture worker", err)
	evidence := WorkerEvidence{
		JobID:           prepared.Overlays[0].JobID,
		ParentSessionID: parent.ID,
		ChildSessionID:  prepared.Overlays[0].ChildSessionID,
		Baseline:        map[string]string{"README.md": digest([]byte("base\n"))},
		Overlay:         map[string]string{"README.md": digest([]byte("changed\n")), "new.txt": digest([]byte("new\n"))},
	}
	task, ok := services.Tasks.Get(evidence.JobID)
	if !ok {
		t.Fatal("completed legacy worker missing")
	}
	meta, err := workspace.ReadBranchMeta(dataDir, task.WorkspaceRoot)
	testutil.FailErr(t, "read legacy worker meta", err)
	if meta.LastPublishedCheckpointID != "" {
		t.Fatalf("legacy worker unexpectedly published checkpoint %q", meta.LastPublishedCheckpointID)
	}
	if task.WorkspaceBaselinePath == "" || task.WorkspaceOverlayPath == "" {
		t.Fatalf("legacy worker missing baseline/overlay paths: baseline=%q overlay=%q", task.WorkspaceBaselinePath, task.WorkspaceOverlayPath)
	}
	testutil.FailErr(t, "remove original external project", os.RemoveAll(root))
	testutil.FailErr(t, "remove rebuildable branch tree", os.RemoveAll(task.WorkspaceRoot))
	readOnly, err := db.OpenReadOnly(t.Context(), filepath.Join(dataDir, "store.db"))
	testutil.FailErr(t, "open read-only verification database", err)
	defer func() { _ = readOnly.Close() }()
	verify := func() error {
		return VerifyWorkerHistory(t.Context(), readOnly, dataDir, attached.ID, evidence)
	}
	testutil.FailErr(t, "reconstruct retained legacy worker", verify())

	expectedOverlay := evidence.Overlay["new.txt"]
	evidence.Overlay["new.txt"] = digest([]byte("wrong\n"))
	if err := verify(); err == nil {
		t.Fatal("changed legacy overlay expectation passed")
	}
	evidence.Overlay["new.txt"] = expectedOverlay

	expectedBaseline := evidence.Baseline["README.md"]
	evidence.Baseline["README.md"] = digest([]byte("wrong\n"))
	if err := verify(); err == nil {
		t.Fatal("changed legacy baseline expectation passed")
	}
	evidence.Baseline["README.md"] = expectedBaseline

	testutil.FailErr(t, "remove legacy overlay manifest", os.Rename(task.WorkspaceOverlayPath, filepath.Join(t.TempDir(), "overlay")))
	if err := verify(); err == nil {
		t.Fatal("missing legacy overlay manifest passed")
	}
}
