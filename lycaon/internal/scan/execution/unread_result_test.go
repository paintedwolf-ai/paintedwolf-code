package execution

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	"github.com/lycaon/lycaon/internal/scan/scantest"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/snapshottest"
	"github.com/lycaon/lycaon/pkg/api"
)

// A scan that reports a finding again leaves it open, also when what the scan
// stored cannot be read back. A result that is already unreadable at the commit
// fails the scan; the scan ends for everybody who waits for it.
func TestUnreadScanResultFixesNoFinding(t *testing.T) {
	for name, tc := range map[string]struct {
		during api.CodeScanStatus
		damage string
		end    api.CodeScanStatus
	}{
		"before the scan is complete": {api.CodeScanStatusRunning,
			`UPDATE code_scans SET ingest_json = '{"findings":"damaged"}' WHERE id = ? AND ingest_json != ''`,
			api.CodeScanStatusFailed},
		"after the scan is complete": {api.CodeScanStatusComplete,
			`UPDATE scan_run_facts SET target_paths_json = '{}' WHERE scan_id = ?`,
			api.CodeScanStatusComplete},
	} {
		t.Run(name, func(t *testing.T) {
			store := scanbase.NewSQLStore(testdbfixture.Open(t, "scan.db"))
			finding := findingstest.Finding("rule", api.FindingLevelHigh, "still there", "main.go", 1)
			scanner := &scantest.MockScanner{Result: &scanoutput.Result{FindingsCount: 1, Findings: []api.SecurityFinding{finding}}}
			runner := NewRunner(store, &scantest.MockRegistry{Scanner: scanner},
				&scanbase.IngesterImpl{Module: scancfg.DefaultModuleConfig()}, scancfg.DefaultRunnerConfig(), nil)
			runner.Snapshots = snapshottest.Open(t, store.DB(), t.TempDir())
			root := t.TempDir()
			writeScanSource(t, root, "main.go", "package main\n")
			snapshot := publishTestSnapshot(t, runner.Snapshots, root)
			ended := map[string]api.CodeScan{}
			runner.OnTerminal = func(_ context.Context, scan api.CodeScan) { ended[scan.ID] = scan }

			for _, id := range []string{"first", "again"} {
				testutil.FailErr(t, "insert scan", store.Runs.Insert(t.Context(), api.CodeScan{
					ID: id, CanonicalPath: root, ScannerID: scanner.ID(), Status: api.CodeScanStatusPending,
					Categories: scanner.Categories(), SourceSnapshotID: snapshot,
				}, nil, ""))
				job, err := store.Runs.ClaimNext(t.Context())
				testutil.FailErr(t, "claim scan", err)
				damaged := id == "first"
				store.SetEventOutbox(&completionOutbox{committed: func() {
					if damaged {
						return
					}
					var status string
					testutil.FailErr(t, "read status", store.DB().QueryRowContext(t.Context(), `SELECT status FROM code_scans WHERE id = ?`, id).Scan(&status))
					if api.CodeScanStatus(status) != tc.during {
						return
					}
					result, err := store.DB().ExecContext(t.Context(), tc.damage, id)
					testutil.FailErr(t, "damage result", err)
					rows, err := result.RowsAffected()
					testutil.FailErr(t, "count damaged rows", err)
					damaged = rows == 1
				}})
				runner.execute(t.Context(), job)
				if !damaged {
					t.Fatal("the stored result was never damaged")
				}
				want := api.CodeScanStatusComplete
				if id == "again" {
					want = tc.end
				}
				if ended[id].Status != want || ended[id].CompletedAt == nil {
					t.Errorf("%s scan ended as %+v, want %s", id, ended[id], want)
				}
				open, err := store.Findings.OpenFindings(t.Context(), root, scanner.ID())
				testutil.FailErr(t, "read open findings", err)
				if len(open) != 1 {
					t.Errorf("open findings after the %s scan = %+v, want the one that is still there", id, open)
				}
			}
		})
	}
}
