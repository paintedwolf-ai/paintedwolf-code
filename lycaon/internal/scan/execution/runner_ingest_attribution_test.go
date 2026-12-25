package execution

import (
	"context"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/timelayout"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"

	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerseed"
	"github.com/lycaon/lycaon/pkg/api"
)

type attributionIngester struct {
	meta   scanbase.IngestMeta
	result *scanoutput.Result
}

func (i *attributionIngester) Ingest(_ context.Context, _ scanbase.ScanSource, result *scanoutput.Result, meta scanbase.IngestMeta) (evidence.Record, error) {
	i.meta = meta
	i.result = result
	return evidence.Record{}, nil
}

func TestRunnerIngestUsesExactLandingAttributionAndStablePaths(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, sqlDB, "parent", testdbseed.DefaultProjectID)
	projectDir := t.TempDir()
	now := timelayout.Format(time.Now().UTC())
	queue := worker.NewSQLServices(sqlDB, 1).Queue
	workerseed.Send(t, sqlDB, queue, api.WorkerTask{ID: "job-1", ParentSessionID: "parent", AgentType: "implementer", Prompt: "fixture", Brief: "fixture"})
	workerseed.Reach(t, sqlDB, queue, workerseed.Claim(t, queue, "job-1"), api.WorkerStatusComplete)
	store := scanbase.NewSQLStore(sqlDB)
	snapshots := testSnapshots(t, store)
	rec := api.CodeScan{
		ID: "scan-1", CanonicalPath: projectDir, Categories: []api.ScanCategory{api.ScanCategorySAST},
		ScannerID: "sast-one", Status: api.CodeScanStatusRunning, CreatedAt: time.Now().UTC(),
		DelegationID: "dep-1", SourceSnapshotID: publishTestSnapshot(t, snapshots, projectDir), Trigger: api.ScanTriggerLandedChange,
		ClaimToken: "claim-scan-1",
	}
	testutil.FailErr(t, "insert scan", store.Runs.Insert(t.Context(), rec, []string{filepath.Join(projectDir, "src")}, ""))
	_, err := sqlDB.ExecContext(t.Context(), `
		INSERT INTO landed_changes(
			id, worker_job_id, canonical_path, delegation_id, changed_paths_json,
			deleted_paths_json, scan_required, scan_id, created_at
		) VALUES ('landing-1', 'job-1', ?, 'dep-1', '["src/touched.go","src/deleted.go"]',
		          '["src/deleted.go"]', 1, 'scan-1', ?)
	`, projectDir, now)
	testutil.FailErr(t, "insert landing", err)

	// A scanner reports paths under the tree it was handed.
	scanner := &scanningRootScanner{id: "sast-one", categories: []api.ScanCategory{api.ScanCategorySAST}}
	ingester := &attributionIngester{}
	runner := NewRunner(store, &scantest.MockRegistry{Scanner: scanner}, ingester, scancfg.DefaultRunnerConfig(), nil)
	runner.Snapshots = snapshots
	runner.execute(t.Context(), &rec)

	if len(ingester.meta.TouchedPaths) != 2 || ingester.meta.TouchedPaths[0] != "src/touched.go" || ingester.meta.TouchedPaths[1] != "src/deleted.go" {
		t.Fatalf("ingest touched paths = %#v", ingester.meta.TouchedPaths)
	}
	if ingester.result == nil || ingester.result.Findings[0].Locations[0].URI != "src/touched.go" {
		t.Fatalf("ingest result paths = %#v", ingester.result)
	}
}

// Findings use paths relative to the supplied scan root.
type scanningRootScanner struct {
	id         string
	categories []api.ScanCategory
}

func (s *scanningRootScanner) ID() string                     { return s.id }
func (s *scanningRootScanner) Categories() []api.ScanCategory { return s.categories }

func (s *scanningRootScanner) Run(_ context.Context, req scanbase.ScanRequest) (*scanoutput.Result, error) {
	return &scanoutput.Result{Findings: []api.SecurityFinding{
		findingstest.Finding("rule-1", api.FindingLevelHigh, "finding",
			filepath.Join(req.ProjectDir, "src", "touched.go"), 3),
	}}, nil
}
