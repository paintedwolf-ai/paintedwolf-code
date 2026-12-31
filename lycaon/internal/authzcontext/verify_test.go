package authzcontext_test

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/authzcontext"
	"github.com/lycaon/lycaon/internal/authzcontext/authztest"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestVerify_eventReorderBreaks(t *testing.T) {
	ledgerStore := authztest.NewStore(t, "sess-reorder")
	ledger := &authzcontext.Ledger{Store: ledgerStore}
	for i := 0; i < 3; i++ {
		ledger.AppendRecord(context.Background(), authzcontext.RecordInput{
			SessionID:  "sess-reorder",
			Action:     authzcontext.EventActionToolDenied,
			Outcome:    authzcontext.EventOutcomeDenied,
			ResolvedBy: authzcontext.ResolvedBySystemDeny,
			Detail:     authzcontext.DetailInput{Tool: "command"},
		})
	}
	rows, err := ledgerStore.ListEvents(context.Background(), "sess-reorder")
	if err != nil || len(rows) != 3 {
		t.Fatalf("events = %d err = %v", len(rows), err)
	}
	if br := authzcontext.VerifyEvents("sess-reorder", rows); br != nil {
		t.Fatalf("verify before reorder: %+v", br)
	}
	reordered := []authzcontext.Event{rows[1], rows[0], rows[2]}
	if br := authzcontext.VerifyEvents("sess-reorder", reordered); br == nil {
		t.Fatal("expected verify break after reorder")
	}
	if br := authzcontext.VerifyEvents("sess-reorder", reordered); br.Table != authzcontext.ChainTableEvents {
		t.Fatalf("table = %q want authz_events", br.Table)
	}
}

func TestVerify_sqlEventTamperAndReorder(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "store.db"))

	store := authzcontext.NewSQLStore(sqlDB)
	ledger := &authzcontext.Ledger{Store: store}
	insertSession(t, sqlDB, "sess-sql-reorder", time.Now().UTC())
	for i := 0; i < 3; i++ {
		ledger.AppendRecord(context.Background(), authzcontext.RecordInput{
			SessionID:  "sess-sql-reorder",
			Action:     authzcontext.EventActionToolDenied,
			Outcome:    authzcontext.EventOutcomeDenied,
			ResolvedBy: authzcontext.ResolvedBySystemDeny,
			Detail:     authzcontext.DetailInput{Tool: "command"},
		})
	}
	br, err := authzcontext.Verify(context.Background(), sqlDB)
	if err != nil || br != nil {
		t.Fatalf("verify before tamper br=%+v err=%v", br, err)
	}
	if _, err := sqlDB.ExecContext(context.Background(), `DROP TRIGGER authz_events_immutable`); err != nil {
		testutil.FailErr(t, "drop trigger", err)
	}
	if _, err := sqlDB.ExecContext(context.Background(), `UPDATE authz_events SET row_hash = '00' WHERE session_id = ? AND event_seq = 2`, "sess-sql-reorder"); err != nil {
		testutil.FailErr(t, "tamper row_hash", err)
	}
	br, err = authzcontext.Verify(context.Background(), sqlDB)
	if err != nil {
		testutil.FailErr(t, "verify after tamper", err)
	}
	if br == nil || br.Table != authzcontext.ChainTableEvents {
		t.Fatalf("want event chain break, got br=%+v", br)
	}

	if _, err := sqlDB.ExecContext(context.Background(), `
		UPDATE authz_events SET event_seq = 999 WHERE session_id = ? AND event_seq = 1
	`, "sess-sql-reorder"); err != nil {
		testutil.FailErr(t, "stage reorder", err)
	}
	if _, err := sqlDB.ExecContext(context.Background(), `
		UPDATE authz_events SET event_seq = 1 WHERE session_id = ? AND event_seq = 2
	`, "sess-sql-reorder"); err != nil {
		testutil.FailErr(t, "reorder step 2", err)
	}
	if _, err := sqlDB.ExecContext(context.Background(), `
		UPDATE authz_events SET event_seq = 2 WHERE session_id = ? AND event_seq = 999
	`, "sess-sql-reorder"); err != nil {
		testutil.FailErr(t, "reorder step 3", err)
	}
	br, err = authzcontext.Verify(context.Background(), sqlDB)
	if err != nil {
		testutil.FailErr(t, "verify after reorder", err)
	}
	if br == nil {
		t.Fatal("expected verify break after reorder")
	}
}

func TestListEvents_newestFirstLimit(t *testing.T) {
	ledgerStore := authztest.NewStore(t, "sess-list")
	ledger := &authzcontext.Ledger{Store: ledgerStore}
	for i := 0; i < 5; i++ {
		ledger.AppendRecord(context.Background(), authzcontext.RecordInput{
			SessionID:  "sess-list",
			Action:     authzcontext.EventActionToolDenied,
			Outcome:    authzcontext.EventOutcomeDenied,
			ResolvedBy: authzcontext.ResolvedBySystemDeny,
			Detail:     authzcontext.DetailInput{Tool: "command"},
		})
	}
	got, err := authzcontext.ListEvents(context.Background(), ledgerStore, "sess-list", 2)
	if err != nil {
		testutil.FailErr(t, "list", err)
	}
	if len(got) != 2 {
		t.Fatalf("len = %d want 2", len(got))
	}
	if got[0].EventSeq != 5 || got[1].EventSeq != 4 {
		t.Fatalf("order = [%d,%d] want newest first [5,4]", got[0].EventSeq, got[1].EventSeq)
	}
}

func TestExportSessionAuthz_jsonlHead(t *testing.T) {
	ledgerStore := authztest.NewStore(t, "sess-export")
	sealer := &authzcontext.Sealer{Store: ledgerStore}
	sess := &api.Session{ID: "sess-export", ProjectID: "p1", AgentType: "implementer", Posture: api.SessionPostureBuild}
	if err := sealer.Seal(context.Background(), sess, "implement", ""); err != nil {
		testutil.FailErr(t, "seal first context", err)
	}
	if err := sealer.Seal(context.Background(), sess, "explore", ""); err != nil {
		testutil.FailErr(t, "seal second context", err)
	}
	ledger := &authzcontext.Ledger{Store: ledgerStore}
	ledger.AppendRecord(context.Background(), authzcontext.RecordInput{
		SessionID:  "sess-export",
		Action:     authzcontext.EventActionToolDenied,
		Outcome:    authzcontext.EventOutcomeDenied,
		ResolvedBy: authzcontext.ResolvedBySystemDeny,
		Detail:     authzcontext.DetailInput{Tool: "command"},
	})
	ledger.AppendRecord(context.Background(), authzcontext.RecordInput{
		SessionID:  "sess-export",
		Action:     authzcontext.EventActionToolDenied,
		Outcome:    authzcontext.EventOutcomeDenied,
		ResolvedBy: authzcontext.ResolvedBySystemDeny,
		Detail:     authzcontext.DetailInput{Tool: "edit"},
	})

	storedContexts, err := ledgerStore.ListContexts(context.Background(), "sess-export")
	testutil.FailErr(t, "list stored contexts", err)
	if len(storedContexts) != 2 {
		t.Fatalf("stored contexts = %d, want 2", len(storedContexts))
	}
	storedEvents, err := ledgerStore.ListEvents(context.Background(), "sess-export")
	testutil.FailErr(t, "list stored events", err)
	if len(storedEvents) != 2 {
		t.Fatalf("stored events = %d, want 2", len(storedEvents))
	}

	var buf bytes.Buffer
	if err := authzcontext.ExportSessionAuthz(context.Background(), &buf, ledgerStore, "sess-export"); err != nil {
		testutil.FailErr(t, "export", err)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("lines = %d, want 2 contexts + 2 events + 1 head", len(lines))
	}

	type exportedContextRow struct {
		Kind       string `json:"kind"`
		SessionID  string `json:"session_id"`
		ContextSeq int    `json:"context_seq"`
		RowHash    string `json:"row_hash"`
	}
	type exportedEventRow struct {
		Kind      string `json:"kind"`
		SessionID string `json:"session_id"`
		EventSeq  int    `json:"event_seq"`
		RowHash   string `json:"row_hash"`
	}
	type exportedHeadRow struct {
		Kind            string `json:"kind"`
		SessionID       string `json:"session_id"`
		ContextHeadHash string `json:"context_head_hash"`
		EventHeadHash   string `json:"event_head_hash"`
		ContextSeq      int    `json:"context_seq"`
		EventSeq        int    `json:"event_seq"`
	}

	var exportedContexts []exportedContextRow
	for i := range 2 {
		var row exportedContextRow
		testutil.FailErr(t, "decode context line", json.Unmarshal([]byte(lines[i]), &row))
		if row.Kind != "context" || row.SessionID != "sess-export" || row.ContextSeq != storedContexts[i].ContextSeq || row.RowHash == "" || row.RowHash != storedContexts[i].RowHash {
			t.Fatalf("exported context[%d] = %+v, want seq=%d hash=%q", i, row, storedContexts[i].ContextSeq, storedContexts[i].RowHash)
		}
		exportedContexts = append(exportedContexts, row)
	}
	var exportedEvents []exportedEventRow
	for i := range 2 {
		var row exportedEventRow
		testutil.FailErr(t, "decode event line", json.Unmarshal([]byte(lines[2+i]), &row))
		if row.Kind != "event" || row.SessionID != "sess-export" || row.EventSeq != storedEvents[i].EventSeq || row.RowHash == "" || row.RowHash != storedEvents[i].RowHash {
			t.Fatalf("exported event[%d] = %+v, want seq=%d hash=%q", i, row, storedEvents[i].EventSeq, storedEvents[i].RowHash)
		}
		exportedEvents = append(exportedEvents, row)
	}

	var head exportedHeadRow
	testutil.FailErr(t, "decode head line", json.Unmarshal([]byte(lines[4]), &head))
	lastCtx := exportedContexts[len(exportedContexts)-1]
	lastEvt := exportedEvents[len(exportedEvents)-1]
	if head.Kind != "head" || head.SessionID != "sess-export" {
		t.Fatalf("unexpected head identity: %+v", head)
	}
	if head.ContextHeadHash == "" || head.ContextHeadHash != lastCtx.RowHash || head.ContextHeadHash != storedContexts[1].RowHash {
		t.Fatalf("context_head_hash = %q, want %q", head.ContextHeadHash, storedContexts[1].RowHash)
	}
	if head.EventHeadHash == "" || head.EventHeadHash != lastEvt.RowHash || head.EventHeadHash != storedEvents[1].RowHash {
		t.Fatalf("event_head_hash = %q, want %q", head.EventHeadHash, storedEvents[1].RowHash)
	}
	if head.ContextSeq != lastCtx.ContextSeq || head.ContextSeq != storedContexts[1].ContextSeq || head.ContextSeq != 2 {
		t.Fatalf("context_seq = %d, want 2", head.ContextSeq)
	}
	if head.EventSeq != lastEvt.EventSeq || head.EventSeq != storedEvents[1].EventSeq || head.EventSeq != 2 {
		t.Fatalf("event_seq = %d, want 2", head.EventSeq)
	}
}

func TestSQLStore_contextTamperTable(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "store.db"))

	store := authzcontext.NewSQLStore(sqlDB)
	insertSession(t, sqlDB, "sess-ctx-tamper", time.Now().UTC())
	c := authzcontext.Assemble(authzcontext.AssembleInput{
		Session:   &api.Session{ID: "sess-ctx-tamper", ProjectID: "p1"},
		ProfileID: "implement",
		Profile:   sandbox.ToolProfile{ID: "implement", Tools: map[string]bool{"read": true}},
		Perms:     settings.ApprovalConfig{Posture: gate.PostureBalanced},
	})
	if _, err := store.AppendContext(context.Background(), c); err != nil {
		testutil.FailErr(t, "append", err)
	}
	if _, err := sqlDB.ExecContext(context.Background(), `DROP TRIGGER authorization_contexts_immutable`); err != nil {
		testutil.FailErr(t, "drop trigger", err)
	}
	if _, err := sqlDB.ExecContext(context.Background(), `UPDATE authorization_contexts SET row_hash = '00' WHERE session_id = ?`, "sess-ctx-tamper"); err != nil {
		testutil.FailErr(t, "tamper", err)
	}
	br, err := authzcontext.Verify(context.Background(), sqlDB)
	if err != nil {
		testutil.FailErr(t, "verify", err)
	}
	if br == nil || br.Table != authzcontext.ChainTableContexts {
		t.Fatalf("want context break, got %+v", br)
	}
}

func TestVerifyBindsTheResolvingPersonIntoTheChain(t *testing.T) {
	const sessionID = "sess-resolver"
	database := testdbfixture.Open(t, "authorization.db")
	insertSession(t, database, sessionID, time.Now().UTC())
	resolverID := testdbseed.OwnerID(t, database)
	ledgerStore := authzcontext.NewSQLStore(database)
	ledger := &authzcontext.Ledger{Store: ledgerStore}
	testutil.FailErr(t, "record resolving person", ledger.AppendGate(t.Context(), authzcontext.RecordInput{
		SessionID:        sessionID,
		Action:           authzcontext.EventActionApprovalDecision,
		Outcome:          authzcontext.EventOutcomeAllowed,
		ResolvedBy:       authzcontext.ResolvedByHuman,
		ResolverPersonID: resolverID,
		Detail:           authzcontext.DetailInput{Tool: "command"},
	}))
	rows, err := ledgerStore.ListEvents(t.Context(), sessionID)
	testutil.FailErr(t, "list events", err)
	if len(rows) != 1 || rows[0].ResolverPersonID != resolverID {
		t.Fatalf("events = %+v", rows)
	}
	if br := authzcontext.VerifyEvents(sessionID, rows); br != nil {
		t.Fatalf("verify before tamper: %+v", br)
	}
	rows[0].ResolverPersonID = ""
	if br := authzcontext.VerifyEvents(sessionID, rows); br == nil {
		t.Fatal("changing the resolving person did not break the chain")
	}
}
