package integration

import (
	"context"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/requests"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestEnqueueMatchingScannersSetsScannerIDWhenUnambiguous(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")

	coord := newTestCoordinator(t, scan.NewSQLStore(sqlDB), staticHead{sha: "deadbeef"})
	reg := &fanOutMockRegistry{scanners: []scan.CodeScanner{
		&scantest.MockScanner{IDVal: "lycaon-sca", CategoryList: []api.ScanCategory{api.ScanCategorySCA}},
		&scantest.MockScanner{IDVal: "lycaon-secrets", CategoryList: []api.ScanCategory{api.ScanCategorySecret}},
	}}

	req := scan.EnqueueRequest{
		ProjectDir: t.TempDir(),
		Categories: []api.ScanCategory{api.ScanCategorySCA},
	}
	selection := scan.SelectedScanners(t.Context(), reg, req.ProjectDir).ForCategories(req.Categories)
	recs, err := requests.EnqueueMatchingScanners(context.Background(), coord, selection.Scanners(scan.LogUnreadSelection(t.Context(), req.ProjectDir)), req)
	testutil.FailErr(t, "EnqueueMatchingScanners failed", err)
	if len(recs) != 1 {
		t.Fatalf("scan count = %d, want 1", len(recs))
	}
	rec := recs[0]
	if rec.ScannerID != "lycaon-sca" {
		t.Fatalf("scanner_id = %q, want lycaon-sca", rec.ScannerID)
	}
}
