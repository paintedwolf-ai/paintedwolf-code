package scanning

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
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
			{Roots: []projectroot.RootRef{{Path: "/a"}, {Path: ""}, {Path: "/b"}}},
			{Roots: []projectroot.RootRef{{Path: "/c"}}},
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
