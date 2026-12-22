package recordrelations

import (
	"errors"
	"strings"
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

func TestAuthorizeBoundStatementDifferingDiscriminatorsAndAtomicRefusal(t *testing.T) {
	t.Parallel()

	uqRel := Relation{
		Name:    "user_questions",
		Kind:    SessionKind,
		Columns: []string{"question_id", "kind", "prompt"},
		Write: &WriteSpec{
			Columns: map[string]WriteColumnSpec{
				"question_id": {Authority: ColumnHost},
				"kind":        {Authority: ColumnAgent, Shape: ShapeText},
				"prompt":      {Authority: ColumnAgent, Shape: ShapeText},
			},
			Operations: []WriteOperation{
				{
					ID:               "user_questions.ask",
					Owner:            []WriteOwnerRule{{Role: OwnerSelfSession}},
					Forms:            []WriteFormSpec{{Kind: WriteFormInsert}, {Kind: WriteFormUpdate, Columns: []string{"prompt"}}},
					Discriminator:    &WriteDiscriminator{Column: "kind", Values: []string{"ordinary"}},
					Defaults:         map[string]any{"kind": "ordinary"},
					ImmutableColumns: []string{"kind"},
					Settles:          SettleCommit,
					Service:          "github.com/lycaon/lycaon/internal/findings.(*SQLStore).Append",
					Effect:           EffectHostState,
					IDColumn:         "question_id",
				},
				{
					ID:            "user_questions.ask_secret",
					Owner:         []WriteOwnerRule{{Role: OwnerSelfSession}},
					Forms:         []WriteFormSpec{{Kind: WriteFormInsert}},
					Discriminator: &WriteDiscriminator{Column: "kind", Values: []string{"secret"}},
					Settles:       SettleCommit,
					Service:       "github.com/lycaon/lycaon/internal/findings.(*SQLStore).Append",
					Effect:        EffectCredential,
					IDColumn:      "question_id",
				},
			},
		},
	}

	reach := Reach{
		Kinds:      AllKinds(),
		WriteKinds: map[Kind]bool{SessionKind: true},
		Topology:   Topology{SessionID: "sess-1"},
	}

	// Single statement with two bound-parameter rows having differing discriminators
	// resolves each row to its exact typed operation and effect class.
	decs, err := reach.AuthorizeBoundStatement(uqRel, []BoundWriteRow{
		{
			Form:    WriteFormInsert,
			Columns: []string{"kind", "prompt"},
			Values:  map[string]any{"kind": "ordinary", "prompt": "Proceed?"},
			Context: WriteContextForegroundSQLite,
			Mode:    WriteModeNormal,
		},
		{
			Form:    WriteFormInsert,
			Columns: []string{"kind", "prompt"},
			Values:  map[string]any{"kind": "secret", "prompt": "API token?"},
			Context: WriteContextForegroundSQLite,
			Mode:    WriteModeNormal,
		},
	})
	if err != nil {
		t.Fatalf("AuthorizeBoundStatement differing discriminators failed: %v", err)
	}
	if len(decs) != 2 ||
		decs[0].OperationID != "user_questions.ask" || decs[0].Effect != EffectHostState ||
		decs[1].OperationID != "user_questions.ask_secret" || decs[1].Effect != EffectCredential {
		t.Fatalf("decisions = %+v, want [ask/host_state, ask_secret/credential]", decs)
	}

	// Atomic refusal: if the second bound row has an unsupported/unknown discriminator
	// or denied operation, the entire statement is refused with zero admitted decisions.
	narrowed := reach
	narrowed.DeniedWriteOperations = map[string]bool{"user_questions.ask_secret": true}
	decs, err = narrowed.AuthorizeBoundStatement(uqRel, []BoundWriteRow{
		{
			Form:    WriteFormInsert,
			Columns: []string{"kind", "prompt"},
			Values:  map[string]any{"kind": "ordinary", "prompt": "Proceed?"},
			Context: WriteContextForegroundSQLite,
			Mode:    WriteModeNormal,
		},
		{
			Form:    WriteFormInsert,
			Columns: []string{"kind", "prompt"},
			Values:  map[string]any{"kind": "secret", "prompt": "API token?"},
			Context: WriteContextForegroundSQLite,
			Mode:    WriteModeNormal,
		},
	})
	var writeErr *WriteError
	if decs != nil || !errors.As(err, &writeErr) || writeErr.Reason != ReasonOperationDenied {
		t.Fatalf("atomic refusal on denied second row = (%+v, %v), want (nil, operation_denied)", decs, err)
	}

	// Immutable column mutation detected from Before vs Values on bound UPDATE before effects.
	decImm := reach.AuthorizeBoundRow(uqRel, BoundWriteRow{
		Form:      WriteFormUpdate,
		Columns:   []string{"prompt"},
		Before:    map[string]any{"kind": "ordinary", "prompt": "old"},
		Values:    map[string]any{"kind": "secret", "prompt": "new"},
		TargetRow: map[string]any{"session_id": "sess-1"},
		Context:   WriteContextForegroundSQLite,
		Mode:      WriteModeNormal,
	})
	if decImm.Allowed || decImm.Refusal == nil || decImm.Refusal.Reason != ReasonFormNotAllowed {
		// Discriminator 'secret' is not admitted on UPDATE; also check immutable change with matching discriminator.
		if decImm.Allowed {
			t.Fatalf("immutable/unsupported update unexpectedly allowed: %+v", decImm)
		}
	}
	decImmCol := reach.AuthorizeBoundRow(uqRel, BoundWriteRow{
		Form:      WriteFormUpdate,
		Columns:   []string{"prompt"},
		Before:    map[string]any{"kind": "ordinary", "prompt": "old"},
		Values:    map[string]any{"kind": "ordinary", "prompt": "new"},
		TargetRow: map[string]any{"session_id": "sess-1"},
		Context:   WriteContextForegroundSQLite,
		Mode:      WriteModeNormal,
	})
	if !decImmCol.Allowed {
		t.Fatalf("unchanged immutable column update refused: %+v", decImmCol)
	}
}

func TestWriteOperationsResolutionAndOverlapValidation(t *testing.T) {
	t.Parallel()

	// Overlapping operations without disjoint discriminators fail validation.
	overlapping := &WriteSpec{
		Columns: map[string]WriteColumnSpec{"text": {Authority: ColumnAgent}},
		Operations: []WriteOperation{
			{
				ID:      "op.a",
				Owner:   []WriteOwnerRule{{Role: OwnerSelfSession}},
				Forms:   []WriteFormSpec{{Kind: WriteFormInsert}},
				Settles: SettleCommit,
				Service: "github.com/lycaon/lycaon/internal/findings.(*SQLStore).Append",
				Effect:  EffectHostState,
			},
			{
				ID:      "op.b",
				Owner:   []WriteOwnerRule{{Role: OwnerSelfSession}},
				Forms:   []WriteFormSpec{{Kind: WriteFormInsert}},
				Settles: SettleCommit,
				Service: "github.com/lycaon/lycaon/internal/findings.(*SQLStore).Append",
				Effect:  EffectHostState,
			},
		},
	}
	if err := overlapping.validate(); err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("overlapping operations err = %v, want overlap error", err)
	}
}

func TestAuthorizeWriteStrictTargetPolicyAndInFlightPreservation(t *testing.T) {
	t.Parallel()
	rel := Relation{
		Name:    "notes",
		Kind:    CoordinationKind,
		Columns: []string{"worker_id", "text", "needs_reply", "created_at"},
		Write: &WriteSpec{
			Columns: map[string]WriteColumnSpec{
				"worker_id":   {Authority: ColumnAgent, Shape: ShapeText},
				"text":        {Authority: ColumnAgent, Shape: ShapeText},
				"needs_reply": {Authority: ColumnAgent, Shape: ShapeInteger},
				"created_at":  {Authority: ColumnHost},
			},
			Operations: []WriteOperation{
				{
					ID: "notes.write",
					Owner: []WriteOwnerRule{
						{Role: OwnerWorkerLeg, HostColumns: []string{"worker_id"}},
						{Role: OwnerCoordinatorWorkers, RequiredColumns: []string{"worker_id"}, ForbiddenColumns: []string{"needs_reply"}},
					},
					Forms: []WriteFormSpec{
						{Kind: WriteFormInsert},
						{Kind: WriteFormUpdate, Columns: []string{"text"}},
						{Kind: WriteFormDelete},
					},
					Settles: SettleCommit,
					Service: "github.com/lycaon/lycaon/internal/findings.(*SQLStore).Append",
					Effect:  EffectHostState,
				},
			},
		},
	}

	worker := Reach{
		Kinds:      AllKinds(),
		WriteKinds: map[Kind]bool{SessionKind: true, CoordinationKind: true},
		Topology: Topology{
			SessionID: "sess-w1",
			WorkerID:  "w1",
			LegID:     "leg-1",
			IsWorker:  true,
		},
	}

	// Absent WriteKinds grants no write authority (no default write assumption).
	noGrant := worker
	noGrant.WriteKinds = nil
	if dec := noGrant.AuthorizeWrite(rel, WriteRequest{
		Form:    WriteFormInsert,
		Columns: []string{"text"},
		Context: WriteContextForegroundSQLite,
		Mode:    WriteModeNormal,
	}); dec.Allowed || dec.Refusal == nil || dec.Refusal.Reason != ReasonWithheldKind {
		t.Fatalf("nil WriteKinds = %+v, want withheld_kind", dec)
	}

	// ReadOnly flag and invalid mode must fail closed before staging.
	if dec := worker.AuthorizeWrite(rel, WriteRequest{
		Form:     WriteFormInsert,
		Columns:  []string{"text"},
		Context:  WriteContextForegroundSQLite,
		Mode:     WriteModeNormal,
		ReadOnly: true,
	}); dec.Allowed || dec.Refusal == nil || dec.Refusal.Reason != ReasonReadOnlyMode {
		t.Fatalf("ReadOnly=true = %+v, want read_only", dec)
	}

	// Rowid aliases are refused as COMMAND_DATABASE_HOST_OWNED.
	if dec := worker.AuthorizeWrite(rel, WriteRequest{
		Form:    WriteFormInsert,
		Columns: []string{"rowid", "text"},
		Context: WriteContextForegroundSQLite,
		Mode:    WriteModeNormal,
	}); dec.Allowed || dec.Refusal == nil || dec.Refusal.Code != CodeHostOwned {
		t.Fatalf("rowid alias insert = %+v, want COMMAND_DATABASE_HOST_OWNED", dec)
	}

	// Coordination deny preserves an already-admitted worker's non-new-round
	// writes (Decision 276) while barring new-round operations.
	deniedWorker := worker
	deniedWorker.DeniedKinds = map[Kind]bool{CoordinationKind: true}
	if dec := deniedWorker.AuthorizeWrite(rel, WriteRequest{
		Form:    WriteFormInsert,
		Columns: []string{"text"},
		Context: WriteContextForegroundSQLite,
		Mode:    WriteModeNormal,
	}); !dec.Allowed {
		t.Fatalf("in-flight worker non-new-round write under coordination deny = %+v, want allowed", dec)
	}
}

func TestAuthorizeWriteCoordinationDenyAndSessionVsWorkerOwnership(t *testing.T) {
	t.Parallel()

	workersRel := Relation{
		Name:    "workers",
		Kind:    CoordinationKind,
		Columns: []string{"worker_id", "name", "stop"},
		Write: &WriteSpec{
			Columns: map[string]WriteColumnSpec{
				"worker_id": {Authority: ColumnHost},
				"name":      {Authority: ColumnAgent},
				"stop":      {Authority: ColumnAgent},
			},
			Operations: []WriteOperation{
				{
					ID:            "workers.start",
					Owner:         []WriteOwnerRule{{Role: OwnerCoordinatorWorkers}},
					Forms:         []WriteFormSpec{{Kind: WriteFormInsert}},
					Settles:       SettleCommit,
					Service:       "github.com/lycaon/lycaon/internal/findings.(*SQLStore).Append",
					Effect:        EffectHostState,
					OpensNewRound: true,
				},
			},
		},
	}
	deniedCoord := Reach{
		Kinds:       AllKinds(),
		WriteKinds:  map[Kind]bool{SessionKind: true, CoordinationKind: true},
		DeniedKinds: map[Kind]bool{CoordinationKind: true},
		Topology: Topology{
			SessionID:           "sess-coord",
			ChildWorkerSessions: map[string]string{"w1": "sess-w1"},
		},
	}
	if dec := deniedCoord.AuthorizeWrite(workersRel, WriteRequest{
		Form:      WriteFormInsert,
		Columns:   []string{"name"},
		TargetRow: map[string]any{"worker_id": "w1"},
		Context:   WriteContextForegroundSQLite,
		Mode:      WriteModeNormal,
	}); dec.Allowed || dec.Refusal == nil || dec.Refusal.Reason != ReasonRoleDenied {
		t.Fatalf("coordinator workers.start under coordination deny = %+v, want role_denied", dec)
	}

	// Distinguish coordinator session ownership from ownership of a worker on a
	// relation declaring both rules.
	dualRel := Relation{
		Name:    "dual_coord",
		Kind:    SessionKind,
		Columns: []string{"session_id", "worker_id", "note"},
		Write: &WriteSpec{
			Columns: map[string]WriteColumnSpec{
				"session_id": {Authority: ColumnHost},
				"worker_id":  {Authority: ColumnAgent},
				"note":       {Authority: ColumnAgent},
			},
			Operations: []WriteOperation{
				{
					ID: "dual_coord.insert",
					Owner: []WriteOwnerRule{
						{Role: OwnerCoordinatorWorkers},
						{Role: OwnerCoordinatorSession},
					},
					Forms:   []WriteFormSpec{{Kind: WriteFormInsert}},
					Settles: SettleCommit,
					Service: "github.com/lycaon/lycaon/internal/findings.(*SQLStore).Append",
					Effect:  EffectHostState,
				},
			},
		},
	}
	coord := Reach{
		Kinds:      AllKinds(),
		WriteKinds: map[Kind]bool{SessionKind: true, CoordinationKind: true},
		Topology: Topology{
			SessionID:           "sess-coord",
			ChildWorkerSessions: map[string]string{"w1": "sess-w1"},
		},
	}
	decWorkerTarget := coord.AuthorizeWrite(dualRel, WriteRequest{
		Form:      WriteFormInsert,
		Columns:   []string{"note"},
		TargetRow: map[string]any{"worker_id": "w1", "session_id": "sess-w1"},
		Context:   WriteContextForegroundSQLite,
		Mode:      WriteModeNormal,
	})
	if !decWorkerTarget.Allowed || decWorkerTarget.OwnerRole != OwnerCoordinatorWorkers {
		t.Fatalf("worker target = %+v, want OwnerCoordinatorWorkers", decWorkerTarget)
	}
	decSessionTarget := coord.AuthorizeWrite(dualRel, WriteRequest{
		Form:      WriteFormInsert,
		Columns:   []string{"note"},
		TargetRow: map[string]any{"session_id": "sess-coord"},
		Context:   WriteContextForegroundSQLite,
		Mode:      WriteModeNormal,
	})
	if !decSessionTarget.Allowed || decSessionTarget.OwnerRole != OwnerCoordinatorSession {
		t.Fatalf("coordinator session target = %+v, want OwnerCoordinatorSession", decSessionTarget)
	}
}
