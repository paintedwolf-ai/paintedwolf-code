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

func TestAuthorizeWriteStrictTargetAndPolicy(t *testing.T) {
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
			Forms: []WriteFormSpec{
				{Kind: WriteFormInsert},
				{Kind: WriteFormUpdate, Columns: []string{"text"}},
				{Kind: WriteFormDelete},
			},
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

	// Invalid mode must fail closed.
	if dec := worker.AuthorizeWrite(rel, WriteRequest{
		Form:    WriteFormInsert,
		Columns: []string{"text"},
		Context: WriteContextForegroundSQLite,
		Mode:    WriteMode("bogus"),
	}); dec.Allowed || dec.Refusal == nil || dec.Refusal.Reason != ReasonReadOnlyMode {
		t.Fatalf("invalid mode = %+v, want read_only refusal", dec)
	}

	// Resolved DeniedKinds refuses with ReasonRoleDenied without any caller bool.
	deniedWorker := worker
	deniedWorker.DeniedKinds = map[Kind]bool{CoordinationKind: true}
	if dec := deniedWorker.AuthorizeWrite(rel, WriteRequest{
		Form:    WriteFormInsert,
		Columns: []string{"text"},
		Context: WriteContextForegroundSQLite,
		Mode:    WriteModeNormal,
	}); dec.Allowed || dec.Refusal == nil || dec.Refusal.Reason != ReasonRoleDenied {
		t.Fatalf("denied coordination kind = %+v, want role_denied", dec)
	}

	// Existing-row mutation with empty, partial, ill-typed or swapped target keys must fail closed.
	badTargets := []struct {
		name string
		row  map[string]any
	}{
		{"empty", nil},
		{"partial_missing_leg", map[string]any{"session_id": "sess-w1", "worker_id": "w1"}},
		{"ill_typed_session", map[string]any{"session_id": int64(42), "worker_id": "w1", "leg_id": "leg-1"}},
		{"empty_string_worker", map[string]any{"session_id": "sess-w1", "worker_id": "", "leg_id": "leg-1"}},
		{"nil_leg", map[string]any{"session_id": "sess-w1", "worker_id": "w1", "leg_id": nil}},
		{"swapped_sibling", map[string]any{"session_id": "sess-w2", "worker_id": "w1", "leg_id": "leg-2"}},
	}
	for _, tc := range badTargets {
		if dec := worker.AuthorizeWrite(rel, WriteRequest{
			Form:      WriteFormUpdate,
			Columns:   []string{"text"},
			TargetRow: tc.row,
			Context:   WriteContextForegroundSQLite,
			Mode:      WriteModeNormal,
		}); dec.Allowed || dec.Refusal == nil || dec.Refusal.Reason != ReasonNotOwnWorker {
			t.Fatalf("update with %s target = %+v, want not_own_worker", tc.name, dec)
		}
	}

	// Existing-row mutation with exact bound (session_id, worker_id, leg_id) succeeds.
	if dec := worker.AuthorizeWrite(rel, WriteRequest{
		Form:      WriteFormUpdate,
		Columns:   []string{"text"},
		TargetRow: map[string]any{"session_id": "sess-w1", "worker_id": "w1", "leg_id": "leg-1"},
		Context:   WriteContextForegroundSQLite,
		Mode:      WriteModeNormal,
	}); !dec.Allowed {
		t.Fatalf("update with exact bound worker target = %+v, want allowed", dec)
	}

	// Coordinator inserting without worker_id target fails closed.
	coord := Reach{
		Kinds:      AllKinds(),
		WriteKinds: DefaultWriteKinds(),
		Topology: Topology{
			SessionID:           "sess-coord",
			ChildWorkerSessions: map[string]string{"w1": "sess-w1"},
		},
	}
	if dec := coord.AuthorizeWrite(rel, WriteRequest{
		Form:      WriteFormInsert,
		Columns:   []string{"worker_id", "text"},
		TargetRow: nil,
		Context:   WriteContextForegroundSQLite,
		Mode:      WriteModeNormal,
	}); dec.Allowed || dec.Refusal == nil || dec.Refusal.Reason != ReasonNotOwnWorker {
		t.Fatalf("coordinator insert with empty target = %+v, want not_own_worker", dec)
	}
	// Coordinator updating own worker without proving session_id fails closed.
	if dec := coord.AuthorizeWrite(rel, WriteRequest{
		Form:      WriteFormUpdate,
		Columns:   []string{"text"},
		TargetRow: map[string]any{"worker_id": "w1"},
		Context:   WriteContextForegroundSQLite,
		Mode:      WriteModeNormal,
	}); dec.Allowed || dec.Refusal == nil || dec.Refusal.Reason != ReasonNotOwnWorker {
		t.Fatalf("coordinator update without session_id pair = %+v, want not_own_worker", dec)
	}
	// Coordinator updating own worker with exact (session_id, worker_id) pair succeeds.
	if dec := coord.AuthorizeWrite(rel, WriteRequest{
		Form:      WriteFormUpdate,
		Columns:   []string{"text"},
		TargetRow: map[string]any{"session_id": "sess-w1", "worker_id": "w1"},
		Context:   WriteContextForegroundSQLite,
		Mode:      WriteModeNormal,
	}); !dec.Allowed {
		t.Fatalf("coordinator update with bound pair = %+v, want allowed", dec)
	}
}
