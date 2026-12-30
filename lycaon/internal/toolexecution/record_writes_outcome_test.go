package toolexecution

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

type stubReservationOutcomeService struct{}

func (stubReservationOutcomeService) Validate(context.Context, *sql.Tx, recordcommits.Commit, recordcommits.Owed, []recordrelations.WriteRequest) error {
	return nil
}

func (stubReservationOutcomeService) Apply(_ context.Context, _ *sql.Tx, _ recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	rows := make([]recordcommits.RowResult, 0, len(requests))
	for _, req := range requests {
		path, _ := req.Values["path"].(string)
		switch path {
		case "src/a.go":
			rows = append(rows, recordcommits.RowResult{Relation: req.Relation, RowID: path, Changed: false, Outcome: "blocked"})
		case "./src/c.go":
			rows = append(rows, recordcommits.RowResult{Relation: req.Relation, RowID: "src/c.go", Changed: true, Outcome: "reserved_normalized"})
		default:
			rows = append(rows, recordcommits.RowResult{Relation: req.Relation, RowID: path, Changed: true, Outcome: "reserved"})
		}
	}
	return rows, nil
}

func openOutcomeTestStore(t *testing.T) (*db.Store, *recordcommits.Store, string) {
	t.Helper()
	rawDB := testdbfixture.OpenPath(t, filepath.Join(t.TempDir(), "outcome.db"))
	testdbseed.InsertSession(t, rawDB, "s", testdbseed.DefaultProjectID)
	store := recordcommits.New(rawDB, db.New(rawDB), recordcommits.Options{})
	rel, ok := recordrelations.Lookup(string(recordrelations.PathReservations))
	if !ok {
		t.Fatal("path_reservations relation not found")
	}
	for _, op := range rel.Write.Operations {
		if !store.Serves(op.Service) {
			testutil.FailErr(t, "bind "+op.Service, store.Bind(op.Service, stubReservationOutcomeService{}))
		}
	}
	return rawDB, store, rel.Write.Operations[0].Service
}

func TestRecordsEndDeliversOutcomeNoticesAndLeavesNoStoreState(t *testing.T) {
	_, store, service := openOutcomeTestStore(t)

	// 1. Writing call with Effects.Out receives commit-settled AND end-settled notices.
	t.Run("commit_and_end_settled", func(t *testing.T) {
		out := &tools.ToolInvocationOut{}
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "s", ToolCallID: "call-outcome-1"},
			Effects:  tools.InvocationEffects{Out: out},
		}
		var records Records
		records.SetWrites(RecordWrites{Store: store})
		host := records.requests(tc)

		call := store.Begin("s", "call-outcome-1", "worker")
		call.OnEnd(host.OnOutcomeNotices)
		reqs := []recordrelations.WriteRequest{
			{Relation: recordrelations.PathReservations, Service: service, Op: recordrelations.RequestInsert, Operation: "path_reservations.reserve", Values: map[string]any{"path": "src/a.go"}},
			{Relation: recordrelations.PathReservations, Service: service, Op: recordrelations.RequestInsert, Operation: "path_reservations.reserve", Values: map[string]any{"path": "src/b.go"}},
			{Relation: recordrelations.PathReservations, Service: service, Op: recordrelations.RequestInsert, Operation: "path_reservations.reserve", Settles: recordrelations.SettleInvocationEnd, Values: map[string]any{"path": "./src/c.go"}},
		}
		prop, err := call.Propose(t.Context(), "op-1", reqs, recordcommits.Admission{})
		testutil.FailErr(t, "propose", err)
		_, err = call.Commit(t.Context(), prop)
		testutil.FailErr(t, "commit", err)
		_, err = call.End(t.Context())
		testutil.FailErr(t, "end", err)

		got := out.Facts.RecordOutcomeNotices
		want := []guidance.RecordOutcomeNotice{
			{Relation: string(recordrelations.PathReservations), RowID: "src/a.go", Outcome: "blocked"},
			{Relation: string(recordrelations.PathReservations), RowID: "src/c.go", Outcome: "reserved_normalized"},
		}
		if !slices.Equal(got, want) {
			t.Fatalf("collected outcome notices = %#v, want %#v", got, want)
		}
		if out.Facts.RecordOutcomeNoticesUnknown {
			t.Fatalf("unexpected RecordOutcomeNoticesUnknown on clean read")
		}
		if store.LiveCalls() != 0 {
			t.Fatalf("store.LiveCalls() = %d after End, want 0", store.LiveCalls())
		}
	})

	// 2. Writing call WITHOUT Effects.Out leaves nothing behind in the store.
	t.Run("no_effects_out_leaves_no_state", func(t *testing.T) {
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "s", ToolCallID: "call-no-out"},
		}
		var records Records
		records.SetWrites(RecordWrites{Store: store})
		host := records.requests(tc)

		call := store.Begin("s", "call-no-out", "worker")
		call.OnEnd(host.OnOutcomeNotices)
		reqs := []recordrelations.WriteRequest{
			{Relation: recordrelations.PathReservations, Service: service, Op: recordrelations.RequestInsert, Operation: "path_reservations.reserve", Values: map[string]any{"path": "src/a.go"}},
		}
		prop, err := call.Propose(t.Context(), "op-no-out", reqs, recordcommits.Admission{})
		testutil.FailErr(t, "propose", err)
		_, err = call.Commit(t.Context(), prop)
		testutil.FailErr(t, "commit", err)
		_, err = call.End(t.Context())
		testutil.FailErr(t, "end", err)

		if store.LiveCalls() != 0 {
			t.Fatalf("store.LiveCalls() = %d after End without Effects.Out, want 0", store.LiveCalls())
		}
	})
}

func TestRecordsCollectOutcomeNoticesUnknownOnCorruptOutcomeAndFailingQuery(t *testing.T) {
	// 1. Mixed insert whose stored commit_outcome is unreadable: surfaces
	//    RecordOutcomeNoticesUnknown once, naming path_reservations.
	t.Run("unreadable_outcome", func(t *testing.T) {
		rawDB, store, service := openOutcomeTestStore(t)
		out := &tools.ToolInvocationOut{}
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "s", ToolCallID: "call-corrupt"},
			Effects:  tools.InvocationEffects{Out: out},
		}
		var records Records
		records.SetWrites(RecordWrites{Store: store})
		host := records.requests(tc)

		call := store.Begin("s", "call-corrupt", "worker")
		call.OnEnd(host.OnOutcomeNotices)
		reqs := []recordrelations.WriteRequest{
			{Relation: recordrelations.PathReservations, Service: service, Op: recordrelations.RequestInsert, Operation: "path_reservations.reserve", Values: map[string]any{"path": "src/a.go"}},
			{Relation: recordrelations.PathReservations, Service: service, Op: recordrelations.RequestInsert, Operation: "path_reservations.reserve", Values: map[string]any{"path": "src/b.go"}},
		}
		prop, err := call.Propose(t.Context(), "op-corrupt", reqs, recordcommits.Admission{})
		testutil.FailErr(t, "propose", err)
		_, err = call.Commit(t.Context(), prop)
		testutil.FailErr(t, "commit", err)

		// Corrupt the stored commit_outcome JSON shape (valid JSON for SQLite's
		// CHECK constraint, undecodable into recordcommits.Outcome) before End.
		_, err = rawDB.ExecContext(t.Context(), `UPDATE record_commits SET commit_outcome = '{"rows":"not-an-array"}' WHERE tool_call_id = ?`, "call-corrupt")
		testutil.FailErr(t, "corrupt commit_outcome", err)

		_, err = call.End(t.Context())
		testutil.FailErr(t, "end", err)

		if !out.Facts.RecordOutcomeNoticesUnknown {
			t.Fatal("expected RecordOutcomeNoticesUnknown for corrupt commit_outcome")
		}
		if !slices.Equal(out.Facts.RecordOutcomeUnknownRelations, []string{string(recordrelations.PathReservations)}) {
			t.Fatalf("unknown relations = %#v, want [%s]", out.Facts.RecordOutcomeUnknownRelations, recordrelations.PathReservations)
		}
		rendered := guidance.RenderRecordOutcomeUnknown(out.Facts.RecordOutcomeNoticesUnknown, out.Facts.RecordOutcomeUnknownRelations)
		if rendered == "" || rendered != string(recordrelations.PathReservations)+": "+recordrelations.OutcomeNoticesUnknown {
			t.Fatalf("rendered unknown notice = %q", rendered)
		}
	})

	// 2. Failing query (closed DB):
	//    - writing call surfaces RecordOutcomeNoticesUnknown once;
	//    - non-writing call says nothing.
	t.Run("failing_query_writing_vs_non_writing", func(t *testing.T) {
		rawDB, store, service := openOutcomeTestStore(t)
		var records Records
		records.SetWrites(RecordWrites{Store: store})

		writeOut := &tools.ToolInvocationOut{}
		writeTC := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "s", ToolCallID: "call-write-fail-query"},
			Effects:  tools.InvocationEffects{Out: writeOut},
		}
		writeCall := store.Begin("s", "call-write-fail-query", "worker")
		writeCall.OnEnd(records.requests(writeTC).OnOutcomeNotices)
		reqs := []recordrelations.WriteRequest{
			{Relation: recordrelations.PathReservations, Service: service, Op: recordrelations.RequestInsert, Operation: "path_reservations.reserve", Values: map[string]any{"path": "src/a.go"}},
		}
		prop, err := writeCall.Propose(t.Context(), "op-fail-query", reqs, recordcommits.Admission{})
		testutil.FailErr(t, "propose", err)
		_, err = writeCall.Commit(t.Context(), prop)
		testutil.FailErr(t, "commit", err)

		nonWriteOut := &tools.ToolInvocationOut{}
		nonWriteTC := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "s", ToolCallID: "call-no-writes"},
			Effects:  tools.InvocationEffects{Out: nonWriteOut},
		}
		nonWriteCall := store.Begin("s", "call-no-writes", "worker")
		nonWriteCall.OnEnd(records.requests(nonWriteTC).OnOutcomeNotices)

		// Close DB so ListRecordCommitsForCall fails at End.
		testutil.FailErr(t, "close db", rawDB.Close())

		// Non-writing call: says nothing even though DB is closed.
		_, err = nonWriteCall.End(t.Context())
		testutil.FailErr(t, "end non-writing call", err)
		if nonWriteOut.Facts.RecordOutcomeNoticesUnknown || len(nonWriteOut.Facts.RecordOutcomeNotices) != 0 {
			t.Fatalf("non-writing call with failing DB raised facts: %+v", nonWriteOut.Facts)
		}

		// Writing call: surfaces RecordOutcomeNoticesUnknown once.
		_, _ = writeCall.End(t.Context())
		if !writeOut.Facts.RecordOutcomeNoticesUnknown {
			t.Fatal("writing call with failing DB did not set RecordOutcomeNoticesUnknown")
		}
		rendered := guidance.RenderRecordOutcomeUnknown(writeOut.Facts.RecordOutcomeNoticesUnknown, writeOut.Facts.RecordOutcomeUnknownRelations)
		if rendered != recordrelations.OutcomeNoticesUnknown {
			t.Fatalf("rendered unknown notice = %q, want %q", rendered, recordrelations.OutcomeNoticesUnknown)
		}
		if store.LiveCalls() != 0 {
			t.Fatalf("store.LiveCalls() = %d after End, want 0", store.LiveCalls())
		}
	})
}
