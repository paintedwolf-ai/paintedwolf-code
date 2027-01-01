package scan

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Whatever part of a complete scan is damaged, everybody who reads that part
// gets an error and never an empty answer. What needs only the scan's state
// still works.
func TestUnreadableScanNeverReadsAsEmpty(t *testing.T) {
	type reader func(ctx context.Context, store *SQLStore, scan api.CodeScan) error
	get := func(ctx context.Context, store *SQLStore, scan api.CodeScan) error {
		_, err := store.Reads.Get(ctx, scan.ID)
		return err
	}
	for name, tc := range map[string]struct {
		damage string
		reads  []reader
	}{
		"result":   {`UPDATE code_scans SET result_json = '[]' WHERE id = ?`, []reader{get}},
		"guidance": {`UPDATE code_scans SET guidance_json = '{}' WHERE id = ?`, []reader{get}},
		"findings": {`UPDATE code_scans SET ingest_json = '{"findings":"damaged"}' WHERE id = ?`, []reader{
			get,
			func(ctx context.Context, store *SQLStore, scan api.CodeScan) error {
				_, err := store.Reads.ListByCanonicalPath(ctx, scan.CanonicalPath)
				return err
			},
			func(ctx context.Context, store *SQLStore, scan api.CodeScan) error {
				later := scan
				later.ID = "later"
				testutil.FailErr(t, "insert later scan", store.Runs.Insert(ctx, authorityScan("later", "assessment-later", scan.CanonicalPath, "snapshot-later", scan.ScannerID, api.ScanTargetFull, nil), nil, ""))
				_, err := store.Reads.PreviousComplete(ctx, later, nil)
				return err
			},
		}},
		"history": {`UPDATE scan_finding_events SET finding_json = '[]' WHERE scan_id = ?`, []reader{
			func(ctx context.Context, store *SQLStore, scan api.CodeScan) error {
				_, err := store.Findings.IntroducedSince(ctx, []string{scan.CanonicalPath}, time.Time{}, api.FindingLevelHigh)
				return err
			},
			func(ctx context.Context, store *SQLStore, scan api.CodeScan) error {
				_, err := store.Findings.FixedFindingsSince(ctx, scan.CanonicalPath, scan.ScannerID, time.Time{})
				return err
			},
		}},
		"history times": {`UPDATE scan_finding_events SET observed_at = 'damaged' WHERE scan_id = ?`, []reader{get}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			store := authorityTestStore(t)
			root := t.TempDir()
			testdbseed.InsertProjectRoot(t, store.DB(), testdbseed.DefaultProjectID, root)
			testutil.FailErr(t, "insert scan", store.Runs.Insert(ctx, authorityScan("damaged", "assessment", root, "snapshot", "sast", api.ScanTargetFull, nil), nil, ""))
			present := findingstest.Finding("present", api.FindingLevelHigh, "present", "a.go", 1)
			gone := findingstest.Finding("gone", api.FindingLevelHigh, "gone", "a.go", 2)
			completed := completeNextScan(t, store, present)
			at := time.Now().UTC()
			testutil.FailErr(t, "record introductions", store.Findings.RecordFindingHistory(ctx, &completed, FindingHistory{Introduced: []api.SecurityFinding{present, gone}}, at))
			testutil.FailErr(t, "record fix", store.Findings.RecordFindingHistory(ctx, &completed, FindingHistory{Fixed: []api.SecurityFinding{gone}}, at.Add(time.Second)))

			_, err := store.DB().ExecContext(ctx, tc.damage, completed.ID)
			testutil.FailErr(t, "damage scan", err)
			for index, read := range tc.reads {
				if err := read(ctx, store, completed); !db.IsDamaged(err) {
					t.Errorf("reader %d = %v, want %v", index, err, db.ErrDamaged)
				}
			}
			state, err := store.Reads.State(ctx, completed.ID)
			testutil.FailErr(t, "read state", err)
			if state == nil || state.Status != api.CodeScanStatusComplete {
				t.Errorf("state = %+v, want the complete scan", state)
			}
		})
	}
}

// A damaged schedule is an error for its own folder and holds up no other.
func TestUnreadableScheduleHoldsUpOnlyItsFolder(t *testing.T) {
	for name, damage := range map[string]string{
		"changed files": `UPDATE scan_series SET desired_paths_json = '{}' WHERE canonical_path = ?`,
		"due time":      `UPDATE scan_series SET due_at = '0' WHERE canonical_path = ?`,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			store := authorityTestStore(t)
			now := time.Now().UTC()
			damaged, other := t.TempDir(), t.TempDir()
			for _, root := range []string{damaged, other} {
				testutil.FailErr(t, "store schedule", store.Series.UpsertSeries(ctx, SeriesRow{
					CanonicalPath: root, ScannerID: "sast", DesiredTrigger: api.ScanTriggerManual,
					DesiredPaths: []string{"a.go"}, DueAt: now, UpdatedAt: now,
				}))
			}
			_, err := store.DB().ExecContext(ctx, damage, damaged)
			testutil.FailErr(t, "damage schedule", err)
			if _, err := store.Series.GetSeries(ctx, damaged, "sast"); !db.IsDamaged(err) {
				t.Errorf("damaged schedule = %v, want %v", err, db.ErrDamaged)
			}
			roots, err := store.Series.ScheduledRoots(ctx)
			testutil.FailErr(t, "list scheduled folders", err)
			if len(roots) != 2 {
				t.Fatalf("scheduled folders = %+v, want both", roots)
			}
			for _, root := range roots {
				if root.CanonicalPath == damaged {
					if !db.IsDamaged(root.Damaged) {
						t.Errorf("damaged folder = %+v, want its damage", root)
					}
				} else if root.Damaged != nil || len(root.Series) != 1 || len(root.Series[0].DesiredPaths) != 1 {
					t.Errorf("other folder = %+v, want its changed file", root)
				}
			}
		})
	}
}

// Only a scan that ended without a result loses what cannot be read.
func TestOnlyAnEndedScanDropsUnreadableParts(t *testing.T) {
	for _, status := range api.AllCodeScanStatusValues() {
		drops := status.IsTerminal() && status != api.CodeScanStatusComplete
		t.Run(string(status), func(t *testing.T) {
			ctx := t.Context()
			store := authorityTestStore(t)
			scan := authorityScan("damaged", "assessment", t.TempDir(), "snapshot", "sast", api.ScanTargetFull, nil)
			testutil.FailErr(t, "insert scan", store.Runs.Insert(ctx, scan, nil, ""))
			_, err := store.DB().ExecContext(ctx, `UPDATE code_scans SET status = ?, runtime_json = '["damaged"]' WHERE id = 'damaged'`, string(status))
			testutil.FailErr(t, "damage scan", err)
			err = dropDamagedState(ctx, store.tx.queries, "damaged")
			var stored string
			testutil.FailErr(t, "read runtime", store.DB().QueryRowContext(ctx, `SELECT runtime_json FROM code_scans WHERE id = 'damaged'`).Scan(&stored))
			if (err == nil) != drops || (stored == "") != drops {
				t.Fatalf("runtime of a %s scan = %q, %v, want it dropped: %t", status, stored, err, drops)
			}
		})
	}
}
