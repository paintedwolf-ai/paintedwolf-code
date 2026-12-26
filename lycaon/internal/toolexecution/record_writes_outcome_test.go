package toolexecution

import (
	"context"
	"database/sql"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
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
}
