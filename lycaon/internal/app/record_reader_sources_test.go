package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/app/boards"
	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/app/workerruntime"
	"github.com/lycaon/lycaon/internal/board"
	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerroster"
	workflowreview "github.com/lycaon/lycaon/internal/workflow/review"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubCheckpointLoader struct {
	manifests map[string]checkpoint.Manifest
	errs      map[string]error
}

func (s stubCheckpointLoader) LoadManifest(checkpointID string) (checkpoint.Manifest, error) {
	if err, ok := s.errs[checkpointID]; ok {
		return checkpoint.Manifest{}, err
	}
	m, ok := s.manifests[checkpointID]
	if !ok {
		return checkpoint.Manifest{}, checkpoint.ErrCheckpointNotFound
	}
	return m, nil
}

// admitRunningRound gives a worker a round for a job that runs; a job that ended takes no round.
func admitRunningRound(t *testing.T, records *workerrecords.Store, coord workerrecords.Actor, workerID, jobID string) {
	t.Helper()
	_, err := records.AdmitRound(t.Context(), coord, workerrecords.Op{ID: "admit-" + jobID}, workerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit round for "+jobID, err)
}

// endRunningRound completes a job and settles its round. An empty checkpointID leaves none recorded.
func endRunningRound(t *testing.T, sqlDB *db.Store, jobID, checkpointID, endedAt string) {
	t.Helper()
	_, err := sqlDB.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'complete' WHERE id = ?`, jobID)
	testutil.FailErr(t, "complete "+jobID, err)
	_, err = sqlDB.ExecContext(t.Context(), `UPDATE worker_rounds SET settled_at = ?, checkpoint_id = COALESCE(NULLIF(?, ''), checkpoint_id) WHERE job_id = ?`, endedAt, checkpointID, jobID)
	testutil.FailErr(t, "settle the round of "+jobID, err)
}

// TestAppOverlaySourceDurableRootsAndChangeKinds exercises appOverlaySource
// directly against a real SQLite workerrecords.Store + worker.TaskReads:
//   - missing authorized manifest beside a valid one returns typed
//     OverlayDataUnavailableError instead of an apparently complete partial result;
//   - denied peer control: a scoped worker is unaffected by a peer's missing manifest;
//   - preserves owner's stale state (PreviewStale -> Complete=0, fresh -> Complete=1);
//   - resolves worker strictly from durable result/round (never display name),
//     preserves per-path roots across visible & excluded roots, and distinguishes
//     actual additions, modifications, and deletions.
func TestAppOverlaySourceDurableRootsAndChangeKinds(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "overlay-adapter.db")
	testdbseed.InsertSession(t, sqlDB, "sess-coord", testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, sqlDB, "sess-child-1", "sess-coord")
	testdbseed.InsertChildSession(t, sqlDB, "sess-child-2", "sess-coord")

	recStore := workerrecords.New(sqlDB)
	coord := workerrecords.Actor{SessionID: "sess-coord", Role: workerrecords.RoleCoordinator, PrincipalID: "sess-coord"}
	w1, err := recStore.CreateWorker(ctx, coord, workerrecords.Op{ID: "op-w1"}, workerrecords.WorkerSpec{
		Name: "builder-a", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: "sess-child-1",
	})
	if err != nil {
		t.Fatalf("CreateWorker w1: %v", err)
	}
	w2, err := recStore.CreateWorker(ctx, coord, workerrecords.Op{ID: "op-w2"}, workerrecords.WorkerSpec{
		Name: "builder-b", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: "sess-child-2",
	})
	if err != nil {
		t.Fatalf("CreateWorker w2: %v", err)
	}

	now := "2026-12-22T00:00:00Z"
	for _, job := range []struct {
		id, child, resID, overlayID string
		seedResult                  bool
	}{
		{"job-1", "sess-child-1", "res-1", "res-1", true},
		{"job-1-missing", "sess-child-1", "", "res-1-missing", false},
		{"job-2", "sess-child-2", "res-2", "res-2", true},
		{"job-2-missing", "sess-child-2", "", "res-2-missing", false},
	} {
		if _, err := sqlDB.ExecContext(ctx, `INSERT INTO worker_jobs (
			id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, overlay_id, created_at
		) VALUES (?, ?, 'sess-coord', ?, 'implementer', 'running', 'p', 'b', ?, ?)`,
			job.id, testdbseed.DefaultProjectID, job.child, job.overlayID, now); err != nil {
			t.Fatalf("insert job %s: %v", job.id, err)
		}
		if job.seedResult {
			if _, err := sqlDB.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`,
				job.resID, job.id, now); err != nil {
				t.Fatalf("insert result %s: %v", job.resID, err)
			}
		}
	}
	for _, round := range []struct{ workerID, jobID, checkpointID string }{
		{w1.WorkerID, "job-1", "ckpt-1"},
		{w1.WorkerID, "job-1-missing", ""},
		{w2.WorkerID, "job-2", "ckpt-missing"},
		{w2.WorkerID, "job-2-missing", ""},
	} {
		admitRunningRound(t, recStore, coord, round.workerID, round.jobID)
		endRunningRound(t, sqlDB, round.jobID, round.checkpointID, now)
	}

	services := worker.NewSQLServices(sqlDB, 2)
	loader := stubCheckpointLoader{
		manifests: map[string]checkpoint.Manifest{
			"ckpt-1": {
				CheckpointID: "ckpt-1",
				Entries: []checkpoint.ManifestEntry{
					{Path: layeredfs.QualifiedPath{RootID: "root-vis", Rel: "main.go"}, Kind: layeredfs.EntryRegular, Base: layeredfs.BaseCapture{Kind: layeredfs.EntryAbsent}},
					{Path: layeredfs.QualifiedPath{RootID: "root-vis", Rel: "edited.go"}, Kind: layeredfs.EntryRegular, Base: layeredfs.BaseCapture{Kind: layeredfs.EntryRegular}},
					{Path: layeredfs.QualifiedPath{RootID: "root-vis", Rel: "removed.go"}, Kind: layeredfs.EntryRegular, Deleted: true, Base: layeredfs.BaseCapture{Kind: layeredfs.EntryRegular}},
					{Path: layeredfs.QualifiedPath{RootID: "root-hid", Rel: "main.go"}, Kind: layeredfs.EntryRegular, Base: layeredfs.BaseCapture{Kind: layeredfs.EntryAbsent}},
				},
			},
		},
		errs: map[string]error{
			"ckpt-missing": errors.New("corrupt manifest"),
		},
	}

	makePlanEntries := func(entries ...api.OverlayMergePlanEntry) func(context.Context, string, []api.WorkerTask) (*api.OverlayMergePlan, error) {
		return func(_ context.Context, _ string, _ []api.WorkerTask) (*api.OverlayMergePlan, error) {
			return &api.OverlayMergePlan{
				PendingCount: len(entries),
				Entries:      entries,
			}, nil
		}
	}
	makeWorkerPlanEntries := func(entries ...api.OverlayMergePlanEntry) func(context.Context, string, string, []api.WorkerTask) (*api.OverlayMergePlan, error) {
		return func(_ context.Context, _, _ string, _ []api.WorkerTask) (*api.OverlayMergePlan, error) {
			return &api.OverlayMergePlan{
				PendingCount: len(entries),
				Entries:      entries,
			}, nil
		}
	}

	// 1a. Coordinator (authorized for all entries): missing authorized manifest
	// beside a valid entry MUST return typed OverlayDataUnavailableError(res-2, manifest).
	coordManifestReaders := &recordrelations.Readers{}
	coordinationrecords.Bind(coordManifestReaders, coordinationrecords.Deps{
		SessionID:    "sess-coord",
		VisibleRoots: map[string]bool{"root-vis": true},
		Overlays: appOverlaySource{
			projectID:   testdbseed.DefaultProjectID,
			tasks:       services.Tasks,
			records:     recStore,
			checkpoints: loader,
			mergePlan: makePlanEntries(
				api.OverlayMergePlanEntry{OverlayID: "res-1", Worker: "wrong-display-name", ChangedPaths: []string{"main.go"}},
				api.OverlayMergePlanEntry{OverlayID: "res-2", Worker: "builder-b", ChangedPaths: []string{"phantom.go"}},
			),
		},
	})
	_, _, err = coordManifestReaders.OverlayPaths(ctx, recordrelations.Request{})
	var unavail *coordinationrecords.OverlayDataUnavailableError
	if !errors.As(err, &unavail) || unavail.OverlayID != "res-2" || unavail.Stage != "manifest" {
		t.Fatalf("coordinator OverlayPaths with missing authorized manifest: err=%v, want OverlayDataUnavailableError(res-2, manifest)", err)
	}

	// 1b. Coordinator with unavailable Result alongside a valid entry MUST return
	// typed OverlayDataUnavailableError(res-2-missing, result).
	coordResultReaders := &recordrelations.Readers{}
	coordinationrecords.Bind(coordResultReaders, coordinationrecords.Deps{
		SessionID:    "sess-coord",
		VisibleRoots: map[string]bool{"root-vis": true},
		Overlays: appOverlaySource{
			projectID:   testdbseed.DefaultProjectID,
			tasks:       services.Tasks,
			records:     recStore,
			checkpoints: loader,
			mergePlan: makePlanEntries(
				api.OverlayMergePlanEntry{OverlayID: "res-1", Worker: "wrong-display-name", ChangedPaths: []string{"main.go"}},
				api.OverlayMergePlanEntry{OverlayID: "res-2-missing", Worker: "builder-b", ChangedPaths: []string{"lost.go"}},
			),
		},
	})
	_, _, err = coordResultReaders.OverlayPaths(ctx, recordrelations.Request{})
	unavail = nil
	if !errors.As(err, &unavail) || unavail.OverlayID != "res-2-missing" || unavail.Stage != "result" {
		t.Fatalf("coordinator OverlayPaths with unavailable Result: err=%v, want OverlayDataUnavailableError(res-2-missing, result)", err)
	}

	// 2. Scoped worker w1 with its OWN unavailable Result alongside its valid entry
	// MUST return typed OverlayDataUnavailableError(res-1-missing, result) rather than silently dropping it.
	workerOwnMissingReaders := &recordrelations.Readers{}
	coordinationrecords.Bind(workerOwnMissingReaders, coordinationrecords.Deps{
		SessionID:     "sess-child-1",
		RootSessionID: "sess-coord",
		IsWorker:      true,
		WorkerID:      w1.WorkerID,
		VisibleRoots:  map[string]bool{"root-vis": true},
		Overlays: appOverlaySource{
			projectID:      testdbseed.DefaultProjectID,
			isWorker:       true,
			workerID:       w1.WorkerID,
			childSessionID: "sess-child-1",
			tasks:          services.Tasks,
			records:        recStore,
			checkpoints:    loader,
			mergePlanForWorker: makeWorkerPlanEntries(
				api.OverlayMergePlanEntry{OverlayID: "res-1", Worker: "wrong-display-name", ChangedPaths: []string{"main.go"}},
				api.OverlayMergePlanEntry{OverlayID: "res-1-missing", Worker: "builder-a", ChangedPaths: []string{"own-lost.go"}},
			),
		},
	})
	_, _, err = workerOwnMissingReaders.OverlayPaths(ctx, recordrelations.Request{})
	unavail = nil
	if !errors.As(err, &unavail) || unavail.OverlayID != "res-1-missing" || unavail.Stage != "result" {
		t.Fatalf("worker OverlayPaths with own unavailable Result: err=%v, want OverlayDataUnavailableError(res-1-missing, result)", err)
	}

	// 3. Denied peer control: scoped worker w1 is unaffected by denied peer w2's
	// corrupt manifest AND denied peer w2's unavailable Result, and preserves
	// owner's stale state (fresh vs stale).
	for _, stale := range []bool{false, true} {
		workerSrc := appOverlaySource{
			projectID:      testdbseed.DefaultProjectID,
			isWorker:       true,
			workerID:       w1.WorkerID,
			childSessionID: "sess-child-1",
			tasks:          services.Tasks,
			records:        recStore,
			checkpoints:    loader,
			mergePlanForWorker: makeWorkerPlanEntries(
				api.OverlayMergePlanEntry{OverlayID: "res-1", Worker: "wrong-display-name", PreviewStale: stale, ChangedPaths: []string{"main.go"}},
				api.OverlayMergePlanEntry{OverlayID: "res-2", Worker: "builder-b", ChangedPaths: []string{"phantom.go"}},
				api.OverlayMergePlanEntry{OverlayID: "res-2-missing", Worker: "builder-b", ChangedPaths: []string{"lost.go"}},
			),
		}
		workerReaders := &recordrelations.Readers{}
		coordinationrecords.Bind(workerReaders, coordinationrecords.Deps{
			SessionID:     "sess-child-1",
			RootSessionID: "sess-coord",
			IsWorker:      true,
			WorkerID:      w1.WorkerID,
			VisibleRoots:  map[string]bool{"root-vis": true},
			Overlays:      workerSrc,
		})
		rows, _, err := workerReaders.OverlayPaths(ctx, recordrelations.Request{})
		if err != nil {
			t.Fatalf("stale=%v: worker OverlayPaths failed due to denied peer: %v", stale, err)
		}
		if len(rows) != 3 {
			t.Fatalf("stale=%v: got %d overlay_paths rows, want 3: %+v", stale, len(rows), rows)
		}
		wantComplete := int64(1)
		if stale {
			wantComplete = 0
		}
		gotKinds := map[string]string{}
		for _, r := range rows {
			if r.WorkerId != w1.WorkerID {
				t.Fatalf("row %s WorkerId = %q, want durable %q", r.Path, r.WorkerId, w1.WorkerID)
			}
			if r.RootId != "root-vis" {
				t.Fatalf("row %s leaked RootId %q, want only root-vis", r.Path, r.RootId)
			}
			if r.Complete != wantComplete {
				t.Fatalf("stale=%v row %s Complete = %d, want %d", stale, r.Path, r.Complete, wantComplete)
			}
			gotKinds[r.Path] = r.ChangeKind
		}
		if gotKinds["main.go"] != "added" || gotKinds["edited.go"] != "modified" || gotKinds["removed.go"] != "deleted" {
			t.Fatalf("change kinds = %v, want main.go=added edited.go=modified removed.go=deleted", gotKinds)
		}
	}
}

type stubReviewAssignmentsRepo struct {
	runstate.AssignmentsRepository
	bindings []reviewcoverage.Binding
	byID     map[string]reviewcoverage.Binding
}

func (r stubReviewAssignmentsRepo) ReviewBinding(_ context.Context, id string) (*reviewcoverage.Binding, error) {
	b, ok := r.byID[id]
	if !ok {
		return nil, nil
	}
	cp := b
	return &cp, nil
}

func (r stubReviewAssignmentsRepo) ReviewBindings(_ context.Context, runID, phase, after string, limit int) ([]reviewcoverage.Binding, error) {
	var out []reviewcoverage.Binding
	for _, b := range r.bindings {
		if b.RunID != runID || b.Phase != phase {
			continue
		}
		if after != "" && b.ID <= after {
			continue
		}
		out = append(out, b)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// TestAppReviewSourceRootProjectionCandidateAndKeyedLookup exercises
// appReviewSource and resolveReviewPathRoot:
//   - binds paths through canonical projectroot owner and positive task bindings;
//   - handles overlapping roots in either order;
//   - rejects unresolved task ownership, unbound @label qualified paths, and traversal escapes;
//   - preserves legitimate punctuation (including ':') and legitimate rootless facts;
//   - preserves authorized structured candidate items without carrying opaque subject across redaction;
//   - handles >100 bindings without silent truncation and resolves worker assignment via keyed lookup.
func TestAppReviewSourceRootProjectionCandidateAndKeyedLookup(t *testing.T) {
	ctx := t.Context()
	run := &api.WorkflowRun{ID: "run-9", SessionID: "sess-coord", CurrentPhase: "review"}

	// Create real overlapping directories so projectroot.MatchRoot canonicalizes them identically.
	parentDir := t.TempDir()
	childDir := filepath.Join(parentDir, "sub")
	if err := os.MkdirAll(childDir, 0o755); err != nil {
		t.Fatalf("mkdir childDir: %v", err)
	}
	hidDir := t.TempDir()

	// Verify overlapping roots resolve to the most specific root in EITHER slice order.
	childFile := filepath.Join(childDir, "main.go")
	orders := [][]projectroot.RootRef{
		{{ID: "root-parent", Label: "parent", Path: parentDir}, {ID: "root-vis", Label: "vis", Path: childDir}},
		{{ID: "root-vis", Label: "vis", Path: childDir}, {ID: "root-parent", Label: "parent", Path: parentDir}},
	}
	for i, roots := range orders {
		gotRoot, gotRel := resolveReviewPathRoot(childFile, nil, nil, roots)
		if gotRoot != "root-vis" || gotRel != "main.go" {
			t.Fatalf("overlapping root order %d: got (%q, %q), want (root-vis, main.go)", i, gotRoot, gotRel)
		}
	}

	// Build 105 bindings to prove pagination past 100 and keyed lookup on binding #105.
	bindings := make([]reviewcoverage.Binding, 0, 105)
	byID := make(map[string]reviewcoverage.Binding, 105)
	for i := 1; i <= 104; i++ {
		id := fmt.Sprintf("job-%03d", i)
		b := reviewcoverage.Binding{
			ID: id, RunID: run.ID, Phase: run.CurrentPhase, WorkID: "wk-" + id, Agent: "reviewer",
			Purpose: reviewcoverage.IndependentReview,
		}
		bindings = append(bindings, b)
		byID[id] = b
	}
	targetBinding := reviewcoverage.Binding{
		ID:      "job-105",
		RunID:   run.ID,
		Phase:   run.CurrentPhase,
		WorkID:  "wk-105",
		Agent:   "reviewer",
		Purpose: reviewcoverage.IndependentReview,
		Subject: reviewcoverage.Assignment{
			Facts: reviewcoverage.Facts{
				Revision: "rev-105",
				Obligations: []reviewcoverage.Fact{
					{ID: "ob-vis", Kind: "worker_scope", Subject: "opaque-visible-subject-leaking-secret.go", Paths: []string{"main.go", "dir/file:v2.go"}, Tasks: []string{"task-vis"}},
					{ID: "ob-hid", Kind: "worker_scope", Subject: "opaque-hidden-subject", Paths: []string{"main.go"}, Tasks: []string{"task-hid"}},
					{ID: "ob-unresolved-task", Kind: "worker_scope", Subject: "unresolved-task-must-fail-closed", Paths: []string{"partial.go"}, Tasks: []string{"task-vis", "task-missing"}},
					{ID: "ob-unbound-qual", Kind: "worker_scope", Subject: "unbound-qualified-must-fail-closed", Paths: []string{"@unknown/escape.go"}, Tasks: []string{"task-vis"}},
					{ID: "ob-escape", Kind: "worker_scope", Subject: "traversal-must-fail-closed", Paths: []string{"../outside.go"}, Tasks: []string{"task-vis"}},
					{ID: "ob-unbound", Kind: "worker_scope", Subject: "opaque-unbound-subject", Paths: []string{"unbound.go"}},
					{ID: "ob-rootless", Kind: "policy", Subject: "legitimate rootless policy check"},
				},
			},
			Candidate: api.CoverageReview{
				Revision: "cand-rev-105",
				Assessments: []api.CoverageAssessment{
					{ID: "ob-vis", Disposition: "satisfied", Reason: "visible reason"},
					{ID: "ob-hid", Disposition: "material_open", Reason: "hidden reason must not leak"},
					{ID: "ob-unresolved-task", Disposition: "material_open", Reason: "unresolved task reason must not leak"},
					{ID: "ob-rootless", Disposition: "satisfied", Reason: "rootless reason survives"},
				},
			},
		},
	}
	bindings = append(bindings, targetBinding)
	byID[targetBinding.ID] = targetBinding

	assigns := &workflowreview.Assignments{
		Runs:    stubWorkflowRunRepo{run: run},
		Records: stubReviewAssignmentsRepo{bindings: bindings, byID: byID},
		WorkerTasks: func(_ context.Context, _ string) ([]api.WorkerTask, error) {
			return []api.WorkerTask{
				{ID: "task-vis", WorkspaceRootID: "root-vis"},
				{ID: "task-hid", WorkspaceRootID: "root-hid"},
				{ID: "job-105", ChildSessionID: "sess-worker-105", WorkspaceRootID: "root-vis"},
			}, nil
		},
	}

	// 2. appReviewSource paginates past 100 bindings and projects structured roots & candidate.
	revSrc := appReviewSource{
		assignments: assigns,
		roots: []projectroot.RootRef{
			{ID: "root-parent", Label: "parent", Path: parentDir},
			{ID: "root-vis", Label: "vis", Path: childDir},
			{ID: "root-hid", Label: "hid", Path: hidDir},
		},
	}
	allAssigns, err := revSrc.Assignments(ctx, "sess-coord")
	if err != nil || len(allAssigns) != 105 {
		t.Fatalf("Assignments count = %d err=%v, want 105 (no silent 100 cap)", len(allAssigns), err)
	}

	workerReaders := &recordrelations.Readers{}
	coordinationrecords.Bind(workerReaders, coordinationrecords.Deps{
		SessionID:         "sess-worker-105",
		RootSessionID:     "sess-coord",
		IsWorker:          true,
		WorkerID:          "w-105",
		WorkerJobID:       "job-105",
		ActiveRunID:       run.ID,
		VisibleRoots:      map[string]bool{"root-vis": true},
		ReviewAssignments: map[string]bool{"job-105": true},
		Reviews:           revSrc,
	})
	subjs, _, err := workerReaders.ReviewSubjects(ctx, recordrelations.Request{})
	if err != nil || len(subjs) != 1 || subjs[0].AssignmentId != "job-105" {
		t.Fatalf("worker ReviewSubjects = %+v err=%v", subjs, err)
	}
	s := subjs[0]
	if s.Facts == nil || !strings.Contains(*s.Facts, `"root_id":"root-vis"`) || !strings.Contains(*s.Facts, `"path":"main.go"`) {
		t.Fatalf("visible path fact missing: %v", s.Facts)
	}
	if !strings.Contains(*s.Facts, `"path":"dir/file:v2.go"`) {
		t.Fatalf("legitimate colon punctuation in filename was mangled or dropped: %s", *s.Facts)
	}
	for _, forbidden := range []string{"root-hid", "unbound.go", "partial.go", "escape.go", "outside.go", "opaque-visible-subject"} {
		if strings.Contains(*s.Facts, forbidden) || strings.Contains(s.Subject, forbidden) {
			t.Fatalf("forbidden token %q leaked into review subject: facts=%s subject=%s", forbidden, *s.Facts, s.Subject)
		}
	}
	if !strings.Contains(*s.Facts, "legitimate rootless policy check") {
		t.Fatalf("legitimate rootless fact missing: %s", *s.Facts)
	}
	if s.Candidate == nil || !strings.Contains(*s.Candidate, `"id":"ob-vis"`) || !strings.Contains(*s.Candidate, `"disposition":"satisfied"`) || !strings.Contains(*s.Candidate, `"id":"ob-rootless"`) {
		t.Fatalf("authorized structured candidate items missing: %v", s.Candidate)
	}
	for _, forbidden := range []string{"ob-hid", "hidden reason", "ob-unresolved-task", "unresolved task reason"} {
		if strings.Contains(*s.Candidate, forbidden) {
			t.Fatalf("forbidden candidate token %q leaked: %s", forbidden, *s.Candidate)
		}
	}
}

// TestBoundCommandReaderWorkerMissingIDAndMultiRoot proves through the bound
// command SQL reader (serveBuilder -> recordReaders -> boundary.RecordsReach -> shell.OpenReader):
//   - a worker with an unresolved worker ID sees zero own-only rows across
//     workers, worker_rounds, worker_reports, and worker_paths, while retaining
//     intentional shared grants (shared_findings);
//   - a verified worker in a multi-root workspace has each worker_paths entry
//     bound to its actual containing root (never stamped with a blanket task
//     root), with excluded-root and traversal paths withheld.
func TestBoundCommandReaderWorkerMissingIDAndMultiRoot(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "bound-worker-reach.db")
	testdbseed.InsertSession(t, sqlDB, "sess-coord", testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, sqlDB, "sess-child-1", "sess-coord")
	testdbseed.InsertChildSession(t, sqlDB, "sess-child-2", "sess-coord")
	testdbseed.InsertChildSession(t, sqlDB, "sess-child-anon", "sess-coord")

	rootADir := t.TempDir()
	rootBDir := t.TempDir()
	rootHidDir := t.TempDir()
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-a", rootADir)
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-b", rootBDir)

	recStore := workerrecords.New(sqlDB)
	coord := workerrecords.Actor{SessionID: "sess-coord", Role: workerrecords.RoleCoordinator, PrincipalID: "sess-coord"}
	w1, err := recStore.CreateWorker(ctx, coord, workerrecords.Op{ID: "op-w1"}, workerrecords.WorkerSpec{
		Name: "worker-a", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: "sess-child-1",
	})
	if err != nil {
		t.Fatalf("CreateWorker w1: %v", err)
	}
	w2, err := recStore.CreateWorker(ctx, coord, workerrecords.Op{ID: "op-w2"}, workerrecords.WorkerSpec{
		Name: "worker-b", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: "sess-child-2",
	})
	if err != nil {
		t.Fatalf("CreateWorker w2: %v", err)
	}

	w1Files, err := json.Marshal([]string{
		"pkg/a.go",
		"@beta/pkg/b.go",
		filepath.Join(rootBDir, "abs.go"),
		"@hidden/secret.go",
		filepath.Join(rootHidDir, "secret_abs.go"),
		"../escape.go",
	})
	if err != nil {
		t.Fatalf("marshal w1 files: %v", err)
	}
	w2Files, err := json.Marshal([]string{"peer/other.go"})
	if err != nil {
		t.Fatalf("marshal w2 files: %v", err)
	}
	resultJSON, err := json.Marshal(api.WorkerResult{
		Status: "complete",
		CompletionReport: &api.WorkerCompletionReport{
			LegStatus: "complete",
			Brief:     "completed work",
		},
	})
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	now := "2026-12-22T00:00:00Z"
	for _, job := range []struct {
		id, child, rootID string
		files             []byte
	}{
		{"job-1", "sess-child-1", "root-a", w1Files},
		{"job-2", "sess-child-2", "root-a", w2Files},
	} {
		if _, err := sqlDB.ExecContext(ctx, `INSERT INTO worker_jobs (
			id, project_id, parent_session_id, child_session_id, workspace_root_id,
			agent_type, status, prompt, brief, files_json, result_json, created_at
		) VALUES (?, ?, 'sess-coord', ?, ?, 'implementer', 'running', 'p', 'b', ?, ?, ?)`,
			job.id, testdbseed.DefaultProjectID, job.child, job.rootID, string(job.files), string(resultJSON), now); err != nil {
			t.Fatalf("insert job %s: %v", job.id, err)
		}
	}
	for _, round := range []struct{ workerID, jobID, message string }{
		{w1.WorkerID, "job-1", "round one for w1"},
		{w2.WorkerID, "job-2", "round one for w2"},
	} {
		admitRunningRound(t, recStore, coord, round.workerID, round.jobID)
		if _, err := recStore.AppendMessage(ctx, coord, workerrecords.Op{ID: "message-" + round.jobID}, round.workerID, workerrecords.MessageSpec{Body: round.message}); err != nil {
			t.Fatalf("AppendMessage for %s: %v", round.jobID, err)
		}
		endRunningRound(t, sqlDB, round.jobID, "", now)
	}

	findingsStore := findings.NewSQLStore(sqlDB)
	if _, err := findingsStore.Append(ctx, "sess-coord", "worker-a", "shared finding visible to team", "ref-1", "body"); err != nil {
		t.Fatalf("Append finding: %v", err)
	}

	services := worker.NewSQLServices(sqlDB, 2)
	b := &serveBuilder{
		sessions: &sessions.Runtime{
			Manager: &session.Host{},
		},
		boards: &boards.Runtime{
			Findings: findingsStore,
			Snapshot: &board.SnapshotBuilder{
				NamedWorkers: func(_ context.Context, _ string) ([]api.BoardWorker, error) {
					return []api.BoardWorker{
						{WorkerID: w1.WorkerID, Name: "worker-a", AgentType: "implementer", State: api.WorkerStateIdle, LatestJobID: "job-1", ChildSessionID: "sess-child-1", UpdatedAt: now},
						{WorkerID: w2.WorkerID, Name: "worker-b", AgentType: "implementer", State: api.WorkerStateIdle, LatestJobID: "job-2", ChildSessionID: "sess-child-2", UpdatedAt: now},
					}, nil
				},
			},
			AllWorkerRecords: func(_ context.Context, _ string) ([]workerroster.WorkerRecord, error) {
				return []workerroster.WorkerRecord{
					{
						Worker: workerrecords.Worker{ID: w1.WorkerID, SessionID: "sess-root", Name: "worker-a", AgentType: "implementer", ChildSessionID: "sess-child-1"},
						Board:  api.BoardWorker{WorkerID: w1.WorkerID, Name: "worker-a", AgentType: "implementer", State: api.WorkerStateIdle, LatestJobID: "job-1", ChildSessionID: "sess-child-1", UpdatedAt: now},
					},
					{
						Worker: workerrecords.Worker{ID: w2.WorkerID, SessionID: "sess-root", Name: "worker-b", AgentType: "implementer", ChildSessionID: "sess-child-2"},
						Board:  api.BoardWorker{WorkerID: w2.WorkerID, Name: "worker-b", AgentType: "implementer", State: api.WorkerStateIdle, LatestJobID: "job-2", ChildSessionID: "sess-child-2", UpdatedAt: now},
					},
				}, nil
			},
		},
		workerRuntime: &workerruntime.Runtime{
			Tasks:   services.Tasks,
			Records: recStore,
		},
	}

	roots := []projectroot.RootRef{
		{ID: "root-a", Label: "alpha", Path: rootADir},
		{ID: "root-b", Label: "beta", Path: rootBDir},
		{ID: "root-hid", Label: "hidden", Path: rootHidDir, Outside: true},
	}
	roCmd, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	workerProfile := sandbox.ToolProfile{
		ID:             "worker",
		Tools:          map[string]bool{"command": true},
		CommandEffects: roCmd,
		Records:        []recordrelations.Kind{recordrelations.CoordinationKind},
	}
	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{workerProfile})

	openBoundReader := func(tctx tools.ToolContext) *shell.Reader {
		t.Helper()
		readers := &recordrelations.Readers{}
		b.recordReaders().bindCoordination(ctx, tctx, readers)
		reach, ok := boundary.RecordsReach(ctx, tctx.Identity.SessionID, workerProfile.ID, nil, nil, recordaccess.Topology(tctx))
		if !ok {
			t.Fatalf("RecordsReach returned ok=false for %s", tctx.Identity.SessionID)
		}
		conn, err := shell.OpenReader(ctx, shell.Invocation{
			Args:   []string{"records.db"},
			Broker: &appRecordsTestBroker{readers: readers, reach: &reach},
			Budget: appRecordsTestBudget{},
		})
		if err != nil {
			t.Fatalf("OpenReader: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}

	queryCount := func(conn *shell.Reader, sql string) int64 {
		t.Helper()
		cur, err := conn.Execute(sql, shell.Parameters{})
		if err != nil {
			t.Fatalf("Execute %q: %v", sql, err)
		}
		defer func() { _ = cur.Close() }()
		row, err := cur.Next()
		if err != nil || len(row) != 1 {
			t.Fatalf("Next %q: row=%v err=%v", sql, row, err)
		}
		n, _ := row[0].(int64)
		return n
	}

	// 1. Missing-ID worker: WorkerJobID does not resolve to any worker record,
	// so own-only relations MUST return 0 rows while shared_findings stays readable.
	anonConn := openBoundReader(tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID:       "sess-child-anon",
			ParentSessionID: "sess-coord",
			RootSessionID:   "sess-coord",
			ProjectID:       testdbseed.DefaultProjectID,
			WorkerJobID:     "job-unlinked",
		},
		Source: tools.InvocationSource{Roots: roots},
	})
	for _, table := range []string{"workers", "worker_rounds", "worker_reports", "worker_paths"} {
		if n := queryCount(anonConn, "SELECT COUNT(*) FROM "+table); n != 0 {
			t.Fatalf("missing-ID worker read %d rows from own-only %s, want 0", n, table)
		}
	}
	if n := queryCount(anonConn, "SELECT COUNT(*) FROM shared_findings"); n != 1 {
		t.Fatalf("missing-ID worker read %d rows from shared_findings, want 1 (intentional shared grant)", n)
	}

	// 2. Verified worker w1 in multi-root workspace: worker_paths binds each path
	// to its actual root (root-a vs root-b) and withholds excluded-root, escape, and peer paths.
	w1Conn := openBoundReader(tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID:       "sess-child-1",
			ParentSessionID: "sess-coord",
			RootSessionID:   "sess-coord",
			ProjectID:       testdbseed.DefaultProjectID,
			WorkerJobID:     "job-1",
			WorkerRecordID:  w1.WorkerID,
		},
		Source: tools.InvocationSource{Roots: roots},
	})
	cur, err := w1Conn.Execute(`SELECT task_id, root_id, path, kind FROM worker_paths ORDER BY root_id, path, kind`, shell.Parameters{})
	if err != nil {
		t.Fatalf("query worker_paths: %v", err)
	}
	defer func() { _ = cur.Close() }()
	var got []string
	for {
		row, nextErr := cur.Next()
		if nextErr != nil {
			t.Fatalf("Next worker_paths: %v", nextErr)
		}
		if len(row) == 0 {
			break
		}
		got = append(got, fmt.Sprintf("%v|%v|%v|%v", row[0], row[1], row[2], row[3]))
	}
	want := []string{
		"job-1|root-a|pkg/a.go|file",
		"job-1|root-b|abs.go|file",
		"job-1|root-b|pkg/b.go|file",
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("multi-root worker_paths = %v, want %v", got, want)
	}

	// A long conversation keeps its first message.
	for i := range workerrecords.MaxPageMessages + 5 {
		_, err := recStore.AppendMessage(ctx, coord, workerrecords.Op{ID: fmt.Sprintf("op-long-%d", i)}, w1.WorkerID, workerrecords.MessageSpec{Body: "more"})
		if err != nil {
			t.Fatalf("append message %d: %v", i, err)
		}
	}
	snap, err := b.recordReaders().newWorkerRosterSource(testdbseed.DefaultProjectID).WorkerRounds(ctx, coord, w1.WorkerID)
	if err != nil || len(snap.Messages) != workerrecords.MaxPageMessages+6 || snap.Messages[len(snap.Messages)-1].Body != "round one for w1" {
		t.Fatalf("history has %d messages (%v), want every one back to the first", len(snap.Messages), err)
	}
}

func TestAppWorkerRosterSourceWorkerStatesErrorsWhenUnwired(t *testing.T) {
	src := appWorkerRosterSource{}
	if rows, err := src.WorkerStates(t.Context(), "sess-root"); err == nil {
		t.Fatalf("unwired WorkerStates returned rows=%+v err=nil, want error", rows)
	}
	if rows, err := src.WorkerStates(t.Context(), "   "); err != nil || len(rows) != 0 {
		t.Fatalf("empty session WorkerStates returned rows=%+v err=%v, want nil, nil", rows, err)
	}
}
