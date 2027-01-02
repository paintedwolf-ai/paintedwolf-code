package integration

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCoordinatorListByCanonicalPath(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "scan.db")

	store := scan.NewSQLStore(sqlDB)
	coord := newTestCoordinator(t, store, nil)
	projectDir := t.TempDir()

	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("coord-list-scan-%d", i)
		rec := api.CodeScan{
			ID:            id,
			CanonicalPath: projectDir,
			Categories:    []api.ScanCategory{api.ScanCategorySecurity},
			Status:        api.CodeScanStatusComplete,
			CreatedAt:     time.Now().UTC().Add(time.Duration(i) * time.Second),
		}
		if err := store.Runs.Insert(context.Background(), rec, nil, ""); err != nil {
			testutil.FailErr(t, "store.Insert failed", err)
		}
		finding := findingstest.Finding("rule-a", api.FindingLevelHigh, "stored finding", "app.go", i+1)
		testutil.FailErr(t, "SaveIngest "+id, store.Findings.SaveIngest(context.Background(), id, evidence.Record{
			Artifacts: map[string]any{
				"findings":        []api.SecurityFinding{finding},
				"findings_count":  1,
				"findings_stored": 1,
			},
		}))
	}

	listPage, err := coord.ListPage(context.Background(), []string{projectDir}, scan.PageQuery{Limit: 2})
	testutil.FailErr(t, "coord.ListPage failed", err)
	list := listPage.Scans
	if len(list) != 2 {
		t.Fatalf("len = %d want 2", len(list))
	}
	for i, item := range list {
		if item.Findings != nil || len(item.Result) != 0 {
			t.Fatalf("list[%d] (%s) leaked detailed evidence: findings=%d result=%d", i, item.ID, len(item.Findings), len(item.Result))
		}
		if item.FindingsCount != 1 {
			t.Fatalf("list[%d] (%s) findings_count = %d, want 1", i, item.ID, item.FindingsCount)
		}
	}
}
