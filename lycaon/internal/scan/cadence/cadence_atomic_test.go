package cadence

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/rootfacts"
	"github.com/lycaon/lycaon/pkg/api"
)

// requireNothingOwed asserts that no pass is recorded beyond those known and no
// scanner owes one.
func requireNothingOwed(t *testing.T, store *scanbase.SQLStore, canonical string, known int) {
	t.Helper()
	passes, err := store.FullPasses.FullPassesForPath(t.Context(), canonical)
	testutil.FailErr(t, "read passes", err)
	owed, err := store.FullPasses.FullPassOwed(t.Context(), canonical)
	testutil.FailErr(t, "read owed passes", err)
	if len(passes) != known || owed {
		t.Fatalf("%d passes are recorded and owed is %t, want %d passes and none owed", len(passes), owed, known)
	}
}

func TestRefusedFullScanRequestLeavesNothingBehind(t *testing.T) {
	t.Run("a scanner cannot be stored", func(t *testing.T) {
		for stored := range len(defaultTestRegistry().Scanners) {
			cadence, store, dir, canonical := attachedCadence(t)
			allow := stopSeriesWritesAfter(t, store, stored)
			if _, err := cadence.RequestFull(t.Context(), dir, nil, api.ScanTriggerManual, scanbase.FullScanContext{}); err == nil {
				t.Fatalf("a request stopped after %d scanners reports success", stored)
			}
			allow()
			requireNothingOwed(t, store, canonical, 0)
		}
	})
	t.Run("the requester is unknown", func(t *testing.T) {
		cadence, store, dir, canonical := attachedCadence(t)
		if _, err := cadence.RequestFull(t.Context(), dir, nil, api.ScanTriggerManual, scanbase.FullScanContext{SessionID: "missing"}); err == nil {
			t.Fatal("a request for an unknown session reports success")
		}
		requireNothingOwed(t, store, canonical, 0)
	})
}

// The scan that was interrupted stays unsettled when its new pass cannot be
// stored, so the next look records both.
func TestInterruptedPassMemberIsSettledWithItsNewPass(t *testing.T) {
	cadence, store, dir, canonical := attachedCadence(t)
	first, err := cadence.RequestFull(t.Context(), dir, []string{"lycaon-sast"}, api.ScanTriggerManual, scanbase.FullScanContext{})
	testutil.FailErr(t, "request full pass", err)
	ended := endOpenScansFor(t, store, api.CodeScanStatusCanceled, scanbase.FailureInterrupted)
	if len(ended) != 1 {
		t.Fatalf("%d scans ended, want one", len(ended))
	}
	allow := stopSeriesWritesAfter(t, store, 0)
	cadence.OnTerminal(t.Context(), ended[0])
	allow()
	requireNothingOwed(t, store, canonical, 1)

	seriesPlanner{c: cadence}.reconcileActive(t.Context())
	passes, err := store.FullPasses.FullPassesForPath(t.Context(), canonical)
	testutil.FailErr(t, "read passes", err)
	if len(passes) != 2 || passes[1].ID != first.ID || passes[0].Finished() {
		t.Fatalf("passes = %+v, want a second one that is owed", passes)
	}
}

// A scan of a pass never exists without the chat that asked for it.
func TestFullPassScanIsStoredWithItsRequester(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "cadence.db")
	testdbseed.InsertSession(t, sqlDB, "session", testdbseed.DefaultProjectID)
	cadence, store := newTestCadenceOn(t, newTestClock(), sqlDB)
	dir := t.TempDir()
	seedNonEmptyProject(t, dir)
	testutil.FailErr(t, "attach", cadence.BaselineRoot(t.Context(), dir))
	canonical, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "canonical root", err)
	_, err = sqlDB.ExecContext(t.Context(), `CREATE TRIGGER no_bindings BEFORE INSERT ON session_scan_bindings BEGIN
		SELECT RAISE(ABORT, 'stopped here');
	END`)
	testutil.FailErr(t, "refuse bindings", err)
	pass, err := cadence.RequestFull(t.Context(), dir, nil, api.ScanTriggerManual, scanbase.FullScanContext{SessionID: "session"})
	testutil.FailErr(t, "request full pass", err)
	scans, err := store.Reads.ListByCanonicalPath(t.Context(), canonical)
	testutil.FailErr(t, "read scans", err)
	if len(scans) != 0 || len(pass.ScanIDs()) != 0 {
		t.Fatalf("%d scans run without their requester", len(scans))
	}
}

func TestChangeReachesEveryScannerOrNone(t *testing.T) {
	for stored := range len(defaultTestRegistry().Scanners) {
		cadence, store, dir, canonical := attachedCadence(t)
		allow := stopSeriesWritesAfter(t, store, stored)
		if err := cadence.NoteWrites(t.Context(), dir, []string{"main.go"}); err == nil {
			t.Fatalf("a change stopped after %d scanners reports success", stored)
		}
		allow()
		rows, err := store.Series.ListSeriesForPath(t.Context(), canonical)
		testutil.FailErr(t, "read scanners", err)
		for _, row := range rows {
			if row.WantsDispatch() || !row.DueAt.IsZero() {
				t.Errorf("stopped after %d scanners, %s alone knows of the change: %+v", stored, row.ScannerID, row)
			}
		}
	}
}

// A folder can become one agents may not use after it was scheduled.
func TestDueWorkOfARootAgentsMayNotUseIsDropped(t *testing.T) {
	facts := rootfacts.Install(t)
	cadence, store := newTestCadence(t, newTestClock())
	for _, root := range facts.Protected() {
		testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(root.Path, "main.go"), []byte("package main\n"), 0o600))
		canonical, err := scanbase.CanonicalPath(root.Path)
		testutil.FailErr(t, "canonical root", err)
		testutil.FailErr(t, "store due scanner", scantest.SetSeries(t.Context(), store.Series, scanbase.SeriesRow{
			CanonicalPath: canonical, ScannerID: "lycaon-sast", Categories: []api.ScanCategory{api.ScanCategorySAST},
			DesiredPaths: []string{"main.go"}, DesiredTrigger: api.ScanTriggerWriteBurst,
			DueAt: cadence.Now().Add(-time.Second), UpdatedAt: cadence.Now(),
		}))
		cadence.Tick(t.Context())
		rows, err := store.Series.ListSeriesForPath(t.Context(), canonical)
		testutil.FailErr(t, "read scanners", err)
		scans, err := store.Reads.ListByCanonicalPath(t.Context(), canonical)
		testutil.FailErr(t, "read scans", err)
		if len(rows) != 0 || len(scans) != 0 {
			t.Errorf("%s: %d scheduled scanners and %d scans, want none", root.Name, len(rows), len(scans))
		}
	}
}

func TestRecordFullPassLeavesNothingWhenNoScannerOwesIt(t *testing.T) {
	cadence, store, _, canonical := attachedCadence(t)
	rows, err := store.Series.ListSeriesForPath(t.Context(), canonical)
	testutil.FailErr(t, "list series", err)
	if len(rows) == 0 {
		t.Fatal("expected at least one series row")
	}
	id, err := store.FullPasses.RecordFullPass(t.Context(), scanbase.FullPassRequest{
		Pass: scanbase.FullPassDraft{
			ID:            "pass-unowed",
			CanonicalPath: canonical,
			Scanners:      []string{rows[0].ScannerID},
			Trigger:       api.ScanTriggerManual,
			RequestedAt:   cadence.Now(),
		},
	}, func(*scanbase.SeriesRow, string) bool { return false }, &rows[0])
	testutil.FailErr(t, "record unowed full pass", err)
	if id != "" {
		t.Fatalf("pass id = %q, want empty when no scanner owes it", id)
	}
	passes, err := store.FullPasses.FullPassesForPath(t.Context(), canonical)
	testutil.FailErr(t, "list full passes", err)
	if len(passes) != 0 {
		t.Fatalf("stored %d full passes, want none", len(passes))
	}
}
