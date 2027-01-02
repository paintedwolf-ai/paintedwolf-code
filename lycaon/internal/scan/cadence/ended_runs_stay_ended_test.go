package cadence

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestEndedPassNeverRevivesOnReattachOrReselect(t *testing.T) {
	modes := []string{
		"detach_and_reattach",
		"deselect_and_reselect_idle",
		"deselect_and_reselect_active",
	}
	for _, mode := range modes {
		for _, withRestart := range []bool{false, true} {
			name := mode
			if withRestart {
				name += "_with_restart"
			}
			t.Run(name, func(t *testing.T) {
				ctx := t.Context()
				f := newTwoFolderFixture(t)
				var passScanners []string
				if mode == "deselect_and_reselect_idle" {
					f.registry.byPath = map[string][]string{
						f.pathA: {"lycaon-sast", "lycaon-sca"},
					}
					occupyRootScanner(t, f.store, f.pathA, "lycaon-sca")
					passScanners = []string{"lycaon-sast", "lycaon-sca"}
				} else {
					f.registry.byPath = map[string][]string{
						f.pathA: {"lycaon-sast"},
					}
					occupyRootScanner(t, f.store, f.pathA, "lycaon-sast")
					passScanners = []string{"lycaon-sast"}
				}

				passP, err := f.svc.RequestFull(ctx, f.dirA, passScanners, api.ScanTriggerPhaseEnter, scanbase.FullScanContext{
					SessionID:     "sess-a",
					WorkflowRunID: "wf-a",
					ProjectID:     "proj-two",
				})
				testutil.FailErr(t, "RequestFull P", err)

				switch mode {
				case "detach_and_reattach":
					testutil.FailErr(t, "RetireRoot", f.svc.RetireRoot(ctx, f.dirA, nil))
					if withRestart {
						f.restart(t)
					}
					f.svc.RootAttached(f.dirA)
				case "deselect_and_reselect_idle":
					f.registry.byPath[f.pathA] = []string{"lycaon-sca"}
					f.svc.NoteTree(ctx, f.dirA, 1)
					row, err := f.store.Series.GetSeries(ctx, f.pathA, "lycaon-sast")
					testutil.FailErr(t, "GetSeries after idle deselect", err)
					if row != nil {
						t.Fatalf("expected idle deselected series to be deleted, got %+v", row)
					}
					if withRestart {
						f.restart(t)
					}
					f.registry.byPath[f.pathA] = []string{"lycaon-sast", "lycaon-sca"}
				case "deselect_and_reselect_active":
					row, err := f.store.Series.GetSeries(ctx, f.pathA, "lycaon-sast")
					testutil.FailErr(t, "GetSeries before active deselect", err)
					if row == nil {
						t.Fatal("expected series row before active deselect")
					}
					row.ActiveScanID = "busy-lycaon-sast"
					testutil.FailErr(t, "set ActiveScanID", f.store.Series.UpsertSeries(ctx, *row))

					f.registry.byPath[f.pathA] = []string{"lycaon-secrets"}
					f.svc.NoteTree(ctx, f.dirA, 1)
					cleared, err := f.store.Series.GetSeries(ctx, f.pathA, "lycaon-sast")
					testutil.FailErr(t, "GetSeries after active deselect", err)
					if cleared != nil && cleared.DesiredPassID != "" {
						t.Fatalf("expected deselected series to be removed or have cleared demand, got %+v", cleared)
					}
					if withRestart {
						f.restart(t)
					}
					f.registry.byPath[f.pathA] = []string{"lycaon-sast"}
				}

				_, err = f.database.ExecContext(ctx, `UPDATE code_scans SET status = 'complete', completed_at = '2026-01-01T00:00:01Z' WHERE id IN ('busy-lycaon-sast', 'busy-lycaon-sca')`)
				testutil.FailErr(t, "complete busy scan", err)
				if row, err := f.store.Series.GetSeries(ctx, f.pathA, "lycaon-sast"); err == nil && row != nil && row.ActiveScanID == "busy-lycaon-sast" {
					row.ActiveScanID = ""
					testutil.FailErr(t, "clear active scan on series", f.store.Series.UpsertSeries(ctx, *row))
				}

				passQ, err := f.svc.RequestFull(ctx, f.dirA, []string{"lycaon-sast"}, api.ScanTriggerPhaseEnter, scanbase.FullScanContext{
					SessionID:     "sess-a",
					WorkflowRunID: "wf-b",
					ProjectID:     "proj-two",
				})
				testutil.FailErr(t, "RequestFull Q", err)
				if passQ.ID == passP.ID {
					t.Fatalf("RequestFull Q reused ended pass P (%s)", passP.ID)
				}

				for range 12 {
					completeCadenceScans(t, f.svc, f.store)
					f.svc.Tick(ctx)
				}

				qScans, err := f.store.FullPasses.PassScans(ctx, passQ.ID)
				testutil.FailErr(t, "PassScans Q", err)
				if len(qScans) != 1 || qScans[0].Status != api.CodeScanStatusComplete {
					t.Fatalf("Q scans = %+v, want 1 complete scan", qScans)
				}
				pScans, err := f.store.FullPasses.PassScans(ctx, passP.ID)
				testutil.FailErr(t, "PassScans P", err)
				for _, sc := range pScans {
					if sc.ScannerID == "lycaon-sast" {
						t.Fatalf("ended scanner lycaon-sast unexpectedly ran for pass P: %+v", pScans)
					}
				}
				if mode != "deselect_and_reselect_idle" {
					if len(pScans) != 0 {
						t.Fatalf("ended pass P got %d scans (%+v), want 0", len(pScans), pScans)
					}
					pFull, err := f.store.FullPasses.FullPass(ctx, passP.ID)
					testutil.FailErr(t, "FullPass P", err)
					if pFull.Started() {
						t.Fatalf("ended pass P unexpectedly started at %s", pFull.StartedAt)
					}
				}
			})
		}
	}
}

func TestDetachingOneFolderKeepsOtherFolderAndAttachedProjectKeepsPass(t *testing.T) {
	t.Run("detach_one_folder_keeps_other", func(t *testing.T) {
		ctx := t.Context()
		f := newTwoFolderFixture(t)
		f.registry.byPath = map[string][]string{
			f.pathA: {"lycaon-sast"},
			f.pathB: {"lycaon-sast"},
		}
		busyA := authorityScan("busy-a", "busy-a", f.pathA, "snap-busy-a", "lycaon-sast", api.ScanTargetPaths, nil)
		busyB := authorityScan("busy-b", "busy-b", f.pathB, "snap-busy-b", "lycaon-sast", api.ScanTargetPaths, nil)
		testutil.FailErr(t, "occupy A", f.store.Runs.Insert(ctx, busyA, []string{"main.go"}, ""))
		testutil.FailErr(t, "occupy B", f.store.Runs.Insert(ctx, busyB, []string{"main.go"}, ""))

		passP, err := f.svc.RequestFull(ctx, f.dirA, []string{"lycaon-sast"}, api.ScanTriggerPhaseEnter, scanbase.FullScanContext{
			SessionID:           "sess-a",
			WorkflowRunID:       "wf-a",
			ProjectID:           "proj-two",
			AdditionalRootPaths: []string{f.dirB},
		})
		testutil.FailErr(t, "RequestFull P", err)

		testutil.FailErr(t, "RetireRoot B", f.svc.RetireRoot(ctx, f.dirB, nil))
		f.svc.RootAttached(f.dirB)

		_, err = f.database.ExecContext(ctx, `UPDATE code_scans SET status = 'complete', completed_at = '2026-01-01T00:00:01Z' WHERE id IN ('busy-a', 'busy-b')`)
		testutil.FailErr(t, "complete busy scans", err)

		passQ, err := f.svc.RequestFull(ctx, f.dirB, []string{"lycaon-sast"}, api.ScanTriggerPhaseEnter, scanbase.FullScanContext{
			SessionID:     "sess-a",
			WorkflowRunID: "wf-b",
			ProjectID:     "proj-two",
		})
		testutil.FailErr(t, "RequestFull Q on B", err)

		for range 12 {
			completeCadenceScans(t, f.svc, f.store)
			f.svc.Tick(ctx)
		}

		pScans, err := f.store.FullPasses.PassScans(ctx, passP.ID)
		testutil.FailErr(t, "PassScans P", err)
		if len(pScans) != 1 || pScans[0].CanonicalPath != f.pathA {
			t.Fatalf("P scans = %+v, want exactly 1 scan on folder A (%s) and 0 on B", pScans, f.pathA)
		}
		qScans, err := f.store.FullPasses.PassScans(ctx, passQ.ID)
		testutil.FailErr(t, "PassScans Q", err)
		if len(qScans) != 1 || qScans[0].CanonicalPath != f.pathB {
			t.Fatalf("Q scans = %+v, want exactly 1 scan on folder B (%s)", qScans, f.pathB)
		}
	})

	t.Run("second_project_attached_keeps_pass", func(t *testing.T) {
		ctx := t.Context()
		f := newTwoFolderFixture(t)
		f.registry.byPath = map[string][]string{f.pathA: {"lycaon-sast"}}
		occupyRootScanner(t, f.store, f.pathA, "lycaon-sast")

		passP, err := f.svc.RequestFull(ctx, f.dirA, []string{"lycaon-sast"}, api.ScanTriggerPhaseEnter, scanbase.FullScanContext{
			SessionID:     "sess-a",
			WorkflowRunID: "wf-a",
			ProjectID:     "proj-two",
		})
		testutil.FailErr(t, "RequestFull P", err)

		testutil.FailErr(t, "RetireRoot still attached", f.svc.RetireRoot(ctx, f.dirA, func(context.Context, string) (bool, error) {
			return true, nil
		}))

		_, err = f.database.ExecContext(ctx, `UPDATE code_scans SET status = 'complete', completed_at = '2026-01-01T00:00:01Z' WHERE id = 'busy-lycaon-sast'`)
		testutil.FailErr(t, "complete busy scan", err)
		for range 12 {
			completeCadenceScans(t, f.svc, f.store)
			f.svc.Tick(ctx)
		}

		pScans, err := f.store.FullPasses.PassScans(ctx, passP.ID)
		testutil.FailErr(t, "PassScans P", err)
		if len(pScans) != 1 || pScans[0].Status != api.CodeScanStatusComplete {
			t.Fatalf("P scans = %+v, want 1 complete scan when still attached to another project", pScans)
		}
	})
}

func TestTwoLiveRunsQueueInOrderAndDeletingOldestKeepsOrderMonotonic(t *testing.T) {
	ctx := t.Context()
	f := newTwoFolderFixture(t)
	f.registry.byPath = map[string][]string{
		f.pathA: {"lycaon-sast", "lycaon-secrets"},
		f.pathB: {"lycaon-sast", "lycaon-secrets"},
	}
	occupyRootScanner(t, f.store, f.pathA, "lycaon-sast")

	bind := scanbase.FullScanContext{
		SessionID:           "sess-a",
		WorkflowRunID:       "wf-a",
		ProjectID:           "proj-two",
		AdditionalRootPaths: []string{f.dirB},
	}
	p1, err := f.svc.RequestFull(ctx, f.dirA, []string{"lycaon-sast"}, api.ScanTriggerPhaseEnter, bind)
	testutil.FailErr(t, "RequestFull P1", err)
	testutil.FailErr(t, "RetireRoot A", f.svc.RetireRoot(ctx, f.dirA, nil))
	f.svc.RootAttached(f.dirA)
	f.svc.NoteTree(ctx, f.dirA, 1)

	rowAfterReattach, err := f.store.Series.GetSeries(ctx, f.pathA, "lycaon-sast")
	testutil.FailErr(t, "GetSeries after reattach", err)
	if rowAfterReattach == nil || rowAfterReattach.OwesFromOrder <= p1.StartOrder {
		t.Fatalf("series owes_from_order after reattach = %+v, want > %d", rowAfterReattach, p1.StartOrder)
	}

	// Delete the oldest pass from security_full_passes; the next order must not move backwards.
	_, err = f.database.ExecContext(ctx, `DELETE FROM security_full_passes WHERE id = ?`, p1.ID)
	testutil.FailErr(t, "delete oldest pass", err)

	// Two-folder passes never widen in place, so q1 and q2 are two distinct live passes.
	q1, err := f.svc.RequestFull(ctx, f.dirA, []string{"lycaon-sast"}, api.ScanTriggerPhaseEnter, bind)
	testutil.FailErr(t, "RequestFull Q1", err)
	bind2 := bind
	bind2.WorkflowRunID = "wf-b"
	q2, err := f.svc.RequestFull(ctx, f.dirA, []string{"lycaon-sast", "lycaon-secrets"}, api.ScanTriggerPhaseEnter, bind2)
	testutil.FailErr(t, "RequestFull Q2", err)
	if q2.ID == q1.ID {
		t.Fatalf("expected two distinct passes, got same id %s", q1.ID)
	}
	if q1.StartOrder < rowAfterReattach.OwesFromOrder || q2.StartOrder <= q1.StartOrder {
		t.Fatalf("orders q1=%d q2=%d owes_from=%d, want q1 >= owes_from and q2 > q1", q1.StartOrder, q2.StartOrder, rowAfterReattach.OwesFromOrder)
	}

	owed, err := f.store.FullPasses.OwedPassesForPath(ctx, f.pathA)
	testutil.FailErr(t, "OwedPassesForPath after delete", err)
	if len(owed) != 2 || owed[0].ID != q1.ID || owed[1].ID != q2.ID {
		t.Fatalf("owed passes = %+v, want [%s %s] in order", owed, q1.ID, q2.ID)
	}

	_, err = f.database.ExecContext(ctx, `UPDATE code_scans SET status = 'complete', completed_at = '2026-01-01T00:00:01Z' WHERE id = 'busy-lycaon-sast'`)
	testutil.FailErr(t, "complete busy scan", err)
	for range 12 {
		completeCadenceScans(t, f.svc, f.store)
		f.svc.Tick(ctx)
	}

	for _, id := range []string{q1.ID, q2.ID} {
		scans, err := f.store.FullPasses.PassScans(ctx, id)
		testutil.FailErr(t, "PassScans "+id, err)
		if len(scans) == 0 || scans[0].Status != api.CodeScanStatusComplete {
			t.Fatalf("pass %s scans = %+v, want complete scan", id, scans)
		}
	}
}

func TestUnavailableConfigFaultRecoveryDoesNotReviveClearedPass(t *testing.T) {
	ctx := t.Context()
	f := newTwoFolderFixture(t)
	f.registry.byPath = map[string][]string{
		f.pathA: {"lycaon-sast"},
	}
	occupyRootScanner(t, f.store, f.pathA, "lycaon-sast")

	passP, err := f.svc.RequestFull(ctx, f.dirA, []string{"lycaon-sast"}, api.ScanTriggerPhaseEnter, scanbase.FullScanContext{
		SessionID: "sess-a", WorkflowRunID: "wf-a", ProjectID: "proj-two",
	})
	testutil.FailErr(t, "RequestFull P", err)

	row, err := f.store.Series.GetSeries(ctx, f.pathA, "lycaon-sast")
	testutil.FailErr(t, "GetSeries before fault", err)
	if row == nil {
		t.Fatal("expected series row before config fault")
	}
	row.DispatchToken = "tok-fault"
	row.DispatchPassID = passP.ID
	testutil.FailErr(t, "seed dispatch claim", f.store.Series.UpsertSeries(ctx, *row))

	markUnavailableDispatch(ctx, f.svc, *row, &scancatalog.ConfigFaultError{
		Reason: scancatalog.ConfigFaultExecutableUnavailable,
		Detail: "scanner binary missing",
	})

	owedAfterFault, err := f.store.FullPasses.OwedPassesForPath(ctx, f.pathA)
	testutil.FailErr(t, "OwedPassesForPath after fault", err)
	if len(owedAfterFault) != 0 {
		t.Fatalf("owed passes after unavailable fault = %+v, want none", owedAfterFault)
	}

	// Simulate config fault recovery and free the busy scanner.
	_, err = f.database.ExecContext(ctx, `UPDATE code_scans SET status = 'complete', completed_at = '2026-01-01T00:00:01Z' WHERE id = 'busy-lycaon-sast'`)
	testutil.FailErr(t, "complete busy scan", err)
	recovered, err := f.store.Series.GetSeries(ctx, f.pathA, "lycaon-sast")
	testutil.FailErr(t, "GetSeries for recovery", err)
	recovered.ClearUnavailable()
	testutil.FailErr(t, "clear unavailable state", f.store.Series.UpsertSeries(ctx, *recovered))

	passQ, err := f.svc.RequestFull(ctx, f.dirA, []string{"lycaon-sast"}, api.ScanTriggerPhaseEnter, scanbase.FullScanContext{
		SessionID: "sess-a", WorkflowRunID: "wf-b", ProjectID: "proj-two",
	})
	testutil.FailErr(t, "RequestFull Q", err)
	if passQ.ID == passP.ID {
		t.Fatalf("RequestFull Q reused pass P (%s) cleared by config fault", passP.ID)
	}

	for range 12 {
		completeCadenceScans(t, f.svc, f.store)
		f.svc.Tick(ctx)
	}

	qScans, err := f.store.FullPasses.PassScans(ctx, passQ.ID)
	testutil.FailErr(t, "PassScans Q", err)
	if len(qScans) != 1 || qScans[0].Status != api.CodeScanStatusComplete {
		t.Fatalf("Q scans = %+v, want 1 complete scan", qScans)
	}
	pScans, err := f.store.FullPasses.PassScans(ctx, passP.ID)
	testutil.FailErr(t, "PassScans P", err)
	if len(pScans) != 0 {
		t.Fatalf("pass P cleared by config fault revived with %d scans: %+v", len(pScans), pScans)
	}
}

func TestJoinAndWideningDoNotReusePassAfterTargetEnded(t *testing.T) {
	t.Run("join_after_folder_ended", func(t *testing.T) {
		ctx := t.Context()
		f := newTwoFolderFixture(t)
		f.registry.byPath = map[string][]string{
			f.pathA: {"lycaon-sast"},
			f.pathB: {"lycaon-sast"},
		}
		busyA := authorityScan("busy-a", "busy-a", f.pathA, "snap-busy-a", "lycaon-sast", api.ScanTargetPaths, nil)
		busyB := authorityScan("busy-b", "busy-b", f.pathB, "snap-busy-b", "lycaon-sast", api.ScanTargetPaths, nil)
		testutil.FailErr(t, "occupy A", f.store.Runs.Insert(ctx, busyA, []string{"main.go"}, ""))
		testutil.FailErr(t, "occupy B", f.store.Runs.Insert(ctx, busyB, []string{"main.go"}, ""))

		bind := scanbase.FullScanContext{
			SessionID:           "sess-a",
			WorkflowRunID:       "wf-a",
			ProjectID:           "proj-two",
			AdditionalRootPaths: []string{f.dirB},
		}
		passP, err := f.svc.RequestFull(ctx, f.dirA, []string{"lycaon-sast"}, api.ScanTriggerPhaseEnter, bind)
		testutil.FailErr(t, "RequestFull P", err)

		// End folder B for P while folder A is still waiting on P.
		testutil.FailErr(t, "RetireRoot B", f.svc.RetireRoot(ctx, f.dirB, nil))
		f.svc.RootAttached(f.dirB)

		passQ, err := f.svc.RequestFull(ctx, f.dirA, []string{"lycaon-sast"}, api.ScanTriggerPhaseEnter, bind)
		testutil.FailErr(t, "RequestFull Q", err)
		if passQ.ID == passP.ID {
			t.Fatalf("RequestFull joined pass P (%s) whose folder B had ended", passP.ID)
		}
	})

	t.Run("widening_after_scanner_ended", func(t *testing.T) {
		ctx := t.Context()
		f := newTwoFolderFixture(t)
		f.registry.byPath = map[string][]string{
			f.pathA: {"lycaon-sast", "lycaon-sca"},
		}
		occupyRootScanner(t, f.store, f.pathA, "lycaon-sast")
		occupyRootScanner(t, f.store, f.pathA, "lycaon-sca")

		bind := scanbase.FullScanContext{
			SessionID:     "sess-a",
			WorkflowRunID: "wf-a",
			ProjectID:     "proj-two",
		}
		passP, err := f.svc.RequestFull(ctx, f.dirA, []string{"lycaon-sast", "lycaon-sca"}, api.ScanTriggerPhaseEnter, bind)
		testutil.FailErr(t, "RequestFull P", err)

		// Deselect and reselect lycaon-sca while lycaon-sast still waits on P.
		f.registry.byPath[f.pathA] = []string{"lycaon-sast"}
		f.svc.NoteTree(ctx, f.dirA, 1)
		f.registry.byPath[f.pathA] = []string{"lycaon-sast", "lycaon-sca"}

		passQ, err := f.svc.RequestFull(ctx, f.dirA, []string{"lycaon-sast", "lycaon-sca"}, api.ScanTriggerPhaseEnter, bind)
		testutil.FailErr(t, "RequestFull Q", err)
		if passQ.ID == passP.ID {
			t.Fatalf("RequestFull widened/joined pass P (%s) whose scanner lycaon-sca had ended", passP.ID)
		}
	})
}

func TestUpgradeFromPublishedStoreKeepsHeldPassAndLeavesEndedPassDone(t *testing.T) {
	ctx := t.Context()
	raw, err := os.ReadFile("../../../testdata/upgrade-corpus/1.0.2/store.db")
	testutil.FailErr(t, "read 1.0.2 corpus store", err)
	dbPath := filepath.Join(t.TempDir(), "store.db")
	testutil.FailErr(t, "copy 1.0.2 corpus store", os.WriteFile(dbPath, raw, 0o600))

	dirA := t.TempDir()
	seedNonEmptyProject(t, dirA)
	pathA, err := scanbase.CanonicalPath(dirA)
	testutil.FailErr(t, "canonical dirA", err)

	clock := newTestClock()
	now := timelayout.Format(clock.Now())

	// Seed held and ended passes directly into the published 1.0.2 schema BEFORE upgrading.
	legacyDB, err := sql.Open("sqlite", dbPath)
	testutil.FailErr(t, "open 1.0.2 store", err)
	testutil.FailErr(t, "ping 1.0.2 store", legacyDB.PingContext(ctx))
	for _, id := range []string{"pass-ended", "pass-held"} {
		_, err = legacyDB.ExecContext(ctx, `
			INSERT INTO security_full_passes (id, canonical_path, scanners_json, trigger, requested_at, started_at)
			VALUES (?, ?, '["lycaon-sast"]', 'manual', ?, '')
		`, id, pathA, now)
		testutil.FailErr(t, "insert 1.0.2 pass "+id, err)
	}
	_, err = legacyDB.ExecContext(ctx, `
		INSERT INTO code_scans (id, canonical_path, categories_json, scanner_id, status, created_at, source_snapshot_id, reuse_key)
		VALUES ('busy-lycaon-sast', ?, '["sast"]', 'lycaon-sast', 'running', ?, 'snap-busy', 'reuse-busy')
	`, pathA, now)
	testutil.FailErr(t, "insert 1.0.2 busy scan", err)
	_, err = legacyDB.ExecContext(ctx, `
		INSERT INTO scan_series (canonical_path, scanner_id, categories_json, desired_pass_id, desired_trigger, due_at, updated_at)
		VALUES (?, 'lycaon-sast', '["sast"]', 'pass-held', 'manual', ?, ?)
	`, pathA, now, now)
	testutil.FailErr(t, "insert 1.0.2 held series", err)
	testutil.FailErr(t, "close 1.0.2 store", legacyDB.Close())

	// Run the real staged upgrade from 1.0.2 to the current schema.
	testutil.FailErr(t, "UpgradeStaged from 1.0.2", db.UpgradeStaged(ctx, dbPath))

	f := &twoFolderFixture{
		clock:  clock,
		dbPath: dbPath,
		dirA:   dirA,
		pathA:  pathA,
		registry: &perFolderRegistry{
			MockRegistry: defaultTestRegistry(),
			byPath: map[string][]string{
				pathA: {"lycaon-sast"},
			},
		},
	}
	f.open(t)

	owed, err := f.store.FullPasses.OwedPassesForPath(ctx, f.pathA)
	testutil.FailErr(t, "OwedPassesForPath upgraded store", err)
	if len(owed) != 1 || owed[0].ID != "pass-held" {
		t.Fatalf("upgraded store owed = %+v, want only [pass-held] (not pass-ended)", owed)
	}

	_, err = f.database.ExecContext(ctx, `UPDATE code_scans SET status = 'complete', completed_at = '2026-01-01T00:00:01Z' WHERE id = 'busy-lycaon-sast'`)
	testutil.FailErr(t, "complete busy scan", err)
	for range 12 {
		completeCadenceScans(t, f.svc, f.store)
		f.svc.Tick(ctx)
	}

	heldScans, err := f.store.FullPasses.PassScans(ctx, "pass-held")
	testutil.FailErr(t, "PassScans pass-held", err)
	if len(heldScans) != 1 {
		t.Fatalf("pass-held scans = %+v, want 1", heldScans)
	}
	endedScans, err := f.store.FullPasses.PassScans(ctx, "pass-ended")
	testutil.FailErr(t, "PassScans pass-ended", err)
	if len(endedScans) != 0 {
		t.Fatalf("pass-ended scans = %+v, want 0", endedScans)
	}
}
