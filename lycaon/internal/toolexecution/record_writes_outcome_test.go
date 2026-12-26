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
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
	"github.com/lycaon/lycaon/internal/testutil/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil/testdbseed"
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

func TestRecordsCollectOutcomeNoticesAttachesFacts(t *testing.T) {
	bench := recordcommitstest.New(t, "s")
	bench.Open()

	rel, ok := recordrelations.Lookup(string(recordrelations.PathReservations))
	if !ok {
		t.Fatal("path_reservations relation not found")
	}
	for _, op := range rel.Write.Operations {
		if !bench.Store.Serves(op.Service) {
			testutil.FailErr(t, "bind "+op.Service, bench.Store.Bind(op.Service, stubReservationOutcomeService{}))
		}
	}

	service := rel.Write.Operations[0].Service
	call := bench.Store.Begin("s", "call-outcome-1", "worker")
	reqs := []recordrelations.WriteRequest{
		{Relation: recordrelations.PathReservations, Service: service, Operation: "path_reservations.reserve", Values: map[string]any{"path": "src/a.go"}},
		{Relation: recordrelations.PathReservations, Service: service, Operation: "path_reservations.reserve", Values: map[string]any{"path": "src/b.go"}},
		{Relation: recordrelations.PathReservations, Service: service, Operation: "path_reservations.reserve", Values: map[string]any{"path": "./src/c.go"}},
	}
	prop, err := call.Propose(t.Context(), "op-1", reqs, recordcommits.Admission{})
	testutil.FailErr(t, "propose", err)
	_, err = call.Commit(t.Context(), prop)
	testutil.FailErr(t, "commit", err)
	_, err = call.End(t.Context())
	testutil.FailErr(t, "end", err)

	var records Records
	records.SetWrites(RecordWrites{Store: bench.Store})

	// Missing identity or output does nothing.
	out := &tools.ToolInvocationOut{}
	records.collectOutcomeNotices(t.Context(), tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "", ToolCallID: "call-outcome-1"},
		Effects:  tools.InvocationEffects{Out: out},
	})
	if len(out.Facts.RecordOutcomeNotices) != 0 {
		t.Fatalf("expected no notices for empty session id, got %+v", out.Facts.RecordOutcomeNotices)
	}

	// Call with no commits attaches no notices.
	records.collectOutcomeNotices(t.Context(), tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "s", ToolCallID: "call-empty"},
		Effects:  tools.InvocationEffects{Out: out},
	})
	if len(out.Facts.RecordOutcomeNotices) != 0 {
		t.Fatalf("expected no notices for empty call, got %+v", out.Facts.RecordOutcomeNotices)
	}

	// Call with blocked + normalized commits attaches both notices in order.
	records.collectOutcomeNotices(t.Context(), tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "s", ToolCallID: "call-outcome-1"},
		Effects:  tools.InvocationEffects{Out: out},
	})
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
}

func TestRecordsCollectOutcomeNoticesUnknownOnCorruptOutcomeAndFailingQuery(t *testing.T) {
	openStore := func(t *testing.T) (*db.Store, *recordcommits.Store, string) {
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

	// 1. Mixed insert whose stored commit_outcome is unreadable: surfaces
	//    RecordOutcomeNoticesUnknown once, naming path_reservations.
	t.Run("unreadable_outcome", func(t *testing.T) {
		rawDB, store, service := openStore(t)
		call := store.Begin("s", "call-corrupt", "worker")
		reqs := []recordrelations.WriteRequest{
			{Relation: recordrelations.PathReservations, Service: service, Operation: "path_reservations.reserve", Values: map[string]any{"path": "src/a.go"}},
			{Relation: recordrelations.PathReservations, Service: service, Operation: "path_reservations.reserve", Values: map[string]any{"path": "src/b.go"}},
		}
		prop, err := call.Propose(t.Context(), "op-corrupt", reqs, recordcommits.Admission{})
		testutil.FailErr(t, "propose", err)
		_, err = call.Commit(t.Context(), prop)
		testutil.FailErr(t, "commit", err)
		_, err = call.End(t.Context())
		testutil.FailErr(t, "end", err)

		// Corrupt the stored commit_outcome JSON so readRecord marks it unreadable.
		_, err = rawDB.ExecContext(t.Context(), `UPDATE record_commits SET commit_outcome = '{not-json' WHERE tool_call_id = ?`, "call-corrupt")
		testutil.FailErr(t, "corrupt commit_outcome", err)

		var records Records
		records.SetWrites(RecordWrites{Store: store})
		out := &tools.ToolInvocationOut{}
		records.collectOutcomeNotices(t.Context(), tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "s", ToolCallID: "call-corrupt"},
			Effects:  tools.InvocationEffects{Out: out},
		})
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
		rawDB, store, service := openStore(t)
		call := store.Begin("s", "call-write-fail-query", "worker")
		reqs := []recordrelations.WriteRequest{
			{Relation: recordrelations.PathReservations, Service: service, Operation: "path_reservations.reserve", Values: map[string]any{"path": "src/a.go"}},
		}
		prop, err := call.Propose(t.Context(), "op-fail-query", reqs, recordcommits.Admission{})
		testutil.FailErr(t, "propose", err)
		_, err = call.Commit(t.Context(), prop)
		testutil.FailErr(t, "commit", err)
		_, err = call.End(t.Context())
		testutil.FailErr(t, "end", err)

		// Close DB so ListRecordCommitsForCall fails.
		testutil.FailErr(t, "close db", rawDB.Close())

		var records Records
		records.SetWrites(RecordWrites{Store: store})

		// Non-writing call: says nothing even though DB is closed.
		nonWriteOut := &tools.ToolInvocationOut{}
		records.collectOutcomeNotices(t.Context(), tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "s", ToolCallID: "call-no-writes"},
			Effects:  tools.InvocationEffects{Out: nonWriteOut},
		})
		if nonWriteOut.Facts.RecordOutcomeNoticesUnknown || len(nonWriteOut.Facts.RecordOutcomeNotices) != 0 {
			t.Fatalf("non-writing call with failing DB raised facts: %+v", nonWriteOut.Facts)
		}

		// Writing call: surfaces RecordOutcomeNoticesUnknown once.
		writeOut := &tools.ToolInvocationOut{}
		records.collectOutcomeNotices(t.Context(), tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "s", ToolCallID: "call-write-fail-query"},
			Effects:  tools.InvocationEffects{Out: writeOut},
		})
		if !writeOut.Facts.RecordOutcomeNoticesUnknown {
			t.Fatal("writing call with failing DB did not set RecordOutcomeNoticesUnknown")
		}
		rendered := guidance.RenderRecordOutcomeUnknown(writeOut.Facts.RecordOutcomeNoticesUnknown, writeOut.Facts.RecordOutcomeUnknownRelations)
		if rendered != recordrelations.OutcomeNoticesUnknown {
			t.Fatalf("rendered unknown notice = %q, want %q", rendered, recordrelations.OutcomeNoticesUnknown)
		}
	})
}
