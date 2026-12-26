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

func (stubReservationOutcomeService) Prepare(_ context.Context, req recordrelations.WriteRequest) (recordrelations.WriteRequest, error) {
	return req, nil
}

func (stubReservationOutcomeService) Validate(_ context.Context, _ *sql.Tx, _ recordcommits.Commit, _ []recordrelations.WriteRequest, _ recordcommits.Owed) error {
	return nil
}

func (stubReservationOutcomeService) Apply(_ context.Context, _ *sql.Tx, _ recordcommits.Commit, requests []recordrelations.WriteRequest, _ recordcommits.Owed) ([]recordcommits.RowOutcome, error) {
	rows := make([]recordcommits.RowOutcome, 0, len(requests))
	for _, req := range requests {
		path, _ := req.Values["path"].(string)
		outcome := "reserved"
		switch path {
		case "src/a.go":
			outcome = "blocked"
		case "src/c.go":
			outcome = "normalized"
		}
		rows = append(rows, recordcommits.RowOutcome{
			Relation: req.Relation,
			RowID:    path,
			Outcome:  outcome,
		})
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

	call := bench.Store.Begin("s", "call-outcome-1", "worker")
	reqs := []recordrelations.WriteRequest{
		{Relation: recordrelations.PathReservations, Operation: "path_reservations.reserve", Values: map[string]any{"path": "src/a.go"}},
		{Relation: recordrelations.PathReservations, Operation: "path_reservations.reserve", Values: map[string]any{"path": "src/b.go"}},
		{Relation: recordrelations.PathReservations, Operation: "path_reservations.reserve", Values: map[string]any{"path": "src/c.go"}},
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
	out := &tools.LockedToolInvocationOut{}
	records.collectOutcomeNotices(t.Context(), tools.ToolContext{
		Identity: tools.Identity{SessionID: "", ToolCallID: "call-outcome-1"},
		Effects:  tools.Effects{Out: out},
	})
	if len(out.Snapshot().Facts.RecordOutcomeNotices()) != 0 {
		t.Fatalf("expected no notices for empty session id, got %+v", out.Snapshot().Facts.RecordOutcomeNotices())
	}

	// Call with no commits attaches no notices.
	records.collectOutcomeNotices(t.Context(), tools.ToolContext{
		Identity: tools.Identity{SessionID: "s", ToolCallID: "call-empty"},
		Effects:  tools.Effects{Out: out},
	})
	if len(out.Snapshot().Facts.RecordOutcomeNotices()) != 0 {
		t.Fatalf("expected no notices for empty call, got %+v", out.Snapshot().Facts.RecordOutcomeNotices())
	}

	// Call with blocked + normalized commits attaches both notices in order.
	records.collectOutcomeNotices(t.Context(), tools.ToolContext{
		Identity: tools.Identity{SessionID: "s", ToolCallID: "call-outcome-1"},
		Effects:  tools.Effects{Out: out},
	})
	got := out.Snapshot().Facts.RecordOutcomeNotices()
	want := []guidance.RecordOutcomeNotice{
		{Relation: string(recordrelations.PathReservations), RowID: "src/a.go", Outcome: "blocked"},
		{Relation: string(recordrelations.PathReservations), RowID: "src/c.go", Outcome: "normalized"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("collected outcome notices = %#v, want %#v", got, want)
	}
}
