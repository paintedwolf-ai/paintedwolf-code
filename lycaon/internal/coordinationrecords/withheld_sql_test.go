package coordinationrecords

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	workflowcomposition "github.com/lycaon/lycaon/internal/workflow/composition"
	"github.com/lycaon/lycaon/pkg/api"
)

type reachRecordsBroker struct {
	readers *recordrelations.Readers
	reach   *recordrelations.Reach
}

func (b reachRecordsBroker) Open(_ context.Context, operand string, _ bool) (*shell.Lease, error) {
	return &shell.Lease{
		RootID:        "records",
		ReadOnly:      true,
		New:           true,
		Memory:        true,
		Records:       true,
		RecordReaders: b.readers,
		Reach:         b.reach,
		Validate:      func(context.Context) error { return nil },
		Close:         func() error { return nil },
	}, nil
}

func (reachRecordsBroker) Guard(_ context.Context, _ []string, fn func() error) error { return fn() }

func (reachRecordsBroker) Publish(_ context.Context, _ []string, fn func() error) error { return fn() }

func queryRowsAndWithheld(t *testing.T, deps Deps, reach *recordrelations.Reach, sqlText string) (rows [][]any, withheldRelations []string, execErr error) {
	t.Helper()
	readers := &recordrelations.Readers{}
	Bind(readers, deps)
	conn, err := shell.OpenReader(t.Context(), shell.Invocation{
		Args:   []string{"records.db"},
		Broker: reachRecordsBroker{readers: readers, reach: reach},
		Budget: noBudget{},
	})
	if err != nil {
		t.Fatalf("open records reader: %v", err)
	}
	defer func() { _ = conn.Close() }()

	cur, err := conn.Execute(sqlText, shell.Parameters{})
	if err != nil {
		return nil, nil, err
	}
	for {
		row, err := cur.Next()
		if err != nil {
			t.Fatalf("next %q: %v", sqlText, err)
		}
		if row == nil {
			break
		}
		copied := make([]any, len(row))
		copy(copied, row)
		rows = append(rows, copied)
	}
	if err := cur.Close(); err != nil {
		t.Fatalf("close %q: %v", sqlText, err)
	}

	covCur, err := conn.Execute("SELECT relation, reason, count FROM coverage WHERE reason = 'withheld'", shell.Parameters{})
	if err != nil {
		t.Fatalf("query coverage: %v", err)
	}
	defer func() { _ = covCur.Close() }()
	for {
		row, err := covCur.Next()
		if err != nil {
			t.Fatalf("next coverage: %v", err)
		}
		if row == nil {
			break
		}
		rel, ok := row[0].(string)
		if !ok || rel == "" {
			t.Fatalf("withheld coverage relation = %#v, want non-empty string", row[0])
		}
		withheldRelations = append(withheldRelations, rel)
		if cnt, ok := row[2].(int64); !ok || cnt != 1 {
			t.Fatalf("withheld coverage count = %#v, want int64(1)", row[2])
		}
	}
	return rows, withheldRelations, nil
}

func buildWithheldSQLSources(includeHiddenRoot bool) (Deps, *stubWorkerSource, *stubOverlaySource, *stubReviewSource) {
	wSrc := &stubWorkerSource{
		workers: []api.BoardWorker{
			{WorkerID: "w-1", Name: "alpha", AgentType: "implementer", State: api.WorkerStateWorking, UpdatedAt: "2026-12-22T01:00:00Z"},
			{WorkerID: "w-2", Name: "beta", AgentType: "implementer", State: api.WorkerStateWorking, UpdatedAt: "2026-12-22T02:00:00Z"},
		},
		tasks: []api.WorkerTask{
			{
				ID:             "job-1",
				WorkerRecordID: "w-1",
				Status:         api.WorkerStatusComplete,
				Files:          []string{"vis.go"},
			},
			{
				ID:             "job-2",
				WorkerRecordID: "w-2",
				Status:         api.WorkerStatusComplete,
				Files:          []string{"other.go"},
			},
		},
	}
	ovEntries := []OverlayPathEntry{
		{OverlayID: "ov-1", WorkerID: "w-1", RootID: "root-vis", Path: "vis.go", ChangeKind: "modified", Complete: true},
		{OverlayID: "ov-2", WorkerID: "w-2", RootID: "root-vis", Path: "other.go", ChangeKind: "modified", Complete: true},
	}
	revFacts1 := []ReviewSubjectFact{{ReviewPath: ReviewPath{RootID: "root-vis", Path: "vis.go"}, Kind: "file"}}
	if includeHiddenRoot {
		wSrc.tasks[0].Files = append(wSrc.tasks[0].Files, "@secret/hidden.go")
		ovEntries = append(ovEntries, OverlayPathEntry{OverlayID: "ov-1", WorkerID: "w-1", RootID: "root-hidden", Path: "hidden.go", ChangeKind: "modified", Complete: true})
		revFacts1 = append(revFacts1, ReviewSubjectFact{ReviewPath: ReviewPath{RootID: "root-hidden", Path: "hidden.go"}, Kind: "file"})
	}
	ovSrc := &stubOverlaySource{entries: ovEntries}
	revSrc := &stubReviewSource{
		subjects: []ReviewSubjectRecord{
			{RunID: "run-1", AssignmentID: "assign-1", JobID: "job-1", Purpose: "review", Facts: revFacts1},
			{RunID: "run-1", AssignmentID: "assign-2", JobID: "job-2", Purpose: "review", Facts: []ReviewSubjectFact{{ReviewPath: ReviewPath{RootID: "root-vis", Path: "other.go"}, Kind: "file"}}},
		},
	}
	base := Deps{
		SessionID:     "sess-coord",
		RootSessionID: "sess-coord",
		ActiveRunID:   "run-1",
		Roots:         []projectroot.RootRef{{ID: "root-vis", IsPrimary: true}, {ID: "root-hidden", Label: "secret"}},
		VisibleRoots:  map[string]bool{"root-vis": true},
		Workers:       wSrc,
		Overlays:      ovSrc,
		Reviews:       revSrc,
		WorkflowTemplates: workflowcomposition.TemplateCatalog{
			"wf-1": {ID: "wf-1", Description: "Build"},
		},
	}
	return base, wSrc, ovSrc, revSrc
}

type withheldSQLCase struct {
	name           string
	includeHid     bool
	onlyOwnSubject bool
	deps           func(Deps) Deps
	reach          *recordrelations.Reach
	relation       string
	sql            string
	wantRows       int
	wantWithheld   int
	wantFirstInt   *int64
	wantDenied     bool
}

// withheldSQLCases reads each relation as a coordinator, a worker, a reviewer and
// a worker without an identity.
func withheldSQLCases() []withheldSQLCase {
	allVisible := map[string]bool{"root-vis": true, "root-hidden": true}
	onlyVis := map[string]bool{"root-vis": true}

	coordReach := &recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		Topology: recordrelations.Topology{
			SessionID:           "sess-coord",
			RootSessionID:       "sess-coord",
			VisibleRoots:        onlyVis,
			ChildWorkerSessions: map[string]string{"w-1": "sess-w1", "w-2": "sess-w2"},
		},
	}
	workerReach := &recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		Topology: recordrelations.Topology{
			SessionID:     "sess-w1",
			RootSessionID: "sess-coord",
			WorkerID:      "w-1",
			IsWorker:      true,
			VisibleRoots:  onlyVis,
		},
	}
	reviewerReach := &recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		Topology: recordrelations.Topology{
			SessionID:         "sess-w1",
			RootSessionID:     "sess-coord",
			WorkerID:          "w-1",
			IsWorker:          true,
			VisibleRoots:      onlyVis,
			ReviewAssignments: map[string]bool{"assign-1": true},
		},
	}
	anonReach := &recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		Topology: recordrelations.Topology{
			SessionID:     "sess-anon",
			RootSessionID: "sess-coord",
			IsWorker:      true,
			VisibleRoots:  onlyVis,
		},
	}

	asWorker := func(d Deps) Deps {
		d.SessionID, d.IsWorker, d.WorkerID, d.WorkerJobID = "sess-w1", true, "w-1", "job-1"
		return d
	}
	asReviewer := func(d Deps) Deps {
		d = asWorker(d)
		d.ReviewAssignments = map[string]bool{"assign-1": true}
		return d
	}
	asAnon := func(d Deps) Deps {
		d.SessionID, d.IsWorker, d.WorkerID, d.WorkerJobID = "sess-anon", true, "", ""
		return d
	}
	withAllRoots := func(fn func(Deps) Deps) func(Deps) Deps {
		return func(d Deps) Deps {
			if fn != nil {
				d = fn(d)
			}
			d.VisibleRoots = allVisible
			return d
		}
	}

	oneInt := int64(1)
	return []withheldSQLCase{
		// Coordinator sees all rows with zero withheld when all roots are visible.
		{name: "coord/workers", deps: withAllRoots(nil), reach: coordReach, relation: "workers", sql: "SELECT * FROM workers", wantRows: 2, wantWithheld: 0},
		{name: "coord/worker_paths", deps: withAllRoots(nil), reach: coordReach, relation: "worker_paths", sql: "SELECT * FROM worker_paths", wantRows: 2, wantWithheld: 0},
		{name: "coord/overlay_paths", deps: withAllRoots(nil), reach: coordReach, relation: "overlay_paths", sql: "SELECT * FROM overlay_paths", wantRows: 2, wantWithheld: 0},
		{name: "coord/review_subjects", deps: withAllRoots(nil), reach: coordReach, relation: "review_subjects", sql: "SELECT * FROM review_subjects", wantRows: 2, wantWithheld: 0},
		{name: "coord/workflows", deps: withAllRoots(nil), reach: coordReach, relation: "workflows", sql: "SELECT * FROM workflows", wantRows: 1, wantWithheld: 0},

		// Worker: unfiltered worker-narrowed relations return own rows with zero withheld;
		// exact peer ID reports withheld; hidden folder stays 1 withheld; coordinator/reviewer-only
		// relations refuse with records_not_available.
		{name: "worker/workers/all", deps: asWorker, reach: workerReach, relation: "workers", sql: "SELECT * FROM workers", wantRows: 1, wantWithheld: 0},
		{name: "worker/workers/self", deps: asWorker, reach: workerReach, relation: "workers", sql: "SELECT * FROM workers WHERE worker_id = 'w-1'", wantRows: 1, wantWithheld: 0},
		{name: "worker/workers/peer", deps: asWorker, reach: workerReach, relation: "workers", sql: "SELECT * FROM workers WHERE worker_id = 'w-2'", wantRows: 0, wantWithheld: 1},
		{name: "worker/worker_paths/all", deps: asWorker, reach: workerReach, relation: "worker_paths", sql: "SELECT * FROM worker_paths", wantRows: 1, wantWithheld: 0},
		{name: "worker/worker_paths/self", deps: asWorker, reach: workerReach, relation: "worker_paths", sql: "SELECT * FROM worker_paths WHERE task_id = 'job-1'", wantRows: 1, wantWithheld: 0},
		{name: "worker/worker_paths/self_with_hidden_root", includeHid: true, deps: asWorker, reach: workerReach, relation: "worker_paths", sql: "SELECT * FROM worker_paths WHERE task_id = 'job-1'", wantRows: 1, wantWithheld: 1},
		{name: "worker/worker_paths/all_with_hidden_root", includeHid: true, deps: asWorker, reach: workerReach, relation: "worker_paths", sql: "SELECT * FROM worker_paths", wantRows: 1, wantWithheld: 1},
		{name: "worker/overlay_paths/all", deps: asWorker, reach: workerReach, relation: "overlay_paths", sql: "SELECT * FROM overlay_paths", wantRows: 1, wantWithheld: 0},
		{name: "worker/overlay_paths/self", deps: asWorker, reach: workerReach, relation: "overlay_paths", sql: "SELECT * FROM overlay_paths WHERE worker_id = 'w-1'", wantRows: 1, wantWithheld: 0},
		{name: "worker/overlay_paths/self_with_hidden_root", includeHid: true, deps: asWorker, reach: workerReach, relation: "overlay_paths", sql: "SELECT * FROM overlay_paths WHERE worker_id = 'w-1'", wantRows: 1, wantWithheld: 1},
		{name: "worker/overlay_paths/all_with_hidden_root", includeHid: true, deps: asWorker, reach: workerReach, relation: "overlay_paths", sql: "SELECT * FROM overlay_paths", wantRows: 1, wantWithheld: 1},
		{name: "worker/review_subjects/all", deps: asWorker, reach: workerReach, relation: "review_subjects", sql: "SELECT * FROM review_subjects", wantDenied: true},
		{name: "worker/workflows/all", deps: asWorker, reach: workerReach, relation: "workflows", sql: "SELECT * FROM workflows", wantDenied: true},

		// Reviewer: unfiltered worker-narrowed relations return own rows with zero withheld;
		// hidden folder stays 1 withheld; workflows refuses with records_not_available.
		{name: "reviewer/review_subjects/all", deps: asReviewer, reach: reviewerReach, relation: "review_subjects", sql: "SELECT * FROM review_subjects", wantRows: 1, wantWithheld: 0},
		{name: "reviewer/review_subjects/self", deps: asReviewer, reach: reviewerReach, relation: "review_subjects", sql: "SELECT * FROM review_subjects WHERE assignment_id = 'assign-1'", wantRows: 1, wantWithheld: 0},
		{name: "reviewer/review_subjects/peer", deps: asReviewer, reach: reviewerReach, relation: "review_subjects", sql: "SELECT * FROM review_subjects WHERE assignment_id = 'assign-2'", wantRows: 0, wantWithheld: 1},
		// A hidden fact alone keeps the visible fact and reports one withheld.
		{name: "reviewer/review_subjects/hidden_fact_alone", includeHid: true, onlyOwnSubject: true, deps: asReviewer, reach: reviewerReach, relation: "review_subjects", sql: "SELECT json_array_length(facts) FROM review_subjects WHERE assignment_id = 'assign-1'", wantRows: 1, wantWithheld: 1, wantFirstInt: &oneInt},
		{name: "reviewer/review_subjects/all_with_hidden_root", includeHid: true, deps: asReviewer, reach: reviewerReach, relation: "review_subjects", sql: "SELECT * FROM review_subjects", wantRows: 1, wantWithheld: 1},
		{name: "reviewer/review_subjects/no_active_run", deps: func(d Deps) Deps {
			d = asReviewer(d)
			d.ActiveRunID = ""
			return d
		}, reach: reviewerReach, relation: "review_subjects", sql: "SELECT * FROM review_subjects", wantRows: 0, wantWithheld: 1},
		{name: "reviewer/review_subjects/different_active_run", deps: func(d Deps) Deps {
			d = asReviewer(d)
			d.ActiveRunID = "run-other"
			return d
		}, reach: reviewerReach, relation: "review_subjects", sql: "SELECT * FROM review_subjects", wantRows: 0, wantWithheld: 0},
		{name: "reviewer/review_subjects/missing_job_id", deps: func(d Deps) Deps {
			d = asReviewer(d)
			d.WorkerJobID = ""
			return d
		}, reach: reviewerReach, relation: "review_subjects", sql: "SELECT * FROM review_subjects", wantRows: 0, wantWithheld: 1},
		{name: "reviewer/workers/all", deps: asReviewer, reach: reviewerReach, relation: "workers", sql: "SELECT * FROM workers", wantRows: 1, wantWithheld: 0},
		{name: "reviewer/worker_paths/all", deps: asReviewer, reach: reviewerReach, relation: "worker_paths", sql: "SELECT * FROM worker_paths", wantRows: 1, wantWithheld: 0},
		{name: "reviewer/overlay_paths/all", deps: asReviewer, reach: reviewerReach, relation: "overlay_paths", sql: "SELECT * FROM overlay_paths", wantRows: 1, wantWithheld: 0},
		{name: "reviewer/workflows/all", deps: asReviewer, reach: reviewerReach, relation: "workflows", sql: "SELECT * FROM workflows", wantDenied: true},

		// Worker without identity: 0 rows with zero withheld on unfiltered worker-narrowed
		// relations; reviewer/coordinator-only relations refuse with records_not_available.
		{name: "anon/workers", deps: asAnon, reach: anonReach, relation: "workers", sql: "SELECT * FROM workers", wantRows: 0, wantWithheld: 0},
		{name: "anon/worker_paths", deps: asAnon, reach: anonReach, relation: "worker_paths", sql: "SELECT * FROM worker_paths", wantRows: 0, wantWithheld: 0},
		{name: "anon/overlay_paths", deps: asAnon, reach: anonReach, relation: "overlay_paths", sql: "SELECT * FROM overlay_paths", wantRows: 0, wantWithheld: 0},
		{name: "anon/review_subjects", deps: asAnon, reach: anonReach, relation: "review_subjects", sql: "SELECT * FROM review_subjects", wantDenied: true},
		{name: "anon/workflows", deps: asAnon, reach: anonReach, relation: "workflows", sql: "SELECT * FROM workflows", wantDenied: true},
	}
}

// TestWithheldThroughSQLWithBoundReadersAndReach exercises coordinator, worker,
// reviewer, and missing-identity worker roles through real SQL with both bound
// readers and Reach attached, checking exact single withheld reporting when
// rows or folders are left out and zero withheld when the query asks only for
// the caller's own visible rows.
func TestWithheldThroughSQLWithBoundReadersAndReach(t *testing.T) {
	for _, tc := range withheldSQLCases() {
		t.Run(tc.name, func(t *testing.T) {
			deps, _, _, revSrc := buildWithheldSQLSources(tc.includeHid)
			if tc.onlyOwnSubject {
				revSrc.subjects = revSrc.subjects[:1]
			}
			if tc.deps != nil {
				deps = tc.deps(deps)
			}
			gotRows, gotWithheld, err := queryRowsAndWithheld(t, deps, tc.reach, tc.sql)
			if tc.wantDenied {
				if shell.Kind(err) != shell.RecordsNotAvailable {
					t.Fatalf("%s (%s): err=%v, want RecordsNotAvailable", tc.name, tc.sql, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("execute %q: %v", tc.sql, err)
			}
			if len(gotRows) != tc.wantRows || len(gotWithheld) != tc.wantWithheld {
				t.Fatalf("%s (%s): got rows=%d withheld=%v, want rows=%d withheld=%d", tc.name, tc.sql, len(gotRows), gotWithheld, tc.wantRows, tc.wantWithheld)
			}
			for _, rel := range gotWithheld {
				if rel != tc.relation {
					t.Fatalf("%s (%s): withheld relation = %q, want %q", tc.name, tc.sql, rel, tc.relation)
				}
			}
			if tc.wantFirstInt != nil {
				if len(gotRows) == 0 || len(gotRows[0]) == 0 {
					t.Fatalf("%s: missing first row/column", tc.name)
				}
				if got, ok := gotRows[0][0].(int64); !ok || got != *tc.wantFirstInt {
					t.Fatalf("%s: first value = %#v, want int64(%d)", tc.name, gotRows[0][0], *tc.wantFirstInt)
				}
			}
		})
	}
}
