package recordrelations

import (
	"testing"
)

func TestParseWriteForm(t *testing.T) {
	t.Parallel()
	valid := []struct {
		raw  string
		kind WriteFormKind
		cols []string
	}{
		{"insert", WriteFormInsert, nil},
		{"insert_select", WriteFormInsertSelect, nil},
		{"delete", WriteFormDelete, nil},
		{"update(stop)", WriteFormUpdate, []string{"stop"}},
		{"update(results_ahead, brief)", WriteFormUpdate, []string{"results_ahead", "brief"}},
	}
	for _, tc := range valid {
		got, err := ParseWriteForm(tc.raw)
		if err != nil {
			t.Fatalf("ParseWriteForm(%q) unexpected error: %v", tc.raw, err)
		}
		if got.Kind != tc.kind || len(got.Columns) != len(tc.cols) {
			t.Fatalf("ParseWriteForm(%q) = %+v, want kind=%s cols=%v", tc.raw, got, tc.kind, tc.cols)
		}
	}
	for _, bad := range []string{"", "upsert", "update()", "update(a, a)", "update(a, )"} {
		if _, err := ParseWriteForm(bad); err == nil {
			t.Errorf("ParseWriteForm(%q) succeeded, want error", bad)
		}
	}
}

func TestAuthorizeWriteBoundaries(t *testing.T) {
	t.Parallel()
	rel := Relation{
		Name:    "notes",
		Kind:    CoordinationKind,
		Columns: []string{"worker_id", "text", "needs_reply", "created_at"},
		Write: &WriteSpec{
			Owner: []WriteOwnerRule{
				{Role: OwnerWorkerLeg, HostColumns: []string{"worker_id"}},
				{Role: OwnerCoordinatorWorkers, RequiredColumns: []string{"worker_id"}, ForbiddenColumns: []string{"needs_reply"}},
			},
			Forms: []WriteFormSpec{{Kind: WriteFormInsert}},
			Columns: map[string]WriteColumnSpec{
				"worker_id":   {Authority: ColumnAgent, Shape: ShapeText},
				"text":        {Authority: ColumnAgent, Shape: ShapeText},
				"needs_reply": {Authority: ColumnAgent, Shape: ShapeInteger},
				"created_at":  {Authority: ColumnHost},
			},
			Settles: SettleCommit,
			Service: "github.com/lycaon/lycaon/internal/findings.(*SQLStore).Append",
			Effect:  EffectHostState,
		},
	}

	worker := Reach{
		Kinds:      AllKinds(),
		WriteKinds: DefaultWriteKinds(),
		Topology: Topology{
			SessionID: "sess-w1",
			WorkerID:  "w1",
			LegID:     "leg-1",
			IsWorker:  true,
		},
	}
	// Worker writing worker_id on notes gets COMMAND_DATABASE_HOST_OWNED.
	if dec := worker.AuthorizeWrite(rel, WriteRequest{
		Form:      WriteFormInsert,
		Columns:   []string{"worker_id", "text"},
		TargetRow: map[string]any{"session_id": "sess-w1", "worker_id": "w1", "leg_id": "leg-1"},
		Context:   WriteContextForegroundSQLite,
		Mode:      WriteModeNormal,
	}); dec.Allowed || dec.Refusal == nil || dec.Refusal.Code != CodeHostOwned {
		t.Fatalf("worker setting worker_id on notes = %+v, want COMMAND_DATABASE_HOST_OWNED", dec)
	}

	// Worker writing text + needs_reply on own leg succeeds.
	if dec := worker.AuthorizeWrite(rel, WriteRequest{
		Form:      WriteFormInsert,
		Columns:   []string{"text", "needs_reply"},
		TargetRow: map[string]any{"session_id": "sess-w1", "worker_id": "w1", "leg_id": "leg-1"},
		Context:   WriteContextForegroundSQLite,
		Mode:      WriteModeNormal,
	}); !dec.Allowed || dec.OwnerRole != OwnerWorkerLeg {
		t.Fatalf("worker valid notes insert = %+v, want allowed", dec)
	}

	coord := Reach{
		Kinds:      AllKinds(),
		WriteKinds: DefaultWriteKinds(),
		Topology: Topology{
			SessionID:           "sess-coord",
			ChildWorkerSessions: map[string]string{"w1": "sess-w1"},
		},
	}
	// Coordinator setting needs_reply on notes is refused.
	if dec := coord.AuthorizeWrite(rel, WriteRequest{
		Form:      WriteFormInsert,
		Columns:   []string{"worker_id", "text", "needs_reply"},
		TargetRow: map[string]any{"session_id": "sess-w1", "worker_id": "w1"},
		Context:   WriteContextForegroundSQLite,
		Mode:      WriteModeNormal,
	}); dec.Allowed || dec.Refusal == nil || dec.Refusal.Reason != ReasonColumnNotAllowed {
		t.Fatalf("coordinator setting needs_reply = %+v, want column_not_allowed", dec)
	}
	// Coordinator omitting required worker_id is refused.
	if dec := coord.AuthorizeWrite(rel, WriteRequest{
		Form:      WriteFormInsert,
		Columns:   []string{"text"},
		TargetRow: map[string]any{"session_id": "sess-w1", "worker_id": "w1"},
		Context:   WriteContextForegroundSQLite,
		Mode:      WriteModeNormal,
	}); dec.Allowed || dec.Refusal == nil || dec.Refusal.Reason != ReasonColumnNotAllowed {
		t.Fatalf("coordinator omitting worker_id = %+v, want column_not_allowed", dec)
	}
	// Coordinator writing worker_id + text on own worker succeeds.
	if dec := coord.AuthorizeWrite(rel, WriteRequest{
		Form:      WriteFormInsert,
		Columns:   []string{"worker_id", "text"},
		TargetRow: map[string]any{"session_id": "sess-w1", "worker_id": "w1"},
		Context:   WriteContextForegroundSQLite,
		Mode:      WriteModeNormal,
	}); !dec.Allowed || dec.OwnerRole != OwnerCoordinatorWorkers {
		t.Fatalf("coordinator valid notes insert = %+v, want allowed", dec)
	}
}
