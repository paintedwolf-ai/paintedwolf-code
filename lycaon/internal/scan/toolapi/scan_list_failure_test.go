package toolapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	scan "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type failedListCoordinator struct {
	scan.ScanCoordinator
	failure error
}

func (c *failedListCoordinator) ListPage(context.Context, []string, scan.PageQuery) (wire.CodeScanPage, error) {
	return wire.CodeScanPage{}, c.failure
}
func TestScanListPropagatesCoordinatorFailureWithoutInventingEmptyInventory(t *testing.T) {
	failure := errors.New("inventory unavailable")
	tc := tools.ToolContext{Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: t.TempDir(), IsPrimary: true}}}}
	result, err := (ResultViews{}).runScanList(t.Context(), nil, tc, &failedListCoordinator{failure: failure})
	if result != "" || !errors.Is(err, failure) {
		t.Fatalf("inventory result=%q err=%v", result, err)
	}
}

func TestScanListRefusesCallerSuppliedWorkspaceBeforeQueryingInventory(t *testing.T) {
	tc := tools.ToolContext{Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: t.TempDir(), IsPrimary: true}}}}
	result, err := (ResultViews{}).runScanList(t.Context(), map[string]any{"project_dir": t.TempDir()}, tc, nil)
	var reject *toolrejection.ToolReject
	if result != "" || !errors.As(err, &reject) || reject.Code != policycode.ScanProjectDirHost {
		t.Fatalf("workspace substitution result=%q err=%v", result, err)
	}
}

func TestScanListCountsOnlyVisibleRowsAcrossTheHundredRowPage(t *testing.T) {
	ctx := t.Context()
	store := scan.NewSQLStore(testdbfixture.Open(t, "scan-pages.db"))
	coord := scan.NewCoordinator(store, nil, nil)
	dir, err := scan.CanonicalPath(t.TempDir())
	testutil.FailErr(t, "resolve root", err)
	tctx := tools.ToolContext{Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "folder", Path: dir, IsPrimary: true}}}}
	views := ResultViews{Reads: store.Reads, FullPasses: store.FullPasses, ResolveScope: func(context.Context, tools.ToolContext) (CallerScope, error) {
		return CallerScope{ProjectID: "project", Folders: []AuthorizedFolder{{RootID: "folder", Incarnation: "current", CanonicalPath: dir}}}, nil
	}}
	now := time.Now().UTC()
	for i, incarnation := range []string{"current", "previous"} {
		testutil.FailErr(t, "create pass", store.FullPasses.InsertFullPass(ctx, scan.FullPassDraft{
			ID: incarnation, CanonicalPath: dir, Scanners: []string{"sast"}, StartOrder: int64(i + 1),
			Trigger: wire.ScanTriggerManual, RequestedAt: now,
			RequiredRoots: []scan.RequiredRoot{{ProjectID: "project", RootID: "folder", Incarnation: incarnation, CanonicalPath: dir}},
		}))
	}
	insert := func(incarnation string, i int) {
		t.Helper()
		testutil.FailErr(t, "insert scan", store.Runs.Insert(ctx, wire.CodeScan{
			ID: fmt.Sprintf("%s-%03d", incarnation, i), AssessmentID: incarnation, CanonicalPath: dir, ScannerID: "sast",
			Categories: []wire.ScanCategory{wire.ScanCategorySAST}, Status: wire.CodeScanStatusComplete, CreatedAt: now,
		}, nil, ""))
		now = now.Add(time.Second)
	}
	check := func(latest int) {
		t.Helper()
		body, err := views.runScanList(ctx, map[string]any{"limit": 100}, tctx, coord)
		testutil.FailErr(t, "read visible scans", err)
		var out ListScansResponse
		testutil.FailErr(t, "decode scan page", json.Unmarshal([]byte(body), &out))
		if out.Count != 100 || len(out.Scans) != 100 || out.Truncated != (latest >= 100) {
			t.Fatalf("latest=%d count=%d length=%d truncated=%t", latest, out.Count, len(out.Scans), out.Truncated)
		}
		for i, row := range out.Scans {
			if row.ID != fmt.Sprintf("current-%03d", latest-i) {
				t.Fatalf("latest=%d row %d = %q", latest, i, row.ID)
			}
		}
	}
	for i := range 100 {
		insert("current", i)
	}
	for i := range 110 {
		insert("previous", i)
	}
	check(99)
	insert("current", 100)
	check(100)
}
