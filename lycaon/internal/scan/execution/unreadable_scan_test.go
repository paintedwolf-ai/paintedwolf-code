package execution

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	scanfixtures "github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/scantest"
	"github.com/lycaon/lycaon/internal/testutil/snapshottest"
	"github.com/lycaon/lycaon/pkg/api"
)

// A scan whose own state is damaged ends with a reason in the scan list, and
// the scan behind it runs. Neither depends on the host that stored them.
func TestUnreadableScanHoldsUpNoOther(t *testing.T) {
	const scans, facts = `UPDATE code_scans SET `, `UPDATE scan_run_facts SET `
	damages := map[string]string{
		"categories":         scans + `categories_json = '{}' WHERE id = ?`,
		"runtime":            scans + `runtime_json = '[]' WHERE id = ?`,
		"progress":           scans + `progress_json = '[]' WHERE id = ?`,
		"creation time":      scans + `created_at = '0' WHERE id = ?`,
		"start time":         scans + `started_at = 'damaged' WHERE id = ?`,
		"long-running time":  scans + `long_running_at = 'damaged' WHERE id = ?`,
		"end time":           scans + `completed_at = 'damaged' WHERE id = ?`,
		"target files":       facts + `target_paths_json = '{}' WHERE scan_id = ?`,
		"deleted files":      facts + `deleted_paths_json = '{}' WHERE scan_id = ?`,
		"execution manifest": facts + `execution_manifest_json = '[]' WHERE scan_id = ?`,
	}
	type abandoned struct {
		status   api.CodeScanStatus
		snapshot string
		code     string
	}
	waiting := abandoned{api.CodeScanStatusPending, "snapshot", scanbase.FailureUnreadable}
	warming := abandoned{api.CodeScanStatusPending, api.SourceSnapshotWarming, scanbase.FailureUnreadable}
	running := abandoned{api.CodeScanStatusRunning, "snapshot", "SCAN_LEASE_EXPIRED"}
	check := func(name, damage string, first abandoned) {
		t.Run(name, func(t *testing.T) {
			stored := scanbase.NewSQLStore(testdbfixture.Open(t, "scan.db"))
			damagedRoot, soundRoot := t.TempDir(), t.TempDir()
			writeScanSource(t, soundRoot, "main.go", "package main\n")
			snapshot := publishTestSnapshot(t, snapshottest.Open(t, stored.DB(), t.TempDir()), soundRoot)
			created := time.Now().UTC().Add(-time.Hour)
			lease := created
			scan := api.CodeScan{
				ID: "damaged", CanonicalPath: damagedRoot, ScannerID: "mock", Status: first.status, CreatedAt: created,
				Categories: []api.ScanCategory{api.ScanCategorySecurity}, SourceSnapshotID: first.snapshot,
			}
			if first.status == api.CodeScanStatusRunning {
				scan.ClaimToken, scan.LeaseExpiresAt = "lost-host", &lease
			}
			testutil.FailErr(t, "insert damaged scan", stored.Runs.Insert(t.Context(), scan, nil, ""))
			testutil.FailErr(t, "insert sound scan", stored.Runs.Insert(t.Context(), api.CodeScan{
				ID: "sound", CanonicalPath: soundRoot, ScannerID: "mock", Status: api.CodeScanStatusPending,
				CreatedAt: created.Add(time.Minute), Categories: scan.Categories, SourceSnapshotID: snapshot,
			}, nil, ""))
			_, err := stored.DB().ExecContext(t.Context(), damage, "damaged")
			testutil.FailErr(t, "damage scan", err)

			// A new store and runner stand for the restarted host.
			store := scanbase.NewSQLStore(stored.DB())
			open, err := store.Reads.ListOpenIDs(t.Context())
			testutil.FailErr(t, "list open scans", err)
			if len(open) != 2 {
				t.Fatalf("open scans = %v, want both", open)
			}
			runner := NewRunner(store, &scanfixtures.MockRegistry{Scanner: &scanfixtures.MockScanner{IDVal: "mock"}}, scanfixtures.DiscardIngester{}, scancfg.DefaultRunnerConfig(), nil)
			runner.Snapshots = snapshottest.Open(t, store.DB(), t.TempDir())
			coordinator := scanbase.NewCoordinator(store, nil, runner.Snapshots)
			runner.Coordinator = coordinator
			terminal := make(chan api.CodeScan, 4)
			runner.OnTerminal = func(_ context.Context, scan api.CodeScan) { terminal <- scan }
			scantest.RunService(t, runner.Run)
			ended := map[string]api.CodeScan{}
			for len(ended) < 2 {
				select {
				case scan := <-terminal:
					ended[scan.ID] = scan
				case <-t.Context().Done():
					t.Fatalf("ended scans = %+v, want both", ended)
				}
			}
			if got := ended["sound"]; got.Status != api.CodeScanStatusComplete {
				t.Errorf("sound scan = %s (%s), want it complete", got.Status, got.Error)
			}
			if got := ended["damaged"]; got.Status != api.CodeScanStatusFailed || got.FailureCode != first.code || got.Error == "" {
				t.Errorf("damaged scan = %+v, want it failed as %s with a reason", got, first.code)
			}
			page, err := coordinator.ListPage(t.Context(), []string{damagedRoot}, scanbase.PageQuery{})
			testutil.FailErr(t, "list scans", err)
			if len(page.Scans) != 1 || page.Scans[0].Error != ended["damaged"].Error {
				t.Errorf("scan list = %+v, want the damaged scan with its reason", page.Scans)
			}
		})
	}
	for part, damage := range damages {
		check("waiting/"+part, damage, waiting)
		check("running/"+part, damage, running)
	}
	check("running/heartbeat time", scans+`heartbeat_at = 'damaged' WHERE id = ?`, running)
	check("running/lease time", scans+`lease_expires_at = 'damaged' WHERE id = ?`, running)
	check("warming/target files", damages["target files"], warming)
}

// A damaged scan whose failure cannot be stored stays as it is; the scans
// behind it still run or are canceled.
func TestScanThatCannotEndHoldsUpNoOther(t *testing.T) {
	for _, status := range []api.CodeScanStatus{api.CodeScanStatusPending, api.CodeScanStatusRunning} {
		t.Run(string(status), func(t *testing.T) {
			store := scanbase.NewSQLStore(testdbfixture.Open(t, "scan.db"))
			created := time.Now().UTC().Add(-time.Hour)
			for index, id := range []string{"damaged", "sound"} {
				scan := api.CodeScan{
					ID: id, CanonicalPath: t.TempDir(), ScannerID: "mock", Status: status,
					CreatedAt: created.Add(time.Duration(index) * time.Minute), SourceSnapshotID: "snapshot",
					Categories: []api.ScanCategory{api.ScanCategorySecurity},
				}
				if status == api.CodeScanStatusRunning {
					scan.ClaimToken, scan.LeaseExpiresAt = "lost-host", &created
				}
				testutil.FailErr(t, "insert scan", store.Runs.Insert(t.Context(), scan, nil, ""))
			}
			_, err := store.DB().ExecContext(t.Context(), `DELETE FROM scan_run_facts WHERE scan_id = 'damaged'`)
			testutil.FailErr(t, "damage scan", err)
			if status == api.CodeScanStatusRunning {
				recovered, err := store.Runs.RecoverExpiredClaims(t.Context())
				if err == nil || !slices.ContainsFunc(recovered, func(scan api.CodeScan) bool { return scan.ID == "sound" }) {
					t.Fatalf("recovered = %+v, %v, want the sound scan and an error for the damaged one", recovered, err)
				}
				return
			}
			runner := NewRunner(store, &scanfixtures.MockRegistry{Scanner: &scanfixtures.MockScanner{IDVal: "mock"}}, scanfixtures.DiscardIngester{}, scancfg.DefaultRunnerConfig(), nil)
			_, err = store.Runs.ClaimNext(t.Context())
			damaged, ok := damagedScan(err)
			if !ok || damaged.ScanID != "damaged" {
				t.Fatalf("claim = %v, want the damaged scan named", err)
			}
			if err := runner.endDamaged(t.Context(), damaged); err == nil {
				t.Fatal("a failure that cannot be stored was not reported")
			}
			canceled, err := store.Runs.CancelPendingScans(t.Context(), "scanners are off")
			if err == nil || len(canceled) != 1 || canceled[0].ID != "sound" {
				t.Fatalf("canceled = %+v, %v, want the sound scan and an error for the damaged one", canceled, err)
			}
			if _, err := store.Runs.ClaimNext(t.Context(), damaged.ScanID); err == nil {
				t.Fatal("a scan passed over was claimed")
			}
		})
	}
}

// While the store itself cannot be read, no scan ends and nothing is emptied.
// Once it can be read again, the sound scan runs.
func TestUnreadableStoreCostsNoScan(t *testing.T) {
	store := scanbase.NewSQLStore(testdbfixture.Open(t, "scan.db"))
	root := t.TempDir()
	writeScanSource(t, root, "main.go", "package main\n")
	snapshots := snapshottest.Open(t, store.DB(), t.TempDir())
	snapshot := publishTestSnapshot(t, snapshots, root)
	created := time.Now().UTC().Add(-time.Hour)
	for index, id := range []string{"sound", "damaged"} {
		testutil.FailErr(t, "insert scan", store.Runs.Insert(t.Context(), api.CodeScan{
			ID: id, CanonicalPath: root, ScannerID: "mock-" + id, Status: api.CodeScanStatusPending,
			CreatedAt: created.Add(time.Duration(index) * time.Minute), SourceSnapshotID: snapshot,
			Categories: []api.ScanCategory{api.ScanCategorySecurity},
		}, nil, ""))
	}
	exec := func(statement string) {
		_, err := store.DB().ExecContext(t.Context(), statement)
		testutil.FailErr(t, statement, err)
	}
	contents := func() map[string]string {
		rows, err := store.DB().QueryContext(t.Context(), `SELECT id, status || categories_json || runtime_json || created_at FROM code_scans`)
		testutil.FailErr(t, "read scans", err)
		defer func() { _ = rows.Close() }()
		out := map[string]string{}
		for rows.Next() {
			var id, content string
			testutil.FailErr(t, "read scan", rows.Scan(&id, &content))
			out[id] = content
		}
		testutil.FailErr(t, "read scans", rows.Err())
		return out
	}
	exec(`UPDATE code_scans SET runtime_json = '["damaged"]' WHERE id = 'damaged'`)
	before := contents()
	runner := NewRunner(store, &scanfixtures.MockRegistry{Scanner: &scanfixtures.MockScanner{}}, scanfixtures.DiscardIngester{}, scancfg.DefaultRunnerConfig(), nil)
	runner.Snapshots = snapshots

	exec(`ALTER TABLE scan_run_facts RENAME TO scan_run_facts_away`)
	if err := runner.serviceWork(t.Context()); err == nil {
		t.Error("an unreadable store was not reported")
	}
	if _, err := store.Runs.FinalizePendingFailure(t.Context(), "damaged", scanbase.FailureUnreadable, "damaged"); err == nil {
		t.Error("a scan ended in an unreadable store")
	}
	exec(`ALTER TABLE scan_run_facts_away RENAME TO scan_run_facts`)
	if after := contents(); !maps.Equal(before, after) {
		t.Fatalf("scans = %v, want them unchanged: %v", after, before)
	}
	claimed, err := store.Runs.ClaimNext(t.Context())
	testutil.FailErr(t, "claim after the store is back", err)
	if claimed.ID != "sound" {
		t.Fatalf("claimed %s, want the sound scan", claimed.ID)
	}
}
