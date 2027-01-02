package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/app/boards"
	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/app/workerruntime"
	"github.com/lycaon/lycaon/internal/board"
	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/findings/findingstest"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerroster"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowreview "github.com/lycaon/lycaon/internal/workflow/review"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

const recordsSeedTime = "2026-12-22T00:00:00Z"

// workerPair is two workers of sess-coord, recorded by a real store.
type workerPair struct {
	records       *workerrecords.Store
	coordinator   workerrecords.Actor
	first, second string
}

// newWorkerPair gives sess-child-1 and sess-child-2 one worker each.
func newWorkerPair(t *testing.T, sqlDB *db.Store) *workerPair {
	t.Helper()
	testdbseed.InsertSession(t, sqlDB, "sess-coord", testdbseed.DefaultProjectID)
	p := &workerPair{
		records:     workerrecords.New(sqlDB),
		coordinator: workerrecords.Actor{SessionID: "sess-coord", Role: workerrecords.RoleCoordinator, PrincipalID: "sess-coord"},
	}
	p.first = p.create(t, sqlDB, "builder-a", "sess-child-1")
	p.second = p.create(t, sqlDB, "builder-b", "sess-child-2")
	return p
}

func (p *workerPair) create(t *testing.T, sqlDB *db.Store, name, childSessionID string) string {
	t.Helper()
	testdbseed.InsertChildSession(t, sqlDB, childSessionID, "sess-coord")
	created, err := p.records.CreateWorker(t.Context(), p.coordinator, workerrecords.Op{ID: "op-" + name}, workerrecords.WorkerSpec{
		Name: name, AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: childSessionID,
	})
	testutil.FailErr(t, "CreateWorker "+name, err)
	return created.WorkerID
}

func (p *workerPair) admitRound(t *testing.T, sqlDB *db.Store, workerID, jobID string) {
	t.Helper()
	_, err := p.records.AdmitRound(t.Context(), p.coordinator, workerrecords.Op{ID: "op-round-" + jobID}, workerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: "local"})
	testutil.FailErr(t, "AdmitRound "+jobID, err)
	_, err = sqlDB.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'complete' WHERE id = ?`, jobID)
	testutil.FailErr(t, "finish job "+jobID, err)
}

// overlayFixture gives each worker one settled round with a result and one
// without. The first worker's checkpoint is readable and the second's is not.
type overlayFixture struct {
	*workerPair
	sqlDB  *db.Store
	tasks  *worker.TaskReads
	opened []string
	// unreadable names the workers whose results the merge plan could not read.
	unreadable []string
}

func newOverlayFixture(t *testing.T) *overlayFixture {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "overlay-adapter.db")
	f := &overlayFixture{workerPair: newWorkerPair(t, sqlDB), sqlDB: sqlDB}
	for _, job := range []struct {
		id, workerID, child, overlayID, checkpointID string
		hasResult                                    bool
	}{
		{"job-1", f.first, "sess-child-1", "res-1", "ckpt-1", true},
		{"job-1-missing", f.first, "sess-child-1", "res-1-missing", "", false},
		{"job-2", f.second, "sess-child-2", "res-2", "ckpt-missing", true},
		{"job-2-missing", f.second, "sess-child-2", "res-2-missing", "", false},
	} {
		_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO worker_jobs (
			id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, overlay_id, created_at
		) VALUES (?, ?, 'sess-coord', ?, 'implementer', 'pending', 'p', 'b', ?, ?)`,
			job.id, testdbseed.DefaultProjectID, job.child, job.overlayID, recordsSeedTime)
		testutil.FailErr(t, "insert job "+job.id, err)
		if job.hasResult {
			_, err = sqlDB.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`,
				job.overlayID, job.id, recordsSeedTime)
			testutil.FailErr(t, "insert result "+job.overlayID, err)
		}
		f.admitRound(t, sqlDB, job.workerID, job.id)
		_, err = sqlDB.ExecContext(t.Context(), `UPDATE worker_rounds SET settled_at = ?, checkpoint_id = ? WHERE job_id = ?`,
			recordsSeedTime, job.checkpointID, job.id)
		testutil.FailErr(t, "settle round "+job.id, err)
	}
	f.tasks = worker.NewSQLServices(sqlDB, 2).Tasks

	return f
}

func (f *overlayFixture) readPaths(_ context.Context, task *api.WorkerTask, round workerrecords.Round) ([]workspacebaseline.Change, error) {
	f.opened = append(f.opened, task.ID)
	if round.SealedCheckpoint() != "ckpt-1" {
		return nil, errors.New("corrupt manifest")
	}
	return []workspacebaseline.Change{
		{RootID: "root-vis", ScopeRel: "main.go", Kind: workspacebaseline.ChangeCreated},
		{RootID: "root-vis", ScopeRel: " main.go", Kind: workspacebaseline.ChangeModified},
		{RootID: "root-vis", ScopeRel: " ", Kind: workspacebaseline.ChangeDeleted},
		{RootID: "root-hid", ScopeRel: "main.go", Kind: workspacebaseline.ChangeCreated},
	}, nil
}

// overlayPaths reads overlay_paths for a merge plan, as the first worker or as
// the coordinator, with only root-vis visible.
func (f *overlayFixture) overlayPaths(t *testing.T, asWorker bool, req recordrelations.Request, plan ...api.OverlayMergePlanEntry) ([]recordrelations.OverlayPathsRow, []recordrelations.Incomplete, error) {
	t.Helper()
	source := appOverlaySource{
		projectID: testdbseed.DefaultProjectID,
		tasks:     f.tasks,
		records:   f.records,
		paths:     f.readPaths,
		mergePlan: func(context.Context, string, []api.WorkerTask) (overlayplan.Plan, error) {
			return overlayplan.Plan{OverlayMergePlan: api.OverlayMergePlan{PendingCount: len(plan), Entries: plan, UnreadableWorkers: f.unreadable}}, nil
		},
	}
	deps := coordinationrecords.Deps{SessionID: "sess-coord", VisibleRoots: map[string]bool{"root-vis": true}}
	if asWorker {
		source.isWorker, source.workerID, source.childSessionID = true, f.first, "sess-child-1"
		deps.SessionID, deps.RootSessionID = "sess-child-1", "sess-coord"
		deps.IsWorker, deps.WorkerID = true, f.first
	}
	deps.Overlays = source
	readers := &recordrelations.Readers{}
	coordinationrecords.Bind(readers, deps)
	return readers.OverlayPaths(t.Context(), req)
}

func TestOverlayPathsKeepReadableRowsAndNameOnlyRequestedGaps(t *testing.T) {
	for _, tc := range []struct {
		missing string
		worker  bool
	}{
		{"res-2", false},
		{"res-2-missing", false},
		{"res-1-missing", true},
	} {
		t.Run(tc.missing, func(t *testing.T) {
			f := newOverlayFixture(t)
			plan := []api.OverlayMergePlanEntry{{OverlayID: tc.missing}, {OverlayID: "res-1"}}
			rows, gaps, err := f.overlayPaths(t, tc.worker, recordrelations.Request{}, plan...)
			testutil.FailErr(t, "read partial overlays", err)
			want := recordrelations.Incomplete{Reason: recordrelations.ReasonUnreadable, Subject: tc.missing, Count: 1}
			if len(rows) != 3 || !slices.Contains(gaps, want) {
				t.Fatalf("rows %v, gaps %v, want three rows and %v", rows, gaps, want)
			}
			f.opened = nil
			req := recordrelations.Request{Equal: map[string]any{"overlay_id": "res-1"}}
			selected, gaps, err := f.overlayPaths(t, tc.worker, req, plan...)
			testutil.FailErr(t, "read selected overlay", err)
			if !slices.Equal(selected, rows) || !slices.Equal(f.opened, []string{"job-1"}) {
				t.Fatalf("filtered rows %v, opened %v", selected, f.opened)
			}
			for _, gap := range gaps {
				if gap.Reason != recordrelations.ReasonWithheld {
					t.Fatalf("unexpected gap %v", gap)
				}
			}
		})
	}
}

// A worker whose results cannot be read is a gap by name for a reader that may see it, and leaves
// the rows of the others alone.
func TestOverlayPathsNameAnUnreadableWorkerBesideTheOthers(t *testing.T) {
	f := newOverlayFixture(t)
	f.unreadable = []string{"builder-b"}
	named := recordrelations.Incomplete{Reason: recordrelations.ReasonUnreadable, Subject: "builder-b", Count: 1}
	isWithheld := func(gap recordrelations.Incomplete) bool { return gap.Reason == recordrelations.ReasonWithheld }
	for name, tc := range map[string]struct {
		worker   bool
		equal    map[string]any
		rows     int
		gap      bool
		withheld bool
	}{
		"coordinator":    {rows: 3, gap: true, withheld: true}, // one path is in a hidden folder
		"peer":           {worker: true, equal: map[string]any{"root_id": "root-vis"}, rows: 3},
		"peer by worker": {worker: true, equal: map[string]any{"worker_id": f.second}, withheld: true},
		"peer by result": {worker: true, equal: map[string]any{"overlay_id": "res-2"}, withheld: true},
		"own result":     {worker: true, equal: map[string]any{"overlay_id": "res-1-missing"}},
		"that worker":    {equal: map[string]any{"worker_id": f.second}, gap: true},
		"another worker": {equal: map[string]any{"worker_id": f.first}, rows: 3, withheld: true},
		"another result": {equal: map[string]any{"overlay_id": "res-1"}, rows: 3, withheld: true},
	} {
		t.Run(name, func(t *testing.T) {
			rows, gaps, err := f.overlayPaths(t, tc.worker, recordrelations.Request{Equal: tc.equal}, api.OverlayMergePlanEntry{OverlayID: "res-1"})
			testutil.FailErr(t, "read overlay paths", err)
			if len(rows) != tc.rows || slices.Contains(gaps, named) != tc.gap || slices.ContainsFunc(gaps, isWithheld) != tc.withheld {
				t.Fatalf("%d rows, gaps %v; want %d rows, the named gap %v and withheld %v", len(rows), gaps, tc.rows, tc.gap, tc.withheld)
			}
		})
	}
}

// A peer's unreadable overlays never disturb a worker's own rows, which name
// the recorded worker rather than the plan's display name.
func TestWorkerOverlayPathsCoverOnlyItsOwnVisibleChanges(t *testing.T) {
	f := newOverlayFixture(t)
	rows, gaps, err := f.overlayPaths(t, true, recordrelations.Request{},
		api.OverlayMergePlanEntry{OverlayID: "res-1", Worker: "wrong-display-name", ChangedPaths: []string{"main.go"}},
		api.OverlayMergePlanEntry{OverlayID: "res-2", Worker: "builder-b", ChangedPaths: []string{"phantom.go"}},
		api.OverlayMergePlanEntry{OverlayID: "res-2-missing", Worker: "builder-b", ChangedPaths: []string{"lost.go"}},
	)
	if err != nil {
		t.Fatalf("worker OverlayPaths failed due to denied peer: %v", err)
	}
	if len(gaps) != 1 || gaps[0].Reason != recordrelations.ReasonWithheld {
		t.Fatalf("worker gaps = %v", gaps)
	}
	if len(rows) != 3 {
		t.Fatalf("got %d overlay_paths rows, want 3: %+v", len(rows), rows)
	}
	gotKinds := map[string]string{}
	for _, r := range rows {
		if r.WorkerId != f.first {
			t.Fatalf("row %s WorkerId = %q, want durable %q", r.Path, r.WorkerId, f.first)
		}
		if r.RootId != "root-vis" {
			t.Fatalf("row %s leaked RootId %q, want only root-vis", r.Path, r.RootId)
		}
		if r.Complete != 1 {
			t.Fatalf("row %s Complete = %d, want %d", r.Path, r.Complete, 1)
		}
		gotKinds[r.Path] = r.ChangeKind
	}
	if gotKinds["main.go"] != "added" || gotKinds[" main.go"] != "modified" || gotKinds[" "] != "deleted" {
		t.Fatalf("wrong change kinds for literal names: %q", gotKinds)
	}
}

type stubReviewAssignmentsRepo struct {
	runstate.AssignmentsRepository
	bindings []reviewcoverage.Binding
	byID     map[string]reviewcoverage.Binding
}

func (r stubReviewAssignmentsRepo) ReviewInputRevision(_ context.Context, _ string) (int64, error) {
	return 1, nil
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

// manyReviewBindings returns 105 bindings, more than one page, whose last one
// carries every kind of path a reader may or may not be shown.
func manyReviewBindings(run *api.WorkflowRun) ([]reviewcoverage.Binding, map[string]reviewcoverage.Binding) {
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
					{ID: "ob-unresolved-task", Kind: "worker_scope", Subject: "unresolved-task-subject", Paths: []string{"partial.go"}, Tasks: []string{"task-vis", "task-missing"}},
					{ID: "ob-shared", Kind: "worker_scope", Subject: "shared-with-hidden-must-fail-closed", Paths: []string{"shared.go"}, Tasks: []string{"task-vis", "task-hid", "task-missing"}},
					{ID: "ob-unbound-qual", Kind: "worker_scope", Subject: "unbound-qualified-must-fail-closed", Paths: []string{"@unknown/escape.go"}, Tasks: []string{"task-vis"}},
					{ID: "ob-escape", Kind: "worker_scope", Subject: "traversal-must-fail-closed", Paths: []string{"../outside.go"}, Tasks: []string{"task-vis"}},
					{ID: "ob-unbound", Kind: "worker_scope", Subject: "opaque-unbound-subject", Paths: []string{"unbound.go"}},
					{ID: "ob-scan-vis", Kind: "source_changed", Paths: []string{"scanned.go"}, Scans: []string{"scan-vis"}},
					{ID: "ob-scan-hid", Kind: "source_changed", Paths: []string{"far.go"}, Scans: []string{"scan-hid"}},
					{ID: "ob-scan-both", Kind: "source_changed", Paths: []string{"both.go"}, Scans: []string{"scan-vis", "scan-hid"}},
					{ID: "ob-scan-denied", Kind: "source_changed", Paths: []string{"denied.go"}, Scans: []string{"scan-vis"}},
					{ID: "ob-scan-gone", Kind: "source_changed", Paths: []string{"gone.go"}, Scans: []string{"scan-gone"}},
					{ID: "ob-scan-at", Kind: "source_changed", Paths: []string{"@types/a.d.ts"}, Scans: []string{"scan-vis"}},
					{ID: "ob-scan-task", Kind: "source_changed", Paths: []string{"@types/a.d.ts"}, Tasks: []string{"task-vis"}, Scans: []string{"scan-vis"}},
					{ID: "ob-scan-label", Kind: "source_changed", Paths: []string{"@vis/closed.go"}, Scans: []string{"scan-hid"}},
					{ID: "ob-scan-labels", Kind: "source_changed", Paths: []string{"@vis/half-open.go"}, Scans: []string{"scan-vis", "scan-hid"}},
					{ID: "ob-scan-folder", Kind: "source_changed", Paths: []string{"."}, Scans: []string{"scan-vis"}},
					{ID: "ob-rootless", Kind: "policy", Subject: "legitimate rootless policy check"},
				},
			},
			Candidate: api.CoverageReview{
				Revision: "cand-rev-105",
				Assessments: []api.CoverageAssessment{
					{ID: "ob-vis", Disposition: "satisfied", Reason: "visible reason"},
					{ID: "ob-hid", Disposition: "material_open", Reason: "hidden reason must not leak"},
					{ID: "ob-unresolved-task", Disposition: "material_open", Reason: "unresolved task reason must not leak"},
					{ID: "ob-scan-vis", Disposition: "satisfied"},
					{ID: "ob-scan-hid", Disposition: "satisfied"},
					{ID: "ob-scan-denied", Disposition: "satisfied"},
					{ID: "ob-rootless", Disposition: "satisfied", Reason: "rootless reason survives"},
				},
			},
		},
	}
	bindings = append(bindings, targetBinding)
	bindings[0].Subject.Facts.Obligations = []reviewcoverage.Fact{{ID: "ob-nowhere", Kind: "worker_scope", Paths: []string{"../outside.go"}}}
	byID[targetBinding.ID] = targetBinding
	return bindings, byID
}

// TestAppReviewSourceRootProjectionCandidateAndKeyedLookup exercises
// appReviewSource and resolveReviewPathRoot:
//   - binds paths through canonical projectroot owner and positive task bindings;
//   - handles overlapping roots in either order;
//   - shows a plain path whose folder is not recorded without one;
//   - binds a scan's path to the scan's folder as it stands, a leading @ included, and
//     shows only files the reader may read;
//   - rejects unbound @label qualified paths and traversal escapes;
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
		gotRoot, gotRel := resolveReviewPathRoot(reviewcoverage.Fact{}, childFile, nil, roots)
		if gotRoot != "root-vis" || gotRel != "main.go" {
			t.Fatalf("overlapping root order %d: got (%q, %q), want (root-vis, main.go)", i, gotRoot, gotRel)
		}
	}

	bindings, byID := manyReviewBindings(run)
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
		readable: func(projectroot.RootRef) sourcerelations.Readable {
			return func(context.Context) (func(string) bool, error) {
				return func(rel string) bool { return rel != "denied.go" }, nil
			}
		},
		scanFolder: func(_ context.Context, id string) (string, error) {
			return map[string]string{"scan-vis": scanRootPath(childDir), "scan-hid": scanRootPath(hidDir)}[id], nil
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
	coordinator := &recordrelations.Readers{}
	coordinationrecords.Bind(coordinator, coordinationrecords.Deps{
		SessionID: "sess-coord", ActiveRunID: run.ID, Reviews: revSrc, Roots: revSrc.roots,
		VisibleRoots: map[string]bool{"root-parent": true, "root-vis": true, "root-hid": true},
	})
	nowhere, gaps, err := coordinator.ReviewSubjects(ctx, recordrelations.Request{Equal: map[string]any{"assignment_id": "job-001"}})
	if err != nil || len(nowhere) != 1 || len(gaps) != 1 || gaps[0].Reason != recordrelations.ReasonWithheld {
		t.Fatalf("a subject whose path is in no folder = %+v, gaps %+v, err %v, want it reported as withheld", nowhere, gaps, err)
	}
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
	for _, forbidden := range []string{"root-hid", "shared.go", "unresolved-task-subject", "opaque-unbound-subject", "escape.go", "outside.go", "opaque-visible-subject", "far.go", "both.go", "denied.go", "gone.go", "closed.go", "half-open.go"} {
		if strings.Contains(*s.Facts, forbidden) || strings.Contains(s.Subject, forbidden) {
			t.Errorf("forbidden token %q leaked into review subject: facts=%s subject=%s", forbidden, *s.Facts, s.Subject)
		}
	}
	for _, folderless := range []string{`{"id":"ob-unbound","kind":"worker_scope","path":"unbound.go"}`, `{"id":"ob-unresolved-task","kind":"worker_scope","path":"partial.go"}`} {
		if !strings.Contains(*s.Facts, folderless) {
			t.Fatalf("path without a recorded folder missing: %s in %s", folderless, *s.Facts)
		}
	}
	for id, path := range map[string]string{"ob-scan-vis": "scanned.go", "ob-scan-at": "@types/a.d.ts", "ob-scan-task": "@types/a.d.ts", "ob-scan-folder": "."} {
		if want := fmt.Sprintf(`{"id":%q,"kind":"source_changed","root_id":"root-vis","path":%q}`, id, path); !strings.Contains(*s.Facts, want) {
			t.Errorf("path of a scan without its folder: want %s in %s", want, *s.Facts)
		}
	}
	if !strings.Contains(*s.Facts, "legitimate rootless policy check") {
		t.Fatalf("legitimate rootless fact missing: %s", *s.Facts)
	}
	if s.Candidate == nil || !strings.Contains(*s.Candidate, `"id":"ob-vis"`) || !strings.Contains(*s.Candidate, `"disposition":"satisfied"`) || !strings.Contains(*s.Candidate, `"id":"ob-rootless"`) {
		t.Fatalf("authorized structured candidate items missing: %v", s.Candidate)
	}
	for _, forbidden := range []string{"ob-hid", "ob-scan-hid", "ob-scan-denied", "hidden reason", "unresolved task reason"} {
		if strings.Contains(*s.Candidate, forbidden) {
			t.Fatalf("forbidden candidate token %q leaked: %s", forbidden, *s.Candidate)
		}
	}

	// A lookup that fails ends the read; it never becomes an empty answer.
	offline := errors.New("lookup offline")
	assigns.WorkerTasks = func(context.Context, string) ([]api.WorkerTask, error) { return nil, offline }
	if _, _, err := workerReaders.ReviewSubjects(ctx, recordrelations.Request{}); !errors.Is(err, offline) {
		t.Errorf("subjects with unknown tasks: %v", err)
	}
	unknownRun := &recordrelations.Readers{}
	coordinationrecords.Bind(unknownRun, coordinationrecords.Deps{
		SessionID: "sess-coord", RootSessionID: "sess-coord", ActiveRunErr: offline, Reviews: revSrc,
	})
	for _, name := range []recordrelations.Name{recordrelations.ReviewRuns, recordrelations.ReviewAssignments, recordrelations.ReviewSubjects} {
		if _, _, err := unknownRun.ReadRows(ctx, name, recordrelations.Request{}); !errors.Is(err, offline) {
			t.Errorf("%s with an unknown run: %v", name, err)
		}
	}
}

// boundWorkerFixture runs SQL as a worker through the readers and reach the
// host binds. Each worker finished one job in a workspace with two visible roots
// and one outside root.
type boundWorkerFixture struct {
	database *db.Store
	*workerPair
	host     *serveBuilder
	boundary *sandbox.Boundary
	roots    []projectroot.RootRef
}

func newBoundWorkerFixture(t *testing.T) *boundWorkerFixture {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "bound-worker-reach.db")
	f := &boundWorkerFixture{database: sqlDB, workerPair: newWorkerPair(t, sqlDB)}
	testdbseed.InsertChildSession(t, sqlDB, "sess-child-anon", "sess-coord")

	rootA, rootB, rootHidden := t.TempDir(), t.TempDir(), t.TempDir()
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-a", rootA)
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-b", rootB)
	f.roots = []projectroot.RootRef{
		{ID: "root-a", Label: "alpha", Path: rootA},
		{ID: "root-b", Label: "beta", Path: rootB},
		{ID: "root-hid", Label: "hidden", Path: rootHidden, Outside: true},
	}
	f.finishJob(t, sqlDB, f.first, "job-1", "sess-child-1", []string{
		"pkg/a.go",
		"@beta/pkg/b.go",
		filepath.Join(rootB, "abs.go"),
		"@hidden/secret.go",
		filepath.Join(rootHidden, "secret_abs.go"),
		"../escape.go",
	})
	f.finishJob(t, sqlDB, f.second, "job-2", "sess-child-2", []string{"peer/other.go"})

	findingsStore := findingstest.Over(sqlDB, findings.NewSQLStore(sqlDB))
	_, err := findingsStore.Append(t.Context(), "sess-coord", "builder-a", "shared finding visible to team", "ref-1", "body")
	testutil.FailErr(t, "append finding", err)

	f.host = &serveBuilder{
		sessions: &sessions.Runtime{Manager: &session.Host{}},
		boards: &boards.Runtime{
			Findings: findingsStore.SQLStore,
			Snapshot: &board.SnapshotBuilder{
				NamedWorkers: func(_ context.Context, _ string) ([]api.BoardWorker, error) {
					return []api.BoardWorker{
						{WorkerID: f.first, Name: "builder-a", AgentType: "implementer", State: api.WorkerStateIdle, LatestJobID: "job-1", ChildSessionID: "sess-child-1", UpdatedAt: recordsSeedTime},
						{WorkerID: f.second, Name: "builder-b", AgentType: "implementer", State: api.WorkerStateIdle, LatestJobID: "job-2", ChildSessionID: "sess-child-2", UpdatedAt: recordsSeedTime},
					}, nil
				},
			},
		},
		workerRuntime: &workerruntime.Runtime{Tasks: worker.NewSQLServices(sqlDB, 2).Tasks, Records: f.records},
	}
	f.boundary = sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{recordsWorkerProfile()})
	return f
}

func (f *boundWorkerFixture) finishJob(t *testing.T, sqlDB *db.Store, workerID, jobID, childSessionID string, files []string) {
	t.Helper()
	filesJSON, err := json.Marshal(files)
	testutil.FailErr(t, "marshal files", err)
	resultJSON, err := json.Marshal(api.WorkerResult{
		Status:           "complete",
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete", Brief: "completed work"},
	})
	testutil.FailErr(t, "marshal result", err)
	_, err = sqlDB.ExecContext(t.Context(), `INSERT INTO worker_jobs (
		id, project_id, parent_session_id, child_session_id, workspace_root_id,
		agent_type, status, prompt, brief, files_json, result_json, created_at
	) VALUES (?, ?, 'sess-coord', ?, 'root-a', 'implementer', 'pending', 'p', 'b', ?, ?, ?)`,
		jobID, testdbseed.DefaultProjectID, childSessionID, string(filesJSON), string(resultJSON), recordsSeedTime)
	testutil.FailErr(t, "insert job "+jobID, err)
	f.admitRound(t, sqlDB, workerID, jobID)
	f.message(t, workerID, "op-message-"+jobID, "round one of "+jobID)
}

func (f *boundWorkerFixture) message(t *testing.T, workerID, opID, body string) {
	t.Helper()
	_, err := f.records.AppendMessage(t.Context(), f.coordinator, workerrecords.Op{ID: opID}, workerID, workerrecords.MessageSpec{Body: body})
	testutil.FailErr(t, "append message "+opID, err)
}

// open connects to records.db as one child session of the coordinator.
func (f *boundWorkerFixture) open(t *testing.T, childSessionID, jobID, workerID string) *shell.Reader {
	t.Helper()
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID:       childSessionID,
			ParentSessionID: "sess-coord",
			RootSessionID:   "sess-coord",
			ProjectID:       testdbseed.DefaultProjectID,
			WorkerJobID:     jobID,
			WorkerRecordID:  workerID,
		},
		Source: tools.InvocationSource{Roots: f.roots},
	}
	readers := &recordrelations.Readers{}
	f.host.recordReaders().bindCoordination(t.Context(), tctx, readers)
	reach, ok := f.boundary.ProfileRecordsReach(t.Context(), childSessionID, recordsWorkerProfile().ID, recordaccess.Topology(tctx))
	if !ok {
		t.Fatalf("no profile for record access in %s", childSessionID)
	}
	return openAppRecords(t, readers, &reach)
}

// queryRecords returns every row of a query, its columns joined by "|".
func queryRecords(t *testing.T, conn *shell.Reader, sql string) []string {
	t.Helper()
	cur, err := conn.Execute(sql, shell.Parameters{})
	testutil.FailErr(t, sql, err)
	defer func() { _ = cur.Close() }()
	var rows []string
	for {
		row, err := cur.Next()
		testutil.FailErr(t, "next row of "+sql, err)
		if len(row) == 0 {
			return rows
		}
		columns := make([]string, len(row))
		for i, value := range row {
			columns[i] = fmt.Sprint(value)
		}
		rows = append(rows, strings.Join(columns, "|"))
	}
}

func TestWorkerWithoutARecordReadsOnlySharedFindings(t *testing.T) {
	conn := newBoundWorkerFixture(t).open(t, "sess-child-anon", "job-unlinked", "")
	for table, want := range map[string]string{
		"workers":         "0",
		"worker_rounds":   "0",
		"worker_reports":  "0",
		"worker_paths":    "0",
		"shared_findings": "1",
	} {
		if got := queryRecords(t, conn, "SELECT COUNT(*) FROM "+table); !slices.Equal(got, []string{want}) {
			t.Errorf("worker without a record counted %v rows in %s, want %s", got, table, want)
		}
	}
}

func TestWorkerPathsNameTheRootThatHoldsEachFile(t *testing.T) {
	f := newBoundWorkerFixture(t)
	got := queryRecords(t, f.open(t, "sess-child-1", "job-1", f.first), `SELECT task_id, root_id, path, kind FROM worker_paths ORDER BY root_id, path, kind`)
	want := []string{
		"job-1|root-a|pkg/a.go|file",
		"job-1|root-b|abs.go|file",
		"job-1|root-b|pkg/b.go|file",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("multi-root worker_paths = %v, want %v", got, want)
	}

	// The task outlives its folder's place in the project.
	_, err := f.database.ExecContext(t.Context(), `DELETE FROM project_roots WHERE id = 'root-a'`)
	testutil.FailErr(t, "remove folder", err)
	f.roots = f.roots[1:]
	got = queryRecords(t, f.open(t, "sess-child-1", "job-1", f.first), `SELECT coalesce(root_id, 'folder unknown'), path FROM worker_paths ORDER BY path`)
	if want := []string{"root-b|abs.go", "folder unknown|pkg/a.go", "root-b|pkg/b.go"}; !slices.Equal(got, want) {
		t.Fatalf("worker_paths without the task's folder = %v, want %v", got, want)
	}
}

func TestLongWorkerConversationKeepsItsFirstMessage(t *testing.T) {
	f := newBoundWorkerFixture(t)
	for i := range workerrecords.MaxPageMessages + 5 {
		f.message(t, f.first, fmt.Sprintf("op-long-%d", i), "more")
	}
	_, history, err := f.host.recordReaders().newWorkerRosterSource(testdbseed.DefaultProjectID, "sess-coord").WorkerRounds(t.Context(), f.first)
	if err != nil || len(history) != workerrecords.MaxPageMessages+6 || history[len(history)-1].Body != "round one of job-1" {
		t.Fatalf("history has %d messages (%v), want every one back to the first", len(history), err)
	}
}

func TestOverlayPathsPropagatesPromotionMergePlanReadError(t *testing.T) {
	ctx := t.Context()

	t.Run("session_without_results_is_empty_without_error", func(t *testing.T) {
		sqlDB := testdbfixture.Open(t, "overlay-empty.db")
		testdbseed.InsertSession(t, sqlDB, "sess-empty", testdbseed.DefaultProjectID)
		recStore := workerrecords.New(sqlDB)
		tasks := worker.NewSQLServices(sqlDB, 2).Tasks
		roster := workerroster.Source{Reader: workerops.NewReader(recStore, tasks, nil, nil, nil)}

		source := appOverlaySource{
			projectID: testdbseed.DefaultProjectID,
			tasks:     tasks,
			records:   recStore,
			mergePlan: roster.MergePlan,
		}
		deps := coordinationrecords.Deps{
			SessionID:    "sess-empty",
			VisibleRoots: map[string]bool{"root-vis": true},
			Overlays:     source,
		}
		readers := &recordrelations.Readers{}
		coordinationrecords.Bind(readers, deps)

		rows, _, err := readers.OverlayPaths(ctx, recordrelations.Request{})
		testutil.FailErr(t, "empty session overlay_paths", err)
		if len(rows) != 0 {
			t.Fatalf("empty session overlay_paths = %+v, want empty", rows)
		}
	})

	t.Run("roster_read_failure_returns_error_not_empty", func(t *testing.T) {
		f := newOverlayFixture(t)
		closedDB := testdbfixture.Open(t, "overlay-roster-closed.db")
		testutil.FailErr(t, "close roster db", closedDB.Close())
		roster := workerroster.Source{Reader: workerops.NewReader(workerrecords.New(closedDB), f.tasks, nil, nil, nil)}

		source := appOverlaySource{
			projectID: testdbseed.DefaultProjectID,
			tasks:     f.tasks,
			records:   f.records,
			paths:     f.readPaths,
			mergePlan: roster.MergePlan,
		}
		deps := coordinationrecords.Deps{
			SessionID:    "sess-coord",
			VisibleRoots: map[string]bool{"root-vis": true},
			Overlays:     source,
		}
		readers := &recordrelations.Readers{}
		coordinationrecords.Bind(readers, deps)

		_, _, err := readers.OverlayPaths(ctx, recordrelations.Request{})
		var unavail *coordinationrecords.OverlayDataUnavailableError
		if !errors.As(err, &unavail) || unavail.Stage != "merge_plan" {
			t.Fatalf("err = %v, want OverlayDataUnavailableError(stage=merge_plan)", err)
		}
	})

	t.Run("unwired_sources_return_error", func(t *testing.T) {
		f := newOverlayFixture(t)
		for _, tc := range []struct {
			name   string
			source appOverlaySource
		}{
			{
				name: "nil_tasks",
				source: appOverlaySource{
					projectID: testdbseed.DefaultProjectID,
					records:   f.records,
				},
			},
			{
				name: "nil_records",
				source: appOverlaySource{
					projectID: testdbseed.DefaultProjectID,
					tasks:     f.tasks,
				},
			},
			{
				name: "nil_merge_plan",
				source: appOverlaySource{
					projectID: testdbseed.DefaultProjectID,
					tasks:     f.tasks,
					records:   f.records,
					mergePlan: nil,
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				deps := coordinationrecords.Deps{
					SessionID:    "sess-coord",
					VisibleRoots: map[string]bool{"root-vis": true},
					Overlays:     tc.source,
				}
				readers := &recordrelations.Readers{}
				coordinationrecords.Bind(readers, deps)

				_, _, err := readers.OverlayPaths(ctx, recordrelations.Request{})
				var unavail *coordinationrecords.OverlayDataUnavailableError
				if !errors.As(err, &unavail) || unavail.Stage != "merge_plan" {
					t.Fatalf("err = %v, want OverlayDataUnavailableError(stage=merge_plan)", err)
				}
			})
		}
	})
}

func TestProjectManifestPhasesMatchesResolveAdvanceTargetForRun(t *testing.T) {
	manifest := workflowdef.Manifest{
		ID:     "wf-test",
		Phases: []string{"plan", "work", "done"},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "plan", Next: "work"},
			{ID: "work", LoopExit: workflowdef.LoopExitSelf, ChildNext: "done"},
			{ID: "done", Terminal: true},
		},
	}

	parentID := "run-root"
	runs := []struct {
		name         string
		run          *api.WorkflowRun
		wantWorkNext string
	}{
		{
			name:         "root_run",
			run:          &api.WorkflowRun{ID: "run-root", CurrentPhase: "work"},
			wantWorkNext: "work",
		},
		{
			name:         "child_run",
			run:          &api.WorkflowRun{ID: "run-child", ParentRunID: &parentID, CurrentPhase: "work"},
			wantWorkNext: "done",
		},
	}

	for _, tc := range runs {
		t.Run(tc.name, func(t *testing.T) {
			rows := projectManifestPhases(tc.run, manifest)
			if len(rows) != len(manifest.PhaseDefs) {
				t.Fatalf("projected %d phases, want %d", len(rows), len(manifest.PhaseDefs))
			}
			for i, row := range rows {
				wantNext, _ := manifest.ResolveAdvanceTargetForRun(tc.run, row.PhaseID)
				if row.NextPhase != wantNext {
					t.Fatalf("phase %q (idx %d): NextPhase = %q, want %q", row.PhaseID, i, row.NextPhase, wantNext)
				}
				if row.PhaseID == "work" && row.NextPhase != tc.wantWorkNext {
					t.Fatalf("work phase NextPhase = %q, want %q", row.NextPhase, tc.wantWorkNext)
				}
			}
		})
	}
}

func TestAppReviewSourceRunsRequiresSummary(t *testing.T) {
	ctx := t.Context()
	// Before the review phase: Assignments.Summary returns nil, so review_runs
	// returns zero rows (never a placeholder row).
	manifest := workflowdef.Manifest{
		ID:      "wf-review",
		Version: "1.0.0",
		Phases:  []string{"implement", "review"},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "implement", Next: "review"},
			{ID: "review", Terminal: true, ReviewLoop: &workflowdef.ReviewLoopDef{RequiredAgents: []string{"reviewer"}}},
		},
	}
	resolver := &workflowcatalog.Resolver{
		Overlay: workflowdef.NewRegistry(map[string]workflowdef.Manifest{
			workflowdef.ManifestKey(manifest.ID, manifest.Version): manifest,
		}),
	}
	implementRun := &api.WorkflowRun{
		ID:              "run-rev-1",
		SessionID:       "sess-coord",
		WorkflowID:      manifest.ID,
		WorkflowVersion: manifest.Version,
		CurrentPhase:    "implement",
	}
	runRepo := &mutableWorkflowRunRepo{run: implementRun}
	workerTasks := func(context.Context, string) ([]api.WorkerTask, error) { return nil, nil }
	cov := &workflowreview.Coverage{
		Runs:        runRepo,
		Resolver:    resolver,
		Inventory:   emptyScanInventory{},
		WorkerTasks: workerTasks,
	}
	assigns := &workflowreview.Assignments{
		Runs:        runRepo,
		Records:     stubReviewAssignmentsRepo{},
		Resolver:    resolver,
		Coverage:    cov,
		Verdicts:    &workflowreview.Verdicts{Runs: runRepo, Resolver: resolver},
		WorkerTasks: workerTasks,
	}
	cov.Assignments = assigns

	readers := &recordrelations.Readers{}
	coordinationrecords.Bind(readers, coordinationrecords.Deps{
		SessionID:   "sess-coord",
		ActiveRunID: implementRun.ID,
		Reviews:     appReviewSource{assignments: assigns},
	})

	beforeRows, _, err := readers.ReviewRuns(ctx, recordrelations.Request{})
	if err != nil {
		t.Fatalf("ReviewRuns before review phase err = %v", err)
	}
	if len(beforeRows) != 0 {
		t.Fatalf("ReviewRuns before review phase = %+v, want 0 rows", beforeRows)
	}

	// Same run in the review phase: Summary returns a review summary, so
	// review_runs returns one row built from the summary.
	reviewRun := *implementRun
	reviewRun.CurrentPhase = "review"
	runRepo.run = &reviewRun

	inRows, _, err := readers.ReviewRuns(ctx, recordrelations.Request{})
	if err != nil {
		t.Fatalf("ReviewRuns in review phase err = %v", err)
	}
	if len(inRows) != 1 || inRows[0].RunId != reviewRun.ID || inRows[0].Phase != "review" {
		t.Fatalf("ReviewRuns in review phase = %+v, want 1 row for run-rev-1/review", inRows)
	}

	// Failed Summary read stays an error.
	assigns.WorkerTasks = func(context.Context, string) ([]api.WorkerTask, error) {
		return nil, errors.New("worker task store down")
	}
	cov.WorkerTasks = assigns.WorkerTasks
	if _, _, err := readers.ReviewRuns(ctx, recordrelations.Request{}); err == nil {
		t.Fatal("ReviewRuns with failing Summary = nil error, want error")
	}
}

type mutableWorkflowRunRepo struct {
	runstate.RunsRepository
	run *api.WorkflowRun
}

func (m *mutableWorkflowRunRepo) ActiveBySession(_ context.Context, _ string) (*api.WorkflowRun, error) {
	return m.run, nil
}

func (m *mutableWorkflowRunRepo) Get(_ context.Context, _ string) (*api.WorkflowRun, error) {
	return m.run, nil
}

func (m *mutableWorkflowRunRepo) GetScaffoldVars(_ context.Context, _ string) (map[string]any, error) {
	return map[string]any{}, nil
}

type emptyScanInventory struct{}

func (emptyScanInventory) RunScans(_ context.Context, _ string) ([]api.CodeScan, error) {
	return nil, nil
}

func (emptyScanInventory) Scan(_ context.Context, _ string) (*api.CodeScan, error) {
	return nil, nil
}
