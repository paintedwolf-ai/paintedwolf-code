package coordinationrecords

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubOverlaySource struct {
	entries []OverlayPathEntry
}

func (s *stubOverlaySource) OverlayPaths(context.Context, string, string, string) ([]OverlayPathEntry, []recordrelations.Incomplete, error) {
	return s.entries, nil, nil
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

	rows, _, err := readers.OverlayPaths(t.Context(), recordrelations.Request{})
	if err != nil {
		t.Fatalf("read overlay_paths: %v", err)
	}
	if len(rows) != 4 {
		t.Fatalf("got %d overlay_paths rows, want 4", len(rows))
	}
	type place struct{ root, path string }
	byPlace, byPath := map[place]int{}, map[string]int{}
	for _, r := range rows {
		byPlace[place{r.RootId, r.Path}]++
		byPath[r.Path]++
	}
	if byPlace[place{"root-1", "shared.go"}] != 2 || byPlace[place{"root-1", "main.go"}] != 1 || byPlace[place{"root-2", "main.go"}] != 1 {
		t.Fatalf("changes by root and path = %v, want only shared.go changed twice", byPlace)
	}
	// Failing control: without the root, main.go of both roots counts as one file.
	if byPath["main.go"] != 2 {
		t.Fatalf("changes by path alone = %v, want main.go twice", byPath)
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

// TestJointReviewAuthorityAndStructuredRootProjection checks that structured Facts, Candidate, and rendered Subject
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
					{ID: "f-vis", Kind: "obligation", ReviewPath: ReviewPath{RootID: "root-visible", Path: "main.go"}, Detail: "visible root"},
					{ID: "f-hid", Kind: "obligation", ReviewPath: ReviewPath{RootID: "root-hidden", Path: "main.go"}, Detail: "hidden root"},
					{ID: "f-shared-path", Kind: "obligation", ReviewPath: ReviewPath{Path: "unbound/secret.go", Folders: []string{"root-visible", "root-hidden"}}, Detail: "one task in a hidden folder"},
					{ID: "f-folderless", Kind: "obligation", ReviewPath: ReviewPath{Path: "folderless.go"}},
					{ID: "f-opaque", Kind: "note", Detail: "opaque prose mentioning main.go must survive intact"},
				},
				Candidate: ReviewSubjectCandidate{
					Summary: "review candidate mentions main.go",
					Items: []ReviewCandidateItem{
						{ReviewPath: ReviewPath{RootID: "root-visible", Path: "main.go"}, Note: "ok"},
						{ReviewPath: ReviewPath{RootID: "root-hidden", Path: "secret.go"}, Note: "withheld"},
						{ReviewPath: ReviewPath{Path: "unbound-cand.go", Folders: []string{"root-hidden"}}, Note: "withheld"},
						{ReviewPath: ReviewPath{Path: "folderless-cand.go"}},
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
	coordRuns, _, err := coordReaders.ReviewRuns(t.Context(), recordrelations.Request{})
	if err != nil || len(coordRuns) != 1 || coordRuns[0].RunId != "run-1" {
		t.Fatalf("coordinator review_runs: got %+v err=%v", coordRuns, err)
	}
	coordSubjs, _, err := coordReaders.ReviewSubjects(t.Context(), recordrelations.Request{})
	if err != nil || len(coordSubjs) != 2 {
		t.Fatalf("coordinator review_subjects: len=%d err=%v", len(coordSubjs), err)
	}
	s0 := coordSubjs[0]
	if s0.Facts == nil || strings.Contains(*s0.Facts, "root-hidden") || strings.Contains(*s0.Facts, "unbound/secret.go") || !strings.Contains(*s0.Facts, "root-visible") {
		t.Fatalf("Facts failed structured root projection: %v", s0.Facts)
	}
	if s0.Candidate == nil || strings.Contains(*s0.Candidate, "secret.go") || strings.Contains(*s0.Candidate, "unbound-cand.go") || !strings.Contains(*s0.Candidate, "root-visible") {
		t.Fatalf("Candidate failed structured root projection: %v", s0.Candidate)
	}
	if strings.Contains(s0.Subject, "root-hidden") || strings.Contains(s0.Subject, "secret.go") || strings.Contains(s0.Subject, "unbound/secret.go") || strings.Contains(s0.Subject, "unbound-cand.go") {
		t.Fatalf("Subject leaked excluded or unbound-root path: %q", s0.Subject)
	}
	if !strings.Contains(s0.Subject, "\nfolderless.go (obligation)") || !strings.Contains(s0.Subject, "\nfolderless-cand.go") {
		t.Fatalf("paths without a recorded folder missing: %q", s0.Subject)
	}
	if !strings.Contains(s0.Subject, "opaque prose mentioning main.go must survive intact") {
		t.Fatalf("legitimate rootless fact mangled by subject rendering: %q", s0.Subject)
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
	wSubjs, _, err := workerReaders.ReviewSubjects(t.Context(), recordrelations.Request{})
	if err != nil || len(wSubjs) != 1 || wSubjs[0].AssignmentId != "assign-1" {
		t.Fatalf("worker review_subjects: got %+v err=%v", wSubjs, err)
	}

	// Swapped assignment under an actual worker (job-rev-1 granted assign-2 belonging to job-rev-2) MUST fail closed.
	swappedReaders := &recordrelations.Readers{}
	Bind(swappedReaders, Deps{
		SessionID:         "sess-worker-1",
		RootSessionID:     "sess-coord",
		IsWorker:          true,
		WorkerID:          "w-rev-1",
		WorkerJobID:       "job-rev-1",
		ActiveRunID:       "run-1",
		VisibleRoots:      map[string]bool{"root-visible": true},
		ReviewAssignments: map[string]bool{"assign-2": true},
		Reviews:           revSrc,
	})
	if swappedSubjs, _, err := swappedReaders.ReviewSubjects(t.Context(), recordrelations.Request{}); err != nil || len(swappedSubjs) != 0 {
		t.Fatalf("swapped assignment under worker saw %d subjects, want 0 (err=%v)", len(swappedSubjs), err)
	}

	// Missing ANY required identity (WorkerID, WorkerJobID, ActiveRunID, or ReviewAssignments) MUST fail closed.
	missingCases := []struct {
		name string
		deps Deps
	}{
		{
			name: "missing_worker_id",
			deps: Deps{SessionID: "sess-w", RootSessionID: "sess-coord", IsWorker: true, WorkerJobID: "job-rev-1", ActiveRunID: "run-1", VisibleRoots: map[string]bool{"root-visible": true}, ReviewAssignments: map[string]bool{"assign-1": true}, Reviews: revSrc},
		},
		{
			name: "missing_job_id",
			deps: Deps{SessionID: "sess-w", RootSessionID: "sess-coord", IsWorker: true, WorkerID: "w-rev-1", ActiveRunID: "run-1", VisibleRoots: map[string]bool{"root-visible": true}, ReviewAssignments: map[string]bool{"assign-1": true}, Reviews: revSrc},
		},
		{
			name: "missing_active_run_id",
			deps: Deps{SessionID: "sess-w", RootSessionID: "sess-coord", IsWorker: true, WorkerID: "w-rev-1", WorkerJobID: "job-rev-1", VisibleRoots: map[string]bool{"root-visible": true}, ReviewAssignments: map[string]bool{"assign-1": true}, Reviews: revSrc},
		},
		{
			name: "missing_assignments",
			deps: Deps{SessionID: "sess-w", RootSessionID: "sess-coord", IsWorker: true, WorkerID: "w-rev-1", WorkerJobID: "job-rev-1", ActiveRunID: "run-1", VisibleRoots: map[string]bool{"root-visible": true}, Reviews: revSrc},
		},
	}
	for _, tc := range missingCases {
		r := &recordrelations.Readers{}
		Bind(r, tc.deps)
		got, _, err := r.ReviewSubjects(t.Context(), recordrelations.Request{})
		if err != nil || len(got) != 0 {
			t.Fatalf("%s: worker with incomplete identity saw %d review_subjects, want 0 (err=%v)", tc.name, len(got), err)
		}
	}
}

// A plain path that several tasks share is hidden by one folder out of reach,
// and by nothing else.
func TestAPathSharedByTasksIsHiddenByOneFolderOutOfReach(t *testing.T) {
	for name, tc := range map[string]struct {
		folders []string
		visible bool
	}{
		"no folder recorded":        {nil, true},
		"one in reach":              {[]string{"near"}, true},
		"two in reach":              {[]string{"near", "also-near"}, true},
		"one out of reach":          {[]string{"far"}, false},
		"in reach, then out of it":  {[]string{"near", "far"}, false},
		"out of reach, then inside": {[]string{"far", "near"}, false},
	} {
		readers := &recordrelations.Readers{}
		Bind(readers, Deps{
			SessionID: "sess-coord", ActiveRunID: "run-1", VisibleRoots: map[string]bool{"near": true, "also-near": true},
			Reviews: &stubReviewSource{subjects: []ReviewSubjectRecord{{
				AssignmentID: "assign-1", RunID: "run-1",
				Facts:     []ReviewSubjectFact{{ID: "f", Kind: "obligation", ReviewPath: ReviewPath{Path: "shared.go", Folders: tc.folders}}},
				Candidate: ReviewSubjectCandidate{Items: []ReviewCandidateItem{{ID: "f", ReviewPath: ReviewPath{Path: "shared.go", Folders: tc.folders}}}},
			}}},
		})
		rows, gaps, err := readers.ReviewSubjects(t.Context(), recordrelations.Request{})
		if err != nil || len(rows) != 1 || rows[0].Facts == nil || rows[0].Candidate == nil {
			t.Fatalf("%s: rows = %+v, err = %v", name, rows, err)
		}
		inFacts, inCandidate := strings.Contains(*rows[0].Facts, "shared.go"), strings.Contains(*rows[0].Candidate, "shared.go")
		if inFacts != tc.visible || inCandidate != tc.visible || (len(gaps) == 0) != tc.visible {
			t.Errorf("%s: path in facts %t, in candidate %t, gaps %+v, want it shown %t", name, inFacts, inCandidate, gaps, tc.visible)
		}
	}
}

// A damaged job still shows the paths that could be read, and the reader is told
// that there may be others.
func TestADamagedJobsPathsAreNamedAsIncomplete(t *testing.T) {
	readers := &recordrelations.Readers{}
	Bind(readers, Deps{SessionID: "sess-coord", Workers: &stubWorkerSource{tasks: []api.WorkerTask{
		{ID: "whole", Files: []string{"a.go"}},
		{ID: "damaged", Files: []string{"b.go"}, WorkspaceKind: api.WorkerWorkspaceKindUnreadable},
	}}})
	rows, gaps, err := readers.WorkerPaths(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read worker paths", err)
	want := []recordrelations.Incomplete{{Reason: recordrelations.ReasonUnreadable, Subject: "damaged", Count: 1}}
	if len(rows) != 2 || !slices.Equal(gaps, want) {
		t.Errorf("rows %+v, gaps %+v, want both jobs' paths and %+v", rows, gaps, want)
	}
}

// Results that share a path with one whose own changes cannot be read look like
// they share none, so the reader is told which result that is.
func TestAnUnreadPendingResultIsNamedAsIncomplete(t *testing.T) {
	gap := func(subject string, count int64) recordrelations.Incomplete {
		return recordrelations.Incomplete{Reason: recordrelations.ReasonUnreadable, Subject: subject, Count: count}
	}
	for name, tc := range map[string]struct {
		unknown *api.WorkerUnknownOverlap
		want    []recordrelations.Incomplete
	}{
		"all read":    {nil, nil},
		"no list":     {&api.WorkerUnknownOverlap{ListUnread: true}, []recordrelations.Incomplete{gap("sess-coord", 1)}},
		"two unnamed": {&api.WorkerUnknownOverlap{UnnamedCount: 2}, []recordrelations.Incomplete{gap("sess-coord", 2)}},
		"named and unnamed": {&api.WorkerUnknownOverlap{UnnamedCount: 1, Workers: []string{"parser", "tests"}},
			[]recordrelations.Incomplete{gap("sess-coord", 1), gap("parser", 1), gap("tests", 1)}},
	} {
		t.Run(name, func(t *testing.T) {
			readers := &recordrelations.Readers{}
			Bind(readers, Deps{SessionID: "sess-coord", Results: stubResults{changes: api.WorkerMergeResult{
				PathStatus: []api.WorkerPromotePathStatus{{Path: "a.go"}}, UnknownOverlap: tc.unknown,
			}}})
			rows, gaps, err := readers.ResultChanges(t.Context(), recordrelations.Request{Equal: map[string]any{"overlay_id": "result-1"}})
			testutil.FailErr(t, "read the changes of a result", err)
			if len(rows) != 1 || !slices.Equal(gaps, tc.want) {
				t.Errorf("rows %+v, gaps %+v, want one path and %+v", rows, gaps, tc.want)
			}
		})
	}
}

type stubResults struct {
	ResultSource
	changes api.WorkerMergeResult
}

func (s stubResults) Changes(context.Context, string, string) (api.WorkerMergeResult, error) {
	return s.changes, nil
}

// A path in no folder is withheld from a reader limited to some folders, and
// shown without a folder to every other.
func TestAWorkersPathInNoFolderIsWithheldNotLost(t *testing.T) {
	near := t.TempDir()
	outside := filepath.Join(t.TempDir(), "a.go")
	for name, tc := range map[string]struct {
		reach map[string]bool
		files []string
		want  []string
		gap   bool
	}{
		"limited, inside":        {map[string]bool{"near": true}, []string{"b.go"}, []string{"near:b.go"}, false},
		"limited, the folder":    {map[string]bool{"near": true}, []string{"."}, []string{"near:."}, false},
		"limited, outside":       {map[string]bool{"near": true}, []string{outside}, nil, true},
		"limited, climbs out":    {map[string]bool{"near": true}, []string{"b.go", "../a.go"}, []string{"near:b.go"}, true},
		"limited, other folder":  {map[string]bool{"far": true}, []string{"."}, nil, true},
		"unlimited, outside":     {nil, []string{outside}, []string{outside}, false},
		"unlimited, blank entry": {nil, []string{""}, nil, false},
		"unlimited, space name":  {nil, []string{" "}, []string{"near: "}, false},
	} {
		readers := &recordrelations.Readers{}
		Bind(readers, Deps{
			SessionID: "sess-coord", VisibleRoots: tc.reach, Roots: []projectroot.RootRef{{ID: "near", Label: "near", Path: near}},
			Workers: &stubWorkerSource{tasks: []api.WorkerTask{{ID: "job-1", WorkspaceRootID: "near", Files: tc.files}}},
		})
		rows, gaps, err := readers.WorkerPaths(t.Context(), recordrelations.Request{})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var got []string
		for _, row := range rows {
			if row.RootId == nil {
				got = append(got, row.Path)
				continue
			}
			got = append(got, *row.RootId+":"+row.Path)
		}
		if !slices.Equal(got, tc.want) || (len(gaps) != 0) != tc.gap {
			t.Errorf("%s: paths %v, gaps %+v, want %v and a gap %t", name, got, gaps, tc.want, tc.gap)
		}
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
	rows, _, err := readers.Workers(t.Context(), recordrelations.Request{
		Equal: map[string]any{"worker_id": "w-02"},
	})
	if err != nil || len(rows) != 0 {
		t.Fatalf("pushed equality widened worker reach: got %d rows err=%v", len(rows), err)
	}

	// Missing WorkerID on worker must fail closed across all own-only worker relations,
	// while retaining intentional shared grants (path_reservations).
	src.reservations = []api.BoardReservationEntry{{Path: "shared/lock.go", JobID: "job-01", LegLabel: "leg-1"}}
	anon := &recordrelations.Readers{}
	Bind(anon, Deps{SessionID: "child-anon", RootSessionID: "sess-1", IsWorker: true, Workers: src, Overlays: &stubOverlaySource{}})
	if anonRows, _, err := anon.Workers(t.Context(), recordrelations.Request{}); err != nil || len(anonRows) != 0 {
		t.Fatalf("worker with missing WorkerID saw %d workers rows, want 0 (err=%v)", len(anonRows), err)
	}
	if anonRounds, _, err := anon.WorkerRounds(t.Context(), recordrelations.Request{}); err != nil || len(anonRounds) != 0 {
		t.Fatalf("worker with missing WorkerID saw %d worker_rounds rows, want 0 (err=%v)", len(anonRounds), err)
	}
	if anonReports, _, err := anon.WorkerReports(t.Context(), recordrelations.Request{}); err != nil || len(anonReports) != 0 {
		t.Fatalf("worker with missing WorkerID saw %d worker_reports rows, want 0 (err=%v)", len(anonReports), err)
	}
	if anonPaths, _, err := anon.WorkerPaths(t.Context(), recordrelations.Request{}); err != nil || len(anonPaths) != 0 {
		t.Fatalf("worker with missing WorkerID saw %d worker_paths rows, want 0 (err=%v)", len(anonPaths), err)
	}
	if anonOverlays, _, err := anon.OverlayPaths(t.Context(), recordrelations.Request{}); err != nil || len(anonOverlays) != 0 {
		t.Fatalf("worker with missing WorkerID saw %d overlay_paths rows, want 0 (err=%v)", len(anonOverlays), err)
	}
	if anonRes, _, err := anon.PathReservations(t.Context(), recordrelations.Request{}); err != nil || len(anonRes) == 0 {
		t.Fatalf("worker with missing WorkerID saw %d path_reservations rows, want shared reservations retained (err=%v)", len(anonRes), err)
	}
}

// A coordinator reads its own words back from its workers. A row is marked only
// when it holds another's: copied text, or a worker's reason to wait.
func TestAWorkerRowIsMarkedByWhoWroteItsText(t *testing.T) {
	for name, tc := range map[string]struct {
		copied bool
		parked string
		marked bool
	}{
		"own words":       {},
		"copied text":     {copied: true, marked: true},
		"worker's reason": {parked: "the build", marked: true},
	} {
		t.Run(name, func(t *testing.T) {
			src := build45WorkerFixture()
			src.workers, src.records = src.workers[:1], src.records[:1]
			src.workers[0].ParkedReason, src.records[0].TextCopied = tc.parked, tc.copied
			readers := &recordrelations.Readers{}
			Bind(readers, Deps{SessionID: "sess-1", RootSessionID: "sess-1", Workers: src})
			rows, _, err := readers.Workers(t.Context(), recordrelations.Request{})
			testutil.FailErr(t, "read workers", err)
			if len(rows) != 1 || rows[0].RowUntrusted != tc.marked {
				t.Fatalf("rows %+v, want one with marked = %t", rows, tc.marked)
			}
		})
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
	rows, _, err := readers.Secrets(t.Context(), recordrelations.Request{})
	if err != nil || len(rows) != 1 || rows[0].Reference != "sec_ref_1" {
		t.Fatalf("read secrets: rows=%+v err=%v", rows, err)
	}
}
