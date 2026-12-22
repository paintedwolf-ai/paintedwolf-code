package coordinationrecords

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestOverlapsPerRoot proves identical relative paths in two roots are distinct
// overlay_paths rows and never overlap; keying by path alone fails the control.
func TestOverlapsPerRoot(t *testing.T) {
	src := &stubWorkerSource{
		tasks: []api.WorkerTask{
			{
				ID: "job-a", WorkerRecordID: "w-a", ResultHandle: "ov-a", WorkspaceRootID: "root-1",
				Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"main.go", "shared.go"}}},
			},
			{
				ID: "job-b", WorkerRecordID: "w-b", ResultHandle: "ov-b", WorkspaceRootID: "root-2",
				Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"main.go"}}},
			},
			{
				ID: "job-c", WorkerRecordID: "w-c", ResultHandle: "ov-c", WorkspaceRootID: "root-1",
				Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"shared.go"}}},
			},
		},
	}
	readers := &recordrelations.Readers{}
	Bind(readers, Deps{SessionID: "sess-1", Workers: src})

	rows, err := readers.OverlayPaths(t.Context(), recordrelations.Request{})
	if err != nil {
		t.Fatalf("read overlay_paths: %v", err)
	}
	if len(rows) != 4 {
		t.Fatalf("got %d overlay_paths rows, want 4", len(rows))
	}
	overlaps := OverlapsByRoot(rows)
	if len(overlaps) != 1 || overlaps[0].RootID != "root-1" || overlaps[0].Path != "shared.go" {
		t.Fatalf("got overlaps %+v, want only (root-1, shared.go)", overlaps)
	}

	// Failing control: keying by path alone falsely reports main.go as overlapping across root-1 and root-2.
	byPathOnly := map[string]map[string]bool{}
	for _, r := range rows {
		if byPathOnly[r.Path] == nil {
			byPathOnly[r.Path] = map[string]bool{}
		}
		byPathOnly[r.Path][r.OverlayId] = true
	}
	if len(byPathOnly["main.go"]) < 2 {
		t.Fatal("control failed: path-only keying did not collide on main.go across roots")
	}
}

type stubReviewSource struct {
	runs        []ReviewRunRecord
	assignments []ReviewAssignmentRecord
	subjects    []ReviewSubjectRecord
}

func (s *stubReviewSource) Runs(_ context.Context, _ string) ([]ReviewRunRecord, error) {
	return s.runs, nil
}
func (s *stubReviewSource) Assignments(_ context.Context, _ string) ([]ReviewAssignmentRecord, error) {
	return s.assignments, nil
}
func (s *stubReviewSource) Subjects(_ context.Context, _ string) ([]ReviewSubjectRecord, error) {
	return s.subjects, nil
}

// TestJointReviewAuthorityAndScopedReferencedSources satisfies Decision 181's
// joint review proof and verifies that referenced source paths in unreadable
// roots are withheld while the parent review stays visible.
func TestJointReviewAuthorityAndScopedReferencedSources(t *testing.T) {
	revSrc := &stubReviewSource{
		runs: []ReviewRunRecord{
			{RunID: "run-1", Phase: "review", Revision: "rev-1"},
		},
		assignments: []ReviewAssignmentRecord{
			{AssignmentID: "assign-1", RunID: "run-1", WorkID: "wk-1", Agent: "reviewer"},
			{AssignmentID: "assign-2", RunID: "run-1", WorkID: "wk-2", Agent: "reviewer"},
		},
		subjects: []ReviewSubjectRecord{
			{
				AssignmentID: "assign-1",
				RunID:        "run-1",
				Purpose:      "check auth",
				Subject:      "Inspect visible.go and secret-root/private.go",
				ReferencedPaths: []RootedPath{
					{RootID: "root-visible", Path: "visible.go"},
					{RootID: "root-hidden", Path: "secret-root/private.go"},
				},
			},
			{
				AssignmentID: "assign-2",
				RunID:        "run-1",
				Purpose:      "unassigned sibling",
				Subject:      "Sibling subject",
			},
		},
	}

	// Coordinator sees run, both assignments, and redacted subject (root-hidden withheld).
	coordReaders := &recordrelations.Readers{}
	Bind(coordReaders, Deps{
		SessionID:    "sess-coord",
		VisibleRoots: map[string]bool{"root-visible": true},
		Reviews:      revSrc,
	})
	coordRuns, err := coordReaders.ReviewRuns(t.Context(), recordrelations.Request{})
	if err != nil || len(coordRuns) != 1 {
		t.Fatalf("coordinator review_runs: len=%d err=%v", len(coordRuns), err)
	}
	coordSubjs, err := coordReaders.ReviewSubjects(t.Context(), recordrelations.Request{})
	if err != nil || len(coordSubjs) != 2 {
		t.Fatalf("coordinator review_subjects: len=%d err=%v", len(coordSubjs), err)
	}
	if !strings.Contains(coordSubjs[0].Subject, "visible.go") {
		t.Fatalf("visible root path unexpectedly stripped: %q", coordSubjs[0].Subject)
	}
	if strings.Contains(coordSubjs[0].Subject, "secret-root/private.go") {
		t.Fatalf("unreadable root path leaked through review_subjects: %q", coordSubjs[0].Subject)
	}

	// Assigned reviewer sees ONLY assign-1 subject, never assign-2 or review_runs.
	workerReaders := &recordrelations.Readers{}
	Bind(workerReaders, Deps{
		SessionID:         "sess-worker-1",
		RootSessionID:     "sess-coord",
		IsWorker:          true,
		WorkerID:          "w-rev-1",
		VisibleRoots:      map[string]bool{"root-visible": true},
		ReviewAssignments: map[string]bool{"assign-1": true},
		Reviews:           revSrc,
	})
	wRuns, err := workerReaders.ReviewRuns(t.Context(), recordrelations.Request{})
	if err != nil || len(wRuns) != 0 {
		t.Fatalf("worker review_runs should be empty: got %d err=%v", len(wRuns), err)
	}
	wSubjs, err := workerReaders.ReviewSubjects(t.Context(), recordrelations.Request{})
	if err != nil || len(wSubjs) != 1 || wSubjs[0].AssignmentId != "assign-1" {
		t.Fatalf("worker review_subjects: got %+v err=%v", wSubjs, err)
	}
	if strings.Contains(wSubjs[0].Subject, "secret-root/private.go") {
		t.Fatalf("worker saw withheld root path: %q", wSubjs[0].Subject)
	}
}

// TestPushedEqualityNeverWidensWorkerReach verifies that a worker querying
// WHERE worker_id = 'other-worker' receives zero rows.
func TestPushedEqualityNeverWidensWorkerReach(t *testing.T) {
	src := build45WorkerFixture()
	readers := &recordrelations.Readers{}
	Bind(readers, Deps{
		SessionID:     "child-01",
		RootSessionID: "sess-1",
		IsWorker:      true,
		WorkerID:      "w-01",
		Workers:       src,
	})
	rows, err := readers.Workers(t.Context(), recordrelations.Request{
		Equal: map[string]any{"worker_id": "w-02"},
	})
	if err != nil {
		t.Fatalf("read workers: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("pushed equality widened worker reach: got %d rows", len(rows))
	}
}

type stubSecretSource struct {
	items []secretcap.Metadata
}

func (s *stubSecretSource) List(_ context.Context, _, _ string) ([]secretcap.Metadata, error) {
	return s.items, nil
}

// TestSecretsHasNoValueColumn proves no reader or schema column exposes secret values.
func TestSecretsHasNoValueColumn(t *testing.T) {
	rel, ok := recordrelations.Lookup(string(recordrelations.Secrets))
	if !ok {
		t.Fatal("secrets relation missing from compiled catalog")
	}
	if slices.Contains(rel.Columns, "value") {
		t.Fatal("secrets relation must never declare a value column")
	}
	readers := &recordrelations.Readers{}
	Bind(readers, Deps{
		ProjectID:     "proj-1",
		ChatSessionID: "chat-1",
		Secrets: &stubSecretSource{items: []secretcap.Metadata{{
			Reference: "sec_ref_1",
			Name:      "API_KEY",
			Variable:  "API_KEY",
			Scope:     "project",
			Origin:    "generated",
			State:     "active",
			Version:   1,
			CreatedAt: "2026-12-22T00:00:00Z",
		}}},
	})
	rows, err := readers.Secrets(t.Context(), recordrelations.Request{})
	if err != nil || len(rows) != 1 || rows[0].Reference != "sec_ref_1" {
		t.Fatalf("read secrets: rows=%+v err=%v", rows, err)
	}
}
