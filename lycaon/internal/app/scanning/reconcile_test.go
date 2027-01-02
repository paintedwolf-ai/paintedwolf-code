package scanning

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestScanTerminalAcknowledgementSurvivesFailedWorkflowDelivery(t *testing.T) {
	database := testdbfixture.Open(t, "scan-delivery.db")
	store := scan.NewSQLStore(database)
	for _, run := range []string{"first", "second"} {
		testdbseed.InsertWorkflowRun(t, database, run, run+"-session", testdbseed.DefaultProjectID)
	}
	testutil.FailErr(t, "insert completed scan", store.Runs.Insert(t.Context(), api.CodeScan{ID: "scan", CanonicalPath: "/fixture", ScannerID: "fixture", Status: api.CodeScanStatusComplete}, nil, ""))
	for _, run := range []string{"first", "second"} {
		testutil.FailErr(t, "bind scan to workflow", store.Runs.BindWorkflowRun(t.Context(), "scan", run))
	}
	failure := errors.New("workflow store unavailable")
	err := ReconcileTerminals(t.Context(), store, "scan", func(_ context.Context, run, kind string) error {
		if kind != scan.WorkflowObligationKind {
			t.Fatalf("terminal kind=%q", kind)
		}
		if run == "first" {
			return failure
		}
		return nil
	})
	if !errors.Is(err, failure) {
		t.Fatalf("terminal delivery=%v", err)
	}
	pending, err := store.Runs.PendingTerminalWorkflowBindings(t.Context(), "scan", 10)
	testutil.FailErr(t, "read retryable delivery", err)
	if len(pending) != 1 || pending[0].WorkflowRunID != "first" {
		t.Fatalf("pending delivery=%+v", pending)
	}
	calls := 0
	testutil.FailErr(t, "retry workflow delivery", ReconcileTerminals(t.Context(), store, "scan", func(_ context.Context, run, _ string) error {
		calls++
		if run != "first" {
			t.Fatalf("already acknowledged run redelivered:%q", run)
		}
		return nil
	}))
	pending, err = store.Runs.PendingTerminalWorkflowBindings(t.Context(), "scan", 10)
	testutil.FailErr(t, "read acknowledged delivery", err)
	if calls != 1 || len(pending) != 0 {
		t.Fatalf("retry calls=%d pending=%+v", calls, pending)
	}
}

func TestBindMovedFilesMatchesAffectedScanFolder(t *testing.T) {
	database := testdbfixture.Open(t, "bind-moved-multiroot.db")
	store := scan.NewSQLStore(database)
	testdbseed.InsertWorkflowRun(t, database, "wf-multi", "sess-multi", testdbseed.DefaultProjectID)

	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	t2 := t1.Add(time.Minute)

	// Folder A scan is clean and newest (bound[0]); folder B scan has a moved file.
	scanA := api.CodeScan{
		ID: "scan-a", CanonicalPath: "/repo/a", ScannerID: "lycaon-sast",
		Status: api.CodeScanStatusComplete, CoverageStatus: api.ScanCoverageComplete, CreatedAt: t0.Add(time.Second),
	}
	scanB := api.CodeScan{
		ID: "scan-b", CanonicalPath: "/repo/b", ScannerID: "lycaon-sast",
		Status: api.CodeScanStatusComplete, CoverageStatus: api.ScanCoveragePartial, CreatedAt: t0,
		Warnings: []api.ScanWarning{{Kind: api.ScanWarningSourceMoved, File: "app.go"}},
	}
	retryA := api.CodeScan{
		ID: "retry-a", CanonicalPath: "/repo/a", ScannerID: "lycaon-sast",
		Status: api.CodeScanStatusComplete, CoverageStatus: api.ScanCoverageComplete, CreatedAt: t1,
	}
	retryB := api.CodeScan{
		ID: "retry-b", CanonicalPath: "/repo/b", ScannerID: "lycaon-sast",
		Status: api.CodeScanStatusComplete, CoverageStatus: api.ScanCoverageComplete, CreatedAt: t2,
	}
	for _, sc := range []api.CodeScan{scanA, scanB, retryA, retryB} {
		testutil.FailErr(t, "insert "+sc.ID, store.Runs.Insert(t.Context(), sc, nil, ""))
	}
	// Persist the moved-file warning on scanB via result_json / warnings.
	_, err := database.ExecContext(t.Context(),
		`UPDATE code_scans SET result_json = '{"warnings":[{"kind":"source_moved","file":"app.go"}]}' WHERE id = 'scan-b'`)
	testutil.FailErr(t, "set moved warning on scan-b", err)
	for _, id := range []string{"scan-a", "scan-b"} {
		testutil.FailErr(t, "bind "+id, store.Runs.BindWorkflowRun(t.Context(), id, "wf-multi"))
	}

	fault := errors.New("the database is closed")
	err = BindMovedFiles(t.Context(), store, func(context.Context) ([]api.WorkflowRun, error) { return nil, fault }, retryB)
	if !errors.Is(err, fault) {
		t.Fatalf("a failed read of the runs returned %v", err)
	}
	// Another run that cannot be read keeps no scan from the readable one.
	runs := func(context.Context) ([]api.WorkflowRun, error) {
		return []api.WorkflowRun{{ID: "wf-multi"}}, &bootrecovery.ItemError{Kind: "workflow run", ID: "wf-other", Err: errors.New("bad variables")}
	}
	// A later scan of folder A must not bind to close folder B's moved file.
	testutil.FailErr(t, "BindMovedFiles retryA", BindMovedFiles(t.Context(), store, runs, retryA))
	bound, err := store.Reads.ListByWorkflowRunID(t.Context(), "wf-multi")
	testutil.FailErr(t, "ListByWorkflowRunID after retryA", err)
	for _, sc := range bound {
		if sc.ID == retryA.ID {
			t.Fatal("BindMovedFiles bound folder A scan for folder B moved file")
		}
	}

	// A later scan of folder B must bind even though bound[0] is folder A.
	testutil.FailErr(t, "BindMovedFiles retryB", BindMovedFiles(t.Context(), store, runs, retryB))
	bound, err = store.Reads.ListByWorkflowRunID(t.Context(), "wf-multi")
	testutil.FailErr(t, "ListByWorkflowRunID after retryB", err)
	foundRetryB := false
	for _, sc := range bound {
		if sc.ID == retryB.ID {
			foundRetryB = true
		}
	}
	if !foundRetryB {
		t.Fatalf("BindMovedFiles did not bind folder B retry scan; bound = %+v", bound)
	}
}

type stubProjectRegistry struct {
	project.Registry
	projects []project.Project
	err      error
}

func (s stubProjectRegistry) List(context.Context) ([]project.Project, error) {
	return s.projects, s.err
}

func TestAttachedProjectRootsListsEveryNonEmptyRoot(t *testing.T) {
	rootsFn := attachedProjectRoots(stubProjectRegistry{
		projects: []project.Project{
			{Roots: []project.Root{{Path: "/a"}, {Path: ""}, {Path: "/b"}}},
			{Roots: []project.Root{{Path: "/c"}}},
		},
	})
	got, err := rootsFn(t.Context())
	testutil.FailErr(t, "list attached roots", err)
	if !slices.Equal(got, []string{"/a", "/b", "/c"}) {
		t.Fatalf("roots = %v, want [/a /b /c]", got)
	}
	wantErr := errors.New("projects unavailable")
	if _, err := attachedProjectRoots(stubProjectRegistry{err: wantErr})(t.Context()); !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
}

func TestBuildRequiresWorkflowRunEntryIDWhenWorkflowRunsConfigured(t *testing.T) {
	_, err := Build(t.Context(), Dependencies{
		WorkflowRunsGet: func(context.Context, string) (*api.WorkflowRun, error) {
			return nil, nil
		},
	})
	if err == nil {
		t.Fatal("Build succeeded with WorkflowRunsGet set and WorkflowRunEntryID nil")
	}
}
