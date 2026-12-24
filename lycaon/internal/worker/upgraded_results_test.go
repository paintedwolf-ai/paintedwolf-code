package worker

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// releasedResult is a finished write job in a store of release 1.0.2, with its
// changes still open. Every job had a branch of its own.
type releasedResult struct {
	id, child, base string
	writes          map[string]string
	unsealed        bool
}

type upgradedFixture struct {
	db      *db.Store
	queue   *SQLQueue
	records *workerrecords.Store
	ops     *workerops.Service
	merge   *MergeService
	source  string
	coord   workerrecords.Actor
}

const releasedAt = "2026-01-01T00:00:00Z"

// newUpgradedFixture seeds a 1.0.2 store with results, upgrades it and starts
// the worker services on it.
func newUpgradedFixture(t *testing.T, results ...releasedResult) *upgradedFixture {
	t.Helper()
	dataDir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve data directory", err)
	source, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve source", err)
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(source, "main.go"), []byte("package main\n"), 0o644))

	path := filepath.Join(dataDir, "store.db")
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "upgrade-corpus", "1.0.2", "store.db"))
	testutil.FailErr(t, "read released store", err)
	testutil.FailErr(t, "copy released store", os.WriteFile(path, raw, 0o600))
	released, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open released store", err)
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := released.ExecContext(t.Context(), query, args...)
		testutil.FailErr(t, "seed released store", err)
	}
	exec(`INSERT INTO projects(id, last_opened_at, created_at) VALUES('project', ?, ?)`, releasedAt, releasedAt)
	exec(`INSERT INTO project_roots(id, project_id, path, label, is_primary, added_at) VALUES('root', 'project', ?, 'root', 1, ?)`, source, releasedAt)
	session := `INSERT INTO sessions(id, project_id, owner_person_id, posture, parent_session_id, agent_type, created_at, activity_at, updated_at)
		VALUES(?, 'project', (SELECT id FROM people WHERE role = 'owner'), 'build', ?, ?, ?, ?, ?)`
	exec(session, "coord", nil, nil, releasedAt, releasedAt, releasedAt)
	roots := []projectroot.RootRef{{ID: "root", Label: "root", Path: source, IsPrimary: true}}
	baselines := workspacebaseline.New(released, sourceblob.New(filepath.Join(dataDir, enginepaths.SourceContentDirName)), filepath.Join(dataDir, enginepaths.WorkerBaselinesDirName))
	seen := map[string]bool{}
	branches := map[string]string{}
	for _, r := range results {
		if !seen[r.child] {
			seen[r.child] = true
			exec(session, r.child, "coord", "implementer", releasedAt, releasedAt, releasedAt)
		}
		branch := filepath.Join(dataDir, enginepaths.WorkerBranchesDirName, r.id)
		branches[r.id] = branch
		started := source
		if r.base != "" {
			started = branches[r.base]
		}
		testutil.FailErr(t, "copy branch", os.CopyFS(branch, os.DirFS(started)))
		testbaseline.RecordBranch(t, "root", source, branch)
		scope, err := json.Marshal(api.TaskScope{Mode: api.TaskScopeModeWrite, BaseOverlayID: r.base})
		testutil.FailErr(t, "encode scope", err)
		exec(`INSERT INTO worker_jobs(id, project_id, workspace_root_id, workspace_path, parent_session_id, child_session_id, agent_type, status, prompt, brief, scope_json, created_at, completed_at, workspace_relpath, merge_status)
			VALUES(?, 'project', 'root', ?, 'coord', ?, 'implementer', 'complete', 'fix', 'fix', ?, ?, ?, ?, 'pending')`,
			r.id, source, r.child, string(scope), releasedAt, releasedAt, enginepaths.WorkerBranchesDirName+"/"+r.id)
		exec(`INSERT INTO worker_results(id, worker_job_id, status, created_at) VALUES(?, ?, 'complete', ?)`, "result-"+r.id, r.id, releasedAt)
		baseline, err := baselines.Capture(t.Context(), r.id, workspacebaseline.Branch(roots, branch))
		testutil.FailErr(t, "capture baseline", err)
		for name, content := range r.writes {
			testutil.FailErr(t, "edit branch", os.WriteFile(filepath.Join(branch, name), []byte(content), 0o644))
		}
		if r.unsealed {
			continue
		}
		overlay, err := baselines.CaptureOverlay(t.Context(), r.id, baseline, roots, branch)
		testutil.FailErr(t, "capture overlay", err)
		baselineID, err := workspacebaseline.ID(baseline)
		testutil.FailErr(t, "baseline id", err)
		overlayID, err := workspacebaseline.ID(overlay.Path)
		testutil.FailErr(t, "overlay id", err)
		exec(`UPDATE worker_jobs SET workspace_baseline_id = ?, workspace_overlay_id = ? WHERE id = ?`, baselineID, overlayID, r.id)
	}
	testutil.FailErr(t, "close released store", released.Close())
	testutil.FailErr(t, "upgrade released store", db.UpgradeStaged(t.Context(), path))

	f := &upgradedFixture{db: testdbfixture.OpenPath(t, path), source: source,
		coord: workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}}
	services := NewSQLServices(f.db, 4)
	f.queue = services.Queue
	f.records = workerrecords.New(f.db)
	manager := workspace.NewManager(filepath.Join(dataDir, enginepaths.WorkerBranchesDirName), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	coordinator, err := manager.CheckpointCoordinator()
	testutil.FailErr(t, "coordinator", err)
	f.queue.Branches.SetBaselineStore(workspacebaseline.New(f.db, sourceblob.New(filepath.Join(dataDir, enginepaths.SourceContentDirName)), filepath.Join(dataDir, enginepaths.WorkerBaselinesDirName)))
	f.queue.Branches.SetWorkerWorkspaceManager(manager)
	f.queue.Branches.SetWorkerLanes(&WorkerLanes{
		Lanes: workerlane.New(manager, f.records), Records: f.records, State: workerlane.NewM14State(f.queue), Checkpoints: coordinator,
	})
	f.ops = &workerops.Service{Reader: workerops.Reader{Records: f.records, Jobs: f.queue}, StoredCheckpoint: f.queue.Branches.StoredCheckpoint}
	f.merge = &MergeService{Queue: f.queue, Branches: f.queue.Branches, Store: services.Promotions, DataDir: dataDir, Workspace: manager}
	return f
}

func (f *upgradedFixture) worker(t *testing.T, child string) workerrecords.Worker {
	t.Helper()
	workers, err := f.records.Workers(t.Context(), f.coord)
	testutil.FailErr(t, "list workers", err)
	for _, w := range workers {
		if w.ChildSessionID == child {
			return w
		}
	}
	t.Fatalf("no worker for %s", child)
	return workerrecords.Worker{}
}

func (f *upgradedFixture) enqueue(t *testing.T, id, child, base string) {
	t.Helper()
	_, err := f.queue.Enqueue(t.Context(), api.WorkerTask{ID: id, ProjectID: "project", ParentSessionID: "coord", ChildSessionID: child,
		WorkspacePath: f.source, WorkspaceRootID: "root", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, BaseOverlayID: base},
		AgentType: "implementer", Prompt: "continue", Brief: "continue",
	})
	testutil.FailErr(t, "enqueue", err)
}

// sendBack starts another round of the worker that ran in child.
func (f *upgradedFixture) sendBack(t *testing.T, child, id string) (*api.WorkerTask, error) {
	t.Helper()
	f.enqueue(t, id, child, "")
	_, err := f.records.StartRound(t.Context(), f.coord, workerrecords.Op{ID: "start-" + id}, f.worker(t, child).ID,
		workerrecords.RoundStart{JobID: id, ExecutionTarget: "local", Instruction: "continue"})
	testutil.FailErr(t, "start round", err)
	return f.claim(t, id)
}

// stack starts a new worker on base's result.
func (f *upgradedFixture) stack(t *testing.T, id, base string) (*api.WorkerTask, error) {
	t.Helper()
	f.enqueue(t, id, "", base)
	w, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-" + id}, workerrecords.WorkerSpec{Name: id, AgentType: "implementer", ScopeMode: "write"})
	testutil.FailErr(t, "create worker", err)
	_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-" + id}, w.WorkerID, workerrecords.RoundSpec{JobID: id, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit round", err)
	return f.claim(t, id)
}

func (f *upgradedFixture) claim(t *testing.T, id string) (*api.WorkerTask, error) {
	t.Helper()
	next, err := f.queue.ClaimNext(t.Context(), ClaimRequest{ProjectID: "project", ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim next", err)
	if next == nil || next.ID != id {
		t.Fatalf("claimed %+v, want %s", next, id)
	}
	return f.queue.Branches.ClaimWorkerBranch(t.Context(), id)
}

func assertStartsWith(t *testing.T, task *api.WorkerTask, err error, want map[string]string) {
	t.Helper()
	testutil.FailErr(t, "claim branch", err)
	for name, content := range want {
		assertFileHolds(t, filepath.Join(task.WorkspaceRoot, name), content)
	}
}

func assertRefused(t *testing.T, f *upgradedFixture, id string, err, want error) {
	t.Helper()
	if !errors.Is(err, ErrWorkerBranchClaimFailed) || !errors.Is(err, want) {
		t.Fatalf("claim = %v, want %v", err, want)
	}
	if task, ok := f.queue.Get(id); !ok || task.WorkspaceRoot != "" {
		t.Fatalf("a refused claim left a workspace: %+v", task)
	}
}

func TestUpgradedResultsReachTheWorkersThatBuildOnThem(t *testing.T) {
	change := map[string]string{"main.go": "package changed\n"}
	first := releasedResult{id: "first", child: "child", writes: change}

	t.Run("the worker is sent back", func(t *testing.T) {
		f := newUpgradedFixture(t, first)
		snap, err := f.ops.Reader.Read(t.Context(), f.coord, f.worker(t, "child"))
		testutil.FailErr(t, "read worker", err)
		if !snap.Facts.OpenChanges {
			t.Fatal("the upgraded worker shows no open changes")
		}
		task, err := f.sendBack(t, "child", "second")
		assertStartsWith(t, task, err, change)
	})
	t.Run("another worker builds on it", func(t *testing.T) {
		f := newUpgradedFixture(t, first)
		task, err := f.stack(t, "stacked", "first")
		assertStartsWith(t, task, err, change)
	})
	t.Run("a reviewer reads it", func(t *testing.T) {
		f := newUpgradedFixture(t, first)
		subject, err := f.ops.Review(t.Context(), f.coord, "result-first")
		testutil.FailErr(t, "review", err)
		round, ok, err := f.records.RoundByJob(t.Context(), "first")
		again, againErr := f.ops.Review(t.Context(), f.coord, "result-first")
		if err != nil || againErr != nil || !ok || subject.CheckpointID == "" || again.CheckpointID != subject.CheckpointID || round.CheckpointID != "" {
			t.Fatalf("review subject = %+v, again %+v, round = %+v, %v %v", subject, again, round, err, againErr)
		}
	})
	t.Run("the latest result was built on the earlier one", func(t *testing.T) {
		f := newUpgradedFixture(t, first, releasedResult{id: "second", child: "child", base: "first", writes: map[string]string{"new.go": "package added\n"}})
		task, err := f.sendBack(t, "child", "third")
		assertStartsWith(t, task, err, map[string]string{"main.go": "package changed\n", "new.go": "package added\n"})
	})
}

func TestUpgradedResultsThatCannotBeCarriedRefuseTheStart(t *testing.T) {
	unsealed := releasedResult{id: "first", child: "child", writes: map[string]string{"main.go": "package changed\n"}, unsealed: true}
	t.Run("the worker is sent back", func(t *testing.T) {
		f := newUpgradedFixture(t, unsealed)
		_, err := f.sendBack(t, "child", "second")
		assertRefused(t, f, "second", err, ErrNotStored)
	})
	t.Run("another worker builds on it", func(t *testing.T) {
		f := newUpgradedFixture(t, unsealed)
		_, err := f.stack(t, "stacked", "first")
		assertRefused(t, f, "stacked", err, ErrNotStored)
	})
	t.Run("a reviewer reads it", func(t *testing.T) {
		f := newUpgradedFixture(t, unsealed)
		if _, err := f.ops.Review(t.Context(), f.coord, "result-first"); !errors.Is(err, ErrNotStored) {
			t.Fatalf("review = %v, want %v", err, ErrNotStored)
		}
	})
	t.Run("two results do not contain each other", func(t *testing.T) {
		f := newUpgradedFixture(t,
			releasedResult{id: "first", child: "child", writes: map[string]string{"one.go": "package one\n"}},
			releasedResult{id: "second", child: "child", writes: map[string]string{"two.go": "package two\n"}})
		_, err := f.ops.Review(t.Context(), f.coord, "result-first")
		testutil.FailErr(t, "review", err)
		_, err = f.sendBack(t, "child", "third")
		assertRefused(t, f, "third", err, workerlane.ErrResultsDiverge)
	})
}

// A worker built on an upgraded result lands that result's changes with its own.
func TestLandingAWorkerLandsTheUpgradedResultItWasBuiltOn(t *testing.T) {
	f := newUpgradedFixture(t, releasedResult{id: "first", child: "child", writes: map[string]string{"main.go": "package changed\n"}})
	t.Setenv("LYCAON_CONFIG_DIR", f.merge.DataDir)
	task, err := f.stack(t, "stacked", "first")
	testutil.FailErr(t, "claim branch", err)
	claimed, ok := f.queue.Get("stacked")
	if !ok {
		t.Fatal("stacked job not found")
	}
	task.ClaimToken = claimed.ClaimToken
	testutil.FailErr(t, "edit branch", os.WriteFile(filepath.Join(task.WorkspaceRoot, "added.go"), []byte("package added\n"), 0o644))
	if won, err := f.queue.Complete(t.Context(), task, api.WorkerResult{Status: "complete"}); err != nil || !won {
		t.Fatalf("complete: won=%v err=%v", won, err)
	}
	result, err := f.merge.PromoteOverlay(t.Context(), "coord", "stacked", api.PromoteOverlayInput{})
	testutil.FailErr(t, "land", err)
	if result.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("status = %s", result.Status)
	}
	assertFileHolds(t, filepath.Join(f.source, "main.go"), "package changed\n")
	assertFileHolds(t, filepath.Join(f.source, "added.go"), "package added\n")
	base, err := f.queue.Branches.StoredCheckpoint(t.Context(), "first")
	testutil.FailErr(t, "name the base's checkpoint", err)
	coordinator, err := f.merge.Workspace.CheckpointCoordinator()
	testutil.FailErr(t, "coordinator", err)
	if _, landed, err := coordinator.LoadLandingReceipt(base); err != nil || !landed {
		t.Fatalf("the base has no landing: landed=%v err=%v", landed, err)
	}
}

// Landing one of a worker's upgraded results must not mark another as landed,
// and the worker goes on from the one still open.
func TestLandingAnUpgradedResultLeavesASeparateOneOpen(t *testing.T) {
	f := newUpgradedFixture(t,
		releasedResult{id: "first", child: "child", writes: map[string]string{"one.go": "package one\n"}},
		releasedResult{id: "second", child: "child", writes: map[string]string{"two.go": "package two\n"}})
	// Reviewed results have a recorded checkpoint, and are no less separate.
	for _, result := range []string{"result-first", "result-second"} {
		_, err := f.ops.Review(t.Context(), f.coord, result)
		testutil.FailErr(t, "review", err)
	}
	token, ok, err := f.queue.store.BeginMergeApply(t.Context(), "second")
	if err != nil || !ok {
		t.Fatalf("begin apply: ok=%v err=%v", ok, err)
	}
	testutil.FailErr(t, "land", f.queue.store.CommitPromotion(t.Context(), "second", token, PromotionCommit{}))
	for id, want := range map[string]api.WorkerMergeStatus{"first": api.WorkerMergeStatusPending, "second": api.WorkerMergeStatusMerged} {
		if task, ok := f.queue.Get(id); !ok || task.MergeStatus != want {
			t.Fatalf("%s merge status = %+v, want %s", id, task, want)
		}
	}
	task, err := f.sendBack(t, "child", "third")
	assertStartsWith(t, task, err, map[string]string{"one.go": "package one\n"})
}
