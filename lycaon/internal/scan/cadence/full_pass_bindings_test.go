//go:build integration

package cadence

import (
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/policycode"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	scantoolapi "github.com/lycaon/lycaon/internal/scan/toolapi"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestFullPassScansTakeTheBindingsOfEveryRequester(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "cadence.db")
	testdbseed.InsertSession(t, sqlDB, "session-a", testdbseed.DefaultProjectID)
	testdbseed.InsertWorkflowRun(t, sqlDB, "run-b", "session-b", testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, sqlDB, "session-c", testdbseed.DefaultProjectID)
	cadence, store := newTestCadenceOn(t, newTestClock(), sqlDB)
	dir := t.TempDir()
	seedNonEmptyProject(t, dir)
	testutil.FailErr(t, "attach", cadence.BaselineRoot(t.Context(), dir))
	canonical, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "canonical path", err)
	busy := occupyScanner(t, store, canonical, "lycaon-sast")

	first, err := cadence.RequestFull(t.Context(), dir, nil, api.ScanTriggerManual, scanbase.FullScanContext{SessionID: "session-a"})
	testutil.FailErr(t, "session request", err)
	second, err := cadence.RequestFull(t.Context(), dir, nil, api.ScanTriggerPhaseEnter, scanbase.FullScanContext{WorkflowRunID: "run-b", SessionID: "session-b"})
	testutil.FailErr(t, "workflow request", err)
	if second.ID != first.ID {
		t.Fatalf("workflow request recorded pass %s, want it to join %s", second.ID, first.ID)
	}
	passes, err := store.FullPasses.FullPassesForWorkflowRun(t.Context(), "run-b")
	testutil.FailErr(t, "passes for run", err)
	if len(passes) != 1 || passes[0].ID != first.ID || passes[0].Started() {
		t.Fatalf("run passes before start = %+v", passes)
	}

	finishBusyScan(t, cadence, store, busy)
	for label, list := range map[string]func() ([]api.CodeScan, error){
		"session-a": func() ([]api.CodeScan, error) { return store.Reads.ListBySessionID(t.Context(), "session-a") },
		"session-b": func() ([]api.CodeScan, error) { return store.Reads.ListBySessionID(t.Context(), "session-b") },
		"run-b":     func() ([]api.CodeScan, error) { return store.Reads.ListByWorkflowRunID(t.Context(), "run-b") },
	} {
		scans, err := list()
		testutil.FailErr(t, "list "+label+" scans", err)
		if len(scans) != 3 {
			t.Fatalf("%s holds %d scans, want the pass's three", label, len(scans))
		}
	}

	third, err := cadence.RequestFull(t.Context(), dir, []string{"lycaon-sast"}, api.ScanTriggerScanPack, scanbase.FullScanContext{SessionID: "session-c"})
	testutil.FailErr(t, "late request", err)
	late, err := store.Reads.ListBySessionID(t.Context(), "session-c")
	testutil.FailErr(t, "list late session scans", err)
	if third.ID != first.ID || len(late) != 3 {
		t.Fatalf("late requester joined %s holding %d scans, want %s with three", third.ID, len(late), first.ID)
	}

	// Whoever joins after a member ended is owed that end; no other end follows.
	ended, err := store.Runs.ClaimNext(t.Context())
	testutil.FailErr(t, "claim a member", err)
	_, err = store.Runs.MarkComplete(t.Context(), ended, &scanoutput.Result{})
	testutil.FailErr(t, "complete a member", err)
	testdbseed.InsertSession(t, sqlDB, "session-d", testdbseed.DefaultProjectID)
	testutil.FailErr(t, "join after the end", store.FullPasses.BindFullPassRequester(t.Context(), first.ID, scanbase.FullScanContext{SessionID: "session-d"}))
	owed, err := owedresults.Open(t.Context(), sqlDB, "session-d")
	testutil.FailErr(t, "read what the last requester is owed", err)
	if len(owed) != 1 || owed[0].SourceID != ended.ID {
		t.Fatalf("the last requester is owed %+v, want the end of %s", owed, ended.ID)
	}
}

func TestFullPassRequestNeedsARunnableScanner(t *testing.T) {
	cadence, _, dir, _ := attachedCadence(t)
	cadence.Registry.(*scantest.MockRegistry).Scanners = nil
	if _, err := cadence.RequestFull(t.Context(), dir, nil, api.ScanTriggerManual, scanbase.FullScanContext{}); !errors.Is(err, scanbase.ErrNoScannerAvailable) {
		t.Fatalf("request with no scanner = %v, want ErrNoScannerAvailable", err)
	}
}

func TestFullPassReceiptReadsMembersThatHaveNotStarted(t *testing.T) {
	cadence, store, dir, canonical := attachedCadence(t)
	views := scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses}
	occupyScanner(t, store, canonical, "lycaon-sast")
	pass, err := cadence.RequestFull(t.Context(), dir, nil, api.ScanTriggerScanPack, scanbase.FullScanContext{})
	testutil.FailErr(t, "request full", err)

	for _, read := range []func() (string, error){
		func() (string, error) {
			return views.FullPassReceipt(t.Context(), pass, scantoolapi.ReceiptOptions{})
		},
		func() (string, error) {
			return views.SummarizeFullPass(t.Context(), pass.ID, "summary", nil)
		},
	} {
		out, err := read()
		testutil.FailErr(t, "read pass receipt", err)
		var receipt scantoolapi.ScanPackToolResult
		testutil.FailErr(t, "decode receipt", json.Unmarshal([]byte(out), &receipt))
		if receipt.PassID != pass.ID || receipt.Status != api.CodeScanStatusPending || len(receipt.ScanIDs) != 0 {
			t.Fatalf("waiting receipt = %s", out)
		}
		if len(receipt.PerScan) != 3 {
			t.Fatalf("per_scan = %+v, want every member", receipt.PerScan)
		}
		for _, row := range receipt.PerScan {
			if row.PassPhase == "" || row.ScanID != "" {
				t.Fatalf("waiting member row = %+v", row)
			}
		}
	}

	_, err = views.SummarizeFullPass(t.Context(), "missing-pass", "summary", nil)
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.ScanPassNotFound || reject.Data["pass_id"] != "missing-pass" {
		t.Fatalf("unknown pass = %v, want %s", err, policycode.ScanPassNotFound)
	}
}

func TestFullPassListsOrderEqualRequestTimesByAdmission(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "full-pass-order.db")
	testdbseed.InsertWorkflowRun(t, sqlDB, "run-order", "session-order", testdbseed.DefaultProjectID)
	store := scanbase.NewSQLStore(sqlDB)
	canonical := t.TempDir()
	requestedAt := newTestClock().Now()
	firstID := "ffffffff-ffff-4fff-8fff-ffffffffffff"
	secondID := "00000000-0000-4000-8000-000000000001"
	for _, id := range []string{firstID, secondID} {
		testutil.FailErr(t, "insert full pass "+id, store.FullPasses.InsertFullPass(t.Context(), scanbase.FullPassDraft{
			ID: id, CanonicalPath: canonical, Scanners: []string{"lycaon-sast"},
			Trigger: api.ScanTriggerManual, RequestedAt: requestedAt,
		}))
	}
	for _, id := range []string{secondID, firstID} {
		testutil.FailErr(t, "bind full pass "+id, store.FullPasses.BindFullPassRequester(t.Context(), id,
			scanbase.FullScanContext{WorkflowRunID: "run-order"}))
	}
	byPath, err := store.FullPasses.FullPassesForPath(t.Context(), canonical)
	testutil.FailErr(t, "list root full passes", err)
	byRun, err := store.FullPasses.FullPassesForWorkflowRun(t.Context(), "run-order")
	testutil.FailErr(t, "list workflow full passes", err)
	for _, result := range []struct {
		name   string
		passes []scanbase.FullPass
	}{
		{name: "root", passes: byPath},
		{name: "workflow", passes: byRun},
	} {
		if len(result.passes) != 2 {
			t.Fatalf("%s pass count = %d, want 2", result.name, len(result.passes))
		}
		if result.passes[0].ID != secondID || result.passes[1].ID != firstID {
			t.Fatalf("%s order = [%s, %s], want admission order [%s, %s]", result.name,
				result.passes[0].ID, result.passes[1].ID, secondID, firstID)
		}
	}
}

func TestFullPassOwedForSessionCountsOnlyThePassesTheSessionRequested(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "full-pass-owed-session.db")
	testdbseed.InsertSession(t, sqlDB, "session-requester", testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, sqlDB, "session-bystander", testdbseed.DefaultProjectID)
	store := scanbase.NewSQLStore(sqlDB)
	canonical := t.TempDir()
	passID := "11111111-1111-4111-8111-111111111111"
	testutil.FailErr(t, "insert full pass", store.FullPasses.InsertFullPass(t.Context(), scanbase.FullPassDraft{
		ID: passID, CanonicalPath: canonical, Scanners: []string{"lycaon-sast"},
		Trigger: api.ScanTriggerManual, RequestedAt: newTestClock().Now(),
	}))
	testutil.FailErr(t, "bind requester", store.FullPasses.BindFullPassRequester(t.Context(), passID,
		scanbase.FullScanContext{SessionID: "session-requester"}))
	series := scanbase.SeriesRow{
		CanonicalPath: canonical, ScannerID: "lycaon-sast", DesiredPassID: passID, DesiredTrigger: api.ScanTriggerManual,
	}
	testutil.FailErr(t, "owe the pass", store.Series.UpsertSeries(t.Context(), series))

	for session, want := range map[string]bool{"session-requester": true, "session-bystander": false} {
		owed, err := store.FullPasses.FullPassOwedForSession(t.Context(), session)
		testutil.FailErr(t, "owed for "+session, err)
		if owed != want {
			t.Fatalf("pass owed to %s = %t, want %t", session, owed, want)
		}
	}
	if owed, err := store.FullPasses.OwedPassesForPath(t.Context(), canonical); err != nil || len(owed) == 0 {
		t.Fatalf("root pass owed = %+v, %v; the root still owes it", owed, err)
	}

	series.DesiredPassID, series.DesiredTrigger = "", ""
	testutil.FailErr(t, "settle the pass", store.Series.UpsertSeries(t.Context(), series))
	if owed, err := store.FullPasses.FullPassOwedForSession(t.Context(), "session-requester"); err != nil || owed {
		t.Fatalf("a settled pass is still owed to its requester: %t, %v", owed, err)
	}
}

func TestFullPassWorkflowEntryConcurrentAdmissionDeduplicatesAndReentryStartsFresh(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "full-pass-entry-dedup.db")
	testdbseed.InsertWorkflowRun(t, sqlDB, "run-entry", "session-entry", testdbseed.DefaultProjectID)
	cadence, store := newTestCadenceOn(t, newTestClock(), sqlDB)
	dir := t.TempDir()
	seedNonEmptyProject(t, dir)
	testutil.FailErr(t, "attach", cadence.BaselineRoot(t.Context(), dir))
	canonical, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "canonical path", err)
	busy := occupyScanner(t, store, canonical, "lycaon-sast")

	// Two concurrent callers for the same committed entry admit one pass.
	start := make(chan struct{})
	passes := make([]scanbase.FullPass, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			passes[idx], errs[idx] = cadence.RequestFull(t.Context(), dir, nil, api.ScanTriggerPhaseEnter, scanbase.FullScanContext{
				WorkflowRunID:   "run-entry",
				WorkflowEntryID: 1,
				SessionID:       "session-entry",
			})
		}(i)
	}
	close(start)
	wg.Wait()
	testutil.FailErr(t, "first concurrent RequestFull", errs[0])
	testutil.FailErr(t, "second concurrent RequestFull", errs[1])
	if passes[0].ID == "" || passes[0].ID != passes[1].ID {
		t.Fatalf("concurrent entry 1 admitted two passes: %s vs %s", passes[0].ID, passes[1].ID)
	}
	entry1Passes, err := store.FullPasses.FullPassesForWorkflowEntry(t.Context(), "run-entry", 1)
	testutil.FailErr(t, "passes for entry 1", err)
	if len(entry1Passes) != 1 || entry1Passes[0].ID != passes[0].ID {
		t.Fatalf("entry 1 passes = %+v, want 1 pass %s", entry1Passes, passes[0].ID)
	}

	// Finish the first pass, then re-enter the phase with entry 3: a new pass is started.
	finishBusyScan(t, cadence, store, busy)
	for {
		claimed, err := store.Runs.ClaimNext(t.Context())
		if errors.Is(err, scanbase.ErrNoPendingScans) {
			break
		}
		testutil.FailErr(t, "claim pass 1 scan", err)
		if claimed == nil {
			break
		}
		won, err := store.Runs.MarkComplete(t.Context(), claimed, &scanoutput.Result{})
		testutil.FailErr(t, "complete pass 1 scan", err)
		if !won {
			t.Fatalf("pass 1 scan %s completion lost", claimed.ID)
		}
		completed, err := store.Reads.Get(t.Context(), claimed.ID)
		testutil.FailErr(t, "read completed pass 1 scan", err)
		cadence.OnTerminal(t.Context(), *completed)
		cadence.Tick(t.Context())
	}

	reentryPass, err := cadence.RequestFull(t.Context(), dir, nil, api.ScanTriggerPhaseEnter, scanbase.FullScanContext{
		WorkflowRunID:   "run-entry",
		WorkflowEntryID: 3,
		SessionID:       "session-entry",
	})
	testutil.FailErr(t, "reentry RequestFull", err)
	if reentryPass.ID == passes[0].ID {
		t.Fatalf("reentry entry 3 reused finished entry 1 pass %s", passes[0].ID)
	}
	entry3Passes, err := store.FullPasses.FullPassesForWorkflowEntry(t.Context(), "run-entry", 3)
	testutil.FailErr(t, "passes for entry 3", err)
	if len(entry3Passes) != 1 || entry3Passes[0].ID != reentryPass.ID {
		t.Fatalf("entry 3 passes = %+v, want 1 pass %s", entry3Passes, reentryPass.ID)
	}
	// Entry 1 lookup still isolates only entry 1's pass.
	entry1After, err := store.FullPasses.FullPassesForWorkflowEntry(t.Context(), "run-entry", 1)
	testutil.FailErr(t, "entry 1 passes after reentry", err)
	if len(entry1After) != 1 || entry1After[0].ID != passes[0].ID {
		t.Fatalf("entry 1 passes after reentry = %+v, want only %s", entry1After, passes[0].ID)
	}
}

func TestEnqueueBindsFullPassRequestersAtomically(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "atomic-pass-bind.db")
	testdbseed.InsertWorkflowRun(t, sqlDB, "run-atomic", "sess-atomic", testdbseed.DefaultProjectID)
	store := scanbase.NewSQLStore(sqlDB)
	canonical := t.TempDir()
	now := newTestClock().Now()
	const passID = "pass-atomic-1"
	testutil.FailErr(t, "insert pass", store.FullPasses.InsertFullPass(t.Context(), scanbase.FullPassDraft{
		ID: passID, CanonicalPath: canonical, Scanners: []string{"lycaon-sast"},
		Trigger: api.ScanTriggerManual, RequestedAt: now,
	}))
	testutil.FailErr(t, "bind pass requester", store.FullPasses.BindFullPassRequester(t.Context(), passID, scanbase.FullScanContext{
		SessionID: "sess-atomic", WorkflowRunID: "run-atomic",
	}))

	rec := api.CodeScan{
		ID: "scan-atomic-1", CanonicalPath: canonical, ScannerID: "lycaon-sast",
		Categories: []api.ScanCategory{api.ScanCategorySAST},
		Status:     api.CodeScanStatusPending, CreatedAt: now, AssessmentID: passID,
	}
	_, err := sqlDB.ExecContext(t.Context(), `CREATE TRIGGER reject_binding BEFORE INSERT ON workflow_scan_bindings
		BEGIN SELECT RAISE(ABORT, 'binding unavailable'); END`)
	testutil.FailErr(t, "interrupt workflow binding", err)
	if err := store.Runs.Insert(t.Context(), rec, nil, ""); err == nil {
		t.Fatal("insert succeeded without the workflow binding")
	}
	partial, err := store.Reads.ListBySessionID(t.Context(), "sess-atomic")
	testutil.FailErr(t, "read session after rollback", err)
	if len(partial) != 0 {
		t.Fatalf("partially visible scan after failed binding: %+v", partial)
	}
	_, err = sqlDB.ExecContext(t.Context(), "DROP TRIGGER reject_binding")
	testutil.FailErr(t, "restore workflow binding", err)
	testutil.FailErr(t, "insert same scan after recovery", store.Runs.Insert(t.Context(), rec, nil, ""))

	bySession, err := store.Reads.ListBySessionID(t.Context(), "sess-atomic")
	testutil.FailErr(t, "ListBySessionID", err)
	if len(bySession) != 1 || bySession[0].ID != "scan-atomic-1" {
		t.Fatalf("session scans = %+v, want [scan-atomic-1] bound atomically on insert", bySession)
	}
	byWorkflow, err := store.Reads.ListByWorkflowRunID(t.Context(), "run-atomic")
	testutil.FailErr(t, "ListByWorkflowRunID", err)
	if len(byWorkflow) != 1 || byWorkflow[0].ID != "scan-atomic-1" {
		t.Fatalf("workflow scans = %+v, want [scan-atomic-1] bound atomically on insert", byWorkflow)
	}
}
