package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/app/workflows"
	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workflow"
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
	for _, job := range []struct{ id, child, resID string }{
		{"job-1", "sess-child-1", "res-1"},
		{"job-2", "sess-child-2", "res-2"},
	} {
		if _, err := sqlDB.ExecContext(ctx, `INSERT INTO worker_jobs (
			id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at
		) VALUES (?, ?, 'sess-coord', ?, 'implementer', 'complete', 'p', 'b', ?)`,
			job.id, testdbseed.DefaultProjectID, job.child, now); err != nil {
			t.Fatalf("insert job %s: %v", job.id, err)
		}
		if _, err := sqlDB.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`,
			job.resID, job.id, now); err != nil {
			t.Fatalf("insert result %s: %v", job.resID, err)
		}
	}
	if _, err := recStore.AdmitRound(ctx, coord, workerrecords.Op{ID: "op-r1"}, w1.WorkerID, workerrecords.RoundSpec{JobID: "job-1", ExecutionTarget: "local"}); err != nil {
		t.Fatalf("AdmitRound 1: %v", err)
	}
	if _, err := recStore.AdmitRound(ctx, coord, workerrecords.Op{ID: "op-r2"}, w2.WorkerID, workerrecords.RoundSpec{JobID: "job-2", ExecutionTarget: "local"}); err != nil {
		t.Fatalf("AdmitRound 2: %v", err)
	}
	if _, err := sqlDB.ExecContext(ctx, `UPDATE worker_rounds SET settled_at = ?, checkpoint_id = 'ckpt-1' WHERE job_id = 'job-1'`, now); err != nil {
		t.Fatalf("set checkpoint_id 1: %v", err)
	}
	if _, err := sqlDB.ExecContext(ctx, `UPDATE worker_rounds SET settled_at = ?, checkpoint_id = 'ckpt-missing' WHERE job_id = 'job-2'`, now); err != nil {
		t.Fatalf("set checkpoint_id 2: %v", err)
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

	makePlan := func(stale bool) func(context.Context, string, []api.WorkerTask) *api.OverlayMergePlan {
		return func(_ context.Context, _ string, _ []api.WorkerTask) *api.OverlayMergePlan {
			return &api.OverlayMergePlan{
				PendingCount: 2,
				Entries: []api.OverlayMergePlanEntry{
					// Deliberately mismatched display name to prove durable Result/Round identity is used.
					{OverlayID: "res-1", Worker: "wrong-display-name", PreviewStale: stale, ChangedPaths: []string{"main.go"}},
					// Peer overlay whose checkpoint manifest fails to load.
					{OverlayID: "res-2", Worker: "builder-b", ChangedPaths: []string{"phantom.go"}},
				},
			}
		}
	}

	// 1. Coordinator (authorized for both res-1 and res-2): missing authorized
	// manifest beside a valid one MUST return typed OverlayDataUnavailableError.
	coordSrc := appOverlaySource{
		projectID:   testdbseed.DefaultProjectID,
		tasks:       services.Tasks,
		records:     recStore,
		mergePlan:   makePlan(false),
		checkpoints: loader,
	}
	coordReaders := &recordrelations.Readers{}
	coordinationrecords.Bind(coordReaders, coordinationrecords.Deps{
		SessionID:    "sess-coord",
		VisibleRoots: map[string]bool{"root-vis": true},
		Overlays:     coordSrc,
	})
	_, err = coordReaders.OverlayPaths(ctx, recordrelations.Request{})
	var unavail *coordinationrecords.OverlayDataUnavailableError
	if !errors.As(err, &unavail) || unavail.OverlayID != "res-2" || unavail.Stage != "manifest" {
		t.Fatalf("coordinator OverlayPaths with missing authorized manifest: err=%v, want OverlayDataUnavailableError(res-2, manifest)", err)
	}

	// 2. Denied peer control: scoped worker w1 is unaffected by denied peer w2's
	// corrupt manifest, and preserves owner's stale state (fresh vs stale).
	for _, stale := range []bool{false, true} {
		workerSrc := appOverlaySource{
			projectID:   testdbseed.DefaultProjectID,
			isWorker:    true,
			workerID:    w1.WorkerID,
			tasks:       services.Tasks,
			records:     recStore,
			mergePlan:   makePlan(stale),
			checkpoints: loader,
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
		rows, err := workerReaders.OverlayPaths(ctx, recordrelations.Request{})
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
// appReviewSource, resolveReviewPathRoot, and resolveWorkerReviewAssignments:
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

	// 1. Keyed lookup finds binding #105 for its job-bound worker and rejects mismatched child session.
	builder := &serveBuilder{
		workflows: &workflows.Runtime{
			Manager: &workflow.RunManager{Assignments: assigns},
		},
	}
	gotAssigns := builder.resolveWorkerReviewAssignments(ctx, run, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-worker-105", WorkerJobID: "job-105"},
	})
	if !gotAssigns["job-105"] || len(gotAssigns) != 1 {
		t.Fatalf("keyed resolveWorkerReviewAssignments = %v, want {job-105: true}", gotAssigns)
	}
	if wrongChild := builder.resolveWorkerReviewAssignments(ctx, run, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-other-worker", WorkerJobID: "job-105"},
	}); len(wrongChild) != 0 {
		t.Fatalf("mismatched child session got assignments %v, want empty", wrongChild)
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
		ReviewAssignments: gotAssigns,
		Reviews:           revSrc,
	})
	subjs, err := workerReaders.ReviewSubjects(ctx, recordrelations.Request{})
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
