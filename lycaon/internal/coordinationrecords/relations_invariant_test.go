package coordinationrecords

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/secretcap"
)

type stubOverlaySource struct {
	entries []OverlayPathEntry
}

func (s *stubOverlaySource) OverlayPaths(_ context.Context, _ string) ([]OverlayPathEntry, error) {
	return s.entries, nil
}

// TestOverlapsPerRoot proves overlay_paths resolves each path's own selected
// root from OverlaySource so identical relative paths in distinct roots never
// overlap; keying by path alone fails the control.
func TestOverlapsPerRoot(t *testing.T) {
	ovSrc := &stubOverlaySource{
		entries: []OverlayPathEntry{
			{OverlayID: "ov-a", WorkerID: "w-a", RootID: "root-1", Path: "main.go", ChangeKind: "modified", Complete: true},
			{OverlayID: "ov-a", WorkerID: "w-a", RootID: "root-1", Path: "shared.go", ChangeKind: "modified", Complete: true},
			{OverlayID: "ov-b", WorkerID: "w-b", RootID: "root-2", Path: "main.go", ChangeKind: "modified", Complete: true},
			{OverlayID: "ov-c", WorkerID: "w-c", RootID: "root-1", Path: "shared.go", ChangeKind: "modified", Complete: true},
		},
	}
	readers := &recordrelations.Readers{}
	Bind(readers, Deps{SessionID: "sess-1", Overlays: ovSrc})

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

	// Failing control: keying by path alone falsely collides on main.go across root-1 and root-2.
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

// TestJointReviewAuthorityAndStructuredRootProjection satisfies Decision 181
// and Decision 259 item 1: structured Facts, Candidate, and rendered Subject
// are projected per root before rendering; repeated relative paths under
// visible and excluded roots preserve the visible entry and opaque text without
// string replacement; mismatched runs and missing worker identities fail closed.
func TestJointReviewAuthorityAndStructuredRootProjection(t *testing.T) {
	revSrc := &stubReviewSource{
		runs: []ReviewRunRecord{
			{RunID: "run-1", Phase: "review", Revision: "rev-1"},
			{RunID: "run-foreign", Phase: "review", Revision: "rev-2"},
		},
		assignments: []ReviewAssignmentRecord{
			{AssignmentID: "assign-1", RunID: "run-1", WorkID: "wk-1", Agent: "reviewer"},
			{AssignmentID: "assign-2", RunID: "run-1", WorkID: "wk-2", Agent: "reviewer"},
			{AssignmentID: "assign-foreign", RunID: "run-foreign", WorkID: "wk-9", Agent: "reviewer"},
		},
		subjects: []ReviewSubjectRecord{
			{
				AssignmentID: "assign-1",
				RunID:        "run-1",
				JobID:        "job-rev-1",
				Purpose:      "check auth",
				Facts: []ReviewSubjectFact{
					{ID: "f-vis", Kind: "obligation", RootID: "root-visible", Path: "main.go", Detail: "visible root"},
					{ID: "f-hid", Kind: "obligation", RootID: "root-hidden", Path: "main.go", Detail: "hidden root"},
					{ID: "f-opaque", Kind: "note", Detail: "opaque prose mentioning main.go must survive intact"},
				},
				Candidate: ReviewSubjectCandidate{
					Summary: "review candidate mentions main.go",
					Items: []ReviewCandidateItem{
						{RootID: "root-visible", Path: "main.go", Note: "ok"},
						{RootID: "root-hidden", Path: "secret.go", Note: "withheld"},
					},
				},
			},
			{
				AssignmentID: "assign-2",
				RunID:        "run-1",
				JobID:        "job-rev-2",
				Purpose:      "unassigned sibling",
			},
			{
				AssignmentID: "assign-foreign",
				RunID:        "run-foreign",
				JobID:        "job-rev-1",
				Purpose:      "foreign run",
			},
		},
	}

	// Coordinator scoped to run-1 and root-visible.
	coordReaders := &recordrelations.Readers{}
	Bind(coordReaders, Deps{
		SessionID:    "sess-coord",
		ActiveRunID:  "run-1",
		VisibleRoots: map[string]bool{"root-visible": true},
		Reviews:      revSrc,
	})
	coordRuns, err := coordReaders.ReviewRuns(t.Context(), recordrelations.Request{})
	if err != nil || len(coordRuns) != 1 || coordRuns[0].RunId != "run-1" {
		t.Fatalf("coordinator review_runs: got %+v err=%v", coordRuns, err)
	}
	coordSubjs, err := coordReaders.ReviewSubjects(t.Context(), recordrelations.Request{})
	if err != nil || len(coordSubjs) != 2 {
		t.Fatalf("coordinator review_subjects: len=%d err=%v", len(coordSubjs), err)
	}
	s0 := coordSubjs[0]
	if s0.Facts == nil || strings.Contains(*s0.Facts, "root-hidden") || !strings.Contains(*s0.Facts, "root-visible") {
		t.Fatalf("Facts failed structured root projection: %v", s0.Facts)
	}
	if s0.Candidate == nil || strings.Contains(*s0.Candidate, "secret.go") || !strings.Contains(*s0.Candidate, "root-visible") {
		t.Fatalf("Candidate failed structured root projection: %v", s0.Candidate)
	}
	if strings.Contains(s0.Subject, "root-hidden") || strings.Contains(s0.Subject, "secret.go") {
		t.Fatalf("Subject leaked excluded root: %q", s0.Subject)
	}
	if !strings.Contains(s0.Subject, "opaque prose mentioning main.go must survive intact") {
		t.Fatalf("opaque text mangled by subject rendering: %q", s0.Subject)
	}
	if !strings.Contains(s0.Subject, "root-visible:main.go") {
		t.Fatalf("repeated relative path under visible root missing: %q", s0.Subject)
	}

	// Assigned reviewer sees ONLY assign-1 in run-1 for job-rev-1.
	workerReaders := &recordrelations.Readers{}
	Bind(workerReaders, Deps{
		SessionID:         "sess-worker-1",
		RootSessionID:     "sess-coord",
		IsWorker:          true,
		WorkerID:          "w-rev-1",
		WorkerJobID:       "job-rev-1",
		ActiveRunID:       "run-1",
		VisibleRoots:      map[string]bool{"root-visible": true},
		ReviewAssignments: map[string]bool{"assign-1": true, "assign-foreign": true},
		Reviews:           revSrc,
	})
	wSubjs, err := workerReaders.ReviewSubjects(t.Context(), recordrelations.Request{})
	if err != nil || len(wSubjs) != 1 || wSubjs[0].AssignmentId != "assign-1" {
		t.Fatalf("worker review_subjects: got %+v err=%v", wSubjs, err)
	}

	// Missing required worker identity MUST fail closed (never broaden scope).
	missingIDReaders := &recordrelations.Readers{}
	Bind(missingIDReaders, Deps{
		SessionID:         "sess-worker-anon",
		RootSessionID:     "sess-coord",
		IsWorker:          true,
		ActiveRunID:       "run-1",
		VisibleRoots:      map[string]bool{"root-visible": true},
		ReviewAssignments: map[string]bool{"assign-1": true},
		Reviews:           revSrc,
	})
	anonSubjs, err := missingIDReaders.ReviewSubjects(t.Context(), recordrelations.Request{})
	if err != nil || len(anonSubjs) != 0 {
		t.Fatalf("worker with missing identity must see 0 review_subjects, got %d err=%v", len(anonSubjs), err)
	}
}

// TestPushedEqualityNeverWidensWorkerReach verifies that a worker querying
// WHERE worker_id = 'other-worker' receives zero rows, and missing worker_id fails closed.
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
	if err != nil || len(rows) != 0 {
		t.Fatalf("pushed equality widened worker reach: got %d rows err=%v", len(rows), err)
	}

	// Missing WorkerID on worker must fail closed.
	anon := &recordrelations.Readers{}
	Bind(anon, Deps{SessionID: "child-anon", RootSessionID: "sess-1", IsWorker: true, Workers: src})
	if anonRows, err := anon.Workers(t.Context(), recordrelations.Request{}); err != nil || len(anonRows) != 0 {
		t.Fatalf("worker with missing WorkerID saw %d rows, want 0", len(anonRows))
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
