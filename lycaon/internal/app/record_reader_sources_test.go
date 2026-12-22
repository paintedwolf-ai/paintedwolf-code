package app

import (
	"context"
	"errors"
	"fmt"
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
//   - resolves worker strictly from durable result, job, and round (never display name);
//   - preserves each path's own root (same relative path main.go in visible & excluded roots);
//   - distinguishes actual additions, modifications, and deletions from the checkpoint manifest;
//   - produces zero invented rows when checkpoint or result resolution is missing or fails.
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
	for _, job := range []struct{ id, child, resID, ckpt string }{
		{"job-1", "sess-child-1", "res-1", "ckpt-1"},
		{"job-2", "sess-child-2", "res-2", "ckpt-missing"},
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
	src := appOverlaySource{
		projectID: testdbseed.DefaultProjectID,
		tasks:     services.Tasks,
		records:   recStore,
		mergePlan: func(_ context.Context, _ string, _ []api.WorkerTask) *api.OverlayMergePlan {
			return &api.OverlayMergePlan{
				PendingCount: 3,
				Entries: []api.OverlayMergePlanEntry{
					// Deliberately mismatched display name to prove durable Result/Round identity is used.
					{OverlayID: "res-1", Worker: "wrong-display-name", ChangedPaths: []string{"main.go"}},
					// Checkpoint fails to load: must emit 0 rows, never a complete invented row.
					{OverlayID: "res-2", Worker: "builder-b", ChangedPaths: []string{"phantom.go"}},
					// Unknown result handle: must emit 0 rows.
					{OverlayID: "res-unknown", Worker: "builder-a", ChangedPaths: []string{"ghost.go"}},
				},
			}
		},
		checkpoints: stubCheckpointLoader{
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
		},
	}

	readers := &recordrelations.Readers{}
	coordinationrecords.Bind(readers, coordinationrecords.Deps{
		SessionID:    "sess-coord",
		VisibleRoots: map[string]bool{"root-vis": true},
		Overlays:     src,
	})
	rows, err := readers.OverlayPaths(ctx, recordrelations.Request{})
	if err != nil {
		t.Fatalf("OverlayPaths: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("got %d overlay_paths rows, want 3 (visible root only; no excluded root or invented rows): %+v", len(rows), rows)
	}
	gotKinds := map[string]string{}
	for _, r := range rows {
		if r.WorkerId != w1.WorkerID {
			t.Fatalf("row %s WorkerId = %q, want durable %q", r.Path, r.WorkerId, w1.WorkerID)
		}
		if r.RootId != "root-vis" {
			t.Fatalf("row %s leaked RootId %q, want only root-vis", r.Path, r.RootId)
		}
		if r.Complete != 1 {
			t.Fatalf("row %s Complete = %d, want 1", r.Path, r.Complete)
		}
		gotKinds[r.Path] = r.ChangeKind
	}
	if gotKinds["main.go"] != "added" || gotKinds["edited.go"] != "modified" || gotKinds["removed.go"] != "deleted" {
		t.Fatalf("change kinds = %v, want main.go=added edited.go=modified removed.go=deleted", gotKinds)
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
// appReviewSource and resolveWorkerReviewAssignments directly:
//   - binds each path through its source (never stamps activeRootID);
//   - separates identical relative paths across visible and excluded roots;
//   - preserves authorized structured candidate items while dropping opaque subject across partial redaction;
//   - preserves legitimate rootless facts;
//   - handles >100 bindings without silent truncation and resolves worker assignment via keyed lookup.
func TestAppReviewSourceRootProjectionCandidateAndKeyedLookup(t *testing.T) {
	ctx := t.Context()
	run := &api.WorkflowRun{ID: "run-9", SessionID: "sess-coord", CurrentPhase: "review"}

	// Build 105 bindings so we prove pagination past 100 and keyed lookup on binding #105.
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
					{ID: "ob-vis", Kind: "worker_scope", Subject: "opaque-visible-subject-leaking-secret.go", Paths: []string{"main.go"}, Tasks: []string{"task-vis"}},
					{ID: "ob-hid", Kind: "worker_scope", Subject: "opaque-hidden-subject", Paths: []string{"main.go"}, Tasks: []string{"task-hid"}},
					{ID: "ob-unbound", Kind: "worker_scope", Subject: "opaque-unbound-subject", Paths: []string{"unbound.go"}},
					{ID: "ob-rootless", Kind: "policy", Subject: "legitimate rootless policy check"},
				},
			},
			Candidate: api.CoverageReview{
				Revision: "cand-rev-105",
				Assessments: []api.CoverageAssessment{
					{ID: "ob-vis", Disposition: "satisfied", Reason: "visible reason"},
					{ID: "ob-hid", Disposition: "material_open", Reason: "hidden reason must not leak"},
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
			{ID: "root-vis", Path: "/repo/vis"},
			{ID: "root-hid", Path: "/repo/hid"},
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
	if strings.Contains(*s.Facts, "root-hid") || strings.Contains(*s.Facts, "unbound.go") {
		t.Fatalf("excluded or unbound path leaked into Facts: %s", *s.Facts)
	}
	if strings.Contains(*s.Facts, "opaque-visible-subject") || strings.Contains(s.Subject, "opaque-visible-subject") {
		t.Fatalf("opaque subject carried across path-bearing redaction: facts=%s subject=%s", *s.Facts, s.Subject)
	}
	if !strings.Contains(*s.Facts, "legitimate rootless policy check") {
		t.Fatalf("legitimate rootless fact missing: %s", *s.Facts)
	}
	if s.Candidate == nil || !strings.Contains(*s.Candidate, `"id":"ob-vis"`) || !strings.Contains(*s.Candidate, `"disposition":"satisfied"`) || !strings.Contains(*s.Candidate, `"id":"ob-rootless"`) {
		t.Fatalf("authorized structured candidate items missing: %v", s.Candidate)
	}
	if strings.Contains(*s.Candidate, "ob-hid") || strings.Contains(*s.Candidate, "hidden reason") {
		t.Fatalf("excluded candidate item leaked: %s", *s.Candidate)
	}
}
