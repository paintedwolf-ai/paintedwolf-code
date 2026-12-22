package recordrelations

import (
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

func TestClassifyWriteSQLCTEsConflictsAndScalarReplace(t *testing.T) {
	t.Parallel()

	t.Run("cte_insert_select_classified_as_insert_select", func(t *testing.T) {
		t.Parallel()
		got, err := ClassifyWriteSQL("WITH pending AS (SELECT 'w1' AS name, 'brief' AS brief) INSERT INTO workers(name, brief) SELECT name, brief FROM pending")
		if err != nil {
			t.Fatalf("ClassifyWriteSQL error: %v", err)
		}
		if !got.IsWrite || got.Relation != "workers" || got.Form != WriteFormInsertSelect || got.HasConflictClause {
			t.Fatalf("got %+v, want insert_select on workers without conflict clause", got)
		}
		if len(got.Columns) != 2 || got.Columns[0] != "name" || got.Columns[1] != "brief" {
			t.Fatalf("columns = %v, want [name brief]", got.Columns)
		}
	})

	t.Run("scalar_replace_is_not_conflict_clause", func(t *testing.T) {
		t.Parallel()
		stmts := []string{
			"INSERT INTO shared_findings(summary, body, ref) VALUES (replace('a-b', '-', '_'), 'body', 'ref')",
			"UPDATE workers SET results_ahead = 2 WHERE replace(name, 'x', 'y') = 'w1'",
			"WITH x AS (SELECT replace('a', 'a', 'b') AS s) INSERT INTO shared_findings(summary, body, ref) SELECT s, 'b', 'r' FROM x",
		}
		for _, sql := range stmts {
			got, err := ClassifyWriteSQL(sql)
			if err != nil {
				t.Fatalf("ClassifyWriteSQL(%q) error: %v", sql, err)
			}
			if !got.IsWrite || got.HasConflictClause {
				t.Fatalf("ClassifyWriteSQL(%q) = %+v, want IsWrite=true HasConflictClause=false", sql, got)
			}
		}
	})

	t.Run("conflict_clauses_detected", func(t *testing.T) {
		t.Parallel()
		stmts := []string{
			"REPLACE INTO shared_findings(summary, body, ref) VALUES ('s', 'b', 'r')",
			"INSERT OR REPLACE INTO shared_findings(summary, body, ref) VALUES ('s', 'b', 'r')",
			"INSERT OR IGNORE INTO shared_findings(summary, body, ref) VALUES ('s', 'b', 'r')",
			"INSERT INTO shared_findings(summary, body, ref) VALUES ('s', 'b', 'r') ON CONFLICT DO NOTHING",
			"UPDATE OR ABORT workers SET stop = 'requested' WHERE worker_id = 'w1'",
		}
		for _, sql := range stmts {
			got, err := ClassifyWriteSQL(sql)
			if err != nil {
				t.Fatalf("ClassifyWriteSQL(%q) error: %v", sql, err)
			}
			if !got.IsWrite || !got.HasConflictClause {
				t.Fatalf("ClassifyWriteSQL(%q) = %+v, want HasConflictClause=true", sql, got)
			}
		}
	})

	t.Run("discriminator_literal_extracted", func(t *testing.T) {
		t.Parallel()
		got, err := ClassifyWriteSQL("INSERT INTO user_questions(kind, prompt) VALUES ('secret', 'API key?')")
		if err != nil {
			t.Fatalf("ClassifyWriteSQL error: %v", err)
		}
		if got.Values["kind"] != "secret" || got.Values["prompt"] != "API key?" {
			t.Fatalf("Values = %#v, want kind=secret prompt=API key?", got.Values)
		}
	})
}

func TestWriteOperationsResolutionAndOverlapValidation(t *testing.T) {
	t.Parallel()

	// Secret vs ordinary user_questions use closed discriminator and distinct effects.
	uqSpec := &WriteSpec{
		Columns: map[string]WriteColumnSpec{
			"question_id": {Authority: ColumnHost},
			"kind":        {Authority: ColumnAgent, Shape: ShapeText},
			"prompt":      {Authority: ColumnAgent, Shape: ShapeText},
		},
		Operations: []WriteOperation{
			{
				ID:            "user_questions.ask",
				Owner:         []WriteOwnerRule{{Role: OwnerSelfSession}},
				Forms:         []WriteFormSpec{{Kind: WriteFormInsert}},
				Discriminator: &WriteDiscriminator{Column: "kind", Values: []string{"ordinary"}},
				Defaults:      map[string]any{"kind": "ordinary"},
				Settles:       SettleCommit,
				Service:       "github.com/lycaon/lycaon/internal/findings.(*SQLStore).Append",
				Effect:        EffectHostState,
				IDColumn:      "question_id",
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
	}
	if err := uqSpec.validate(); err != nil {
		t.Fatalf("valid discriminated spec rejected: %v", err)
	}
	rel := Relation{Name: "user_questions", Kind: SessionKind, Columns: []string{"question_id", "kind", "prompt"}, Write: uqSpec}
	reach := Reach{
		Kinds:      AllKinds(),
		WriteKinds: map[Kind]bool{SessionKind: true},
		Topology:   Topology{SessionID: "sess-1"},
	}

	// Secret question resolves to ask_secret with EffectCredential.
	decSecret := reach.AuthorizeWrite(rel, WriteRequest{
		Form:    WriteFormInsert,
		Columns: []string{"kind", "prompt"},
		Values:  map[string]any{"kind": "secret", "prompt": "Token?"},
		Context: WriteContextForegroundSQLite,
		Mode:    WriteModeNormal,
	})
	if !decSecret.Allowed || decSecret.OperationID != "user_questions.ask_secret" || decSecret.Effect != EffectCredential {
		t.Fatalf("secret question decision = %+v, want ask_secret/credential", decSecret)
	}

	// Ordinary question (via default kind) resolves to ask with EffectHostState.
	decOrd := reach.AuthorizeWrite(rel, WriteRequest{
		Form:    WriteFormInsert,
		Columns: []string{"prompt"},
		Context: WriteContextForegroundSQLite,
		Mode:    WriteModeNormal,
	})
	if !decOrd.Allowed || decOrd.OperationID != "user_questions.ask" || decOrd.Effect != EffectHostState {
		t.Fatalf("ordinary question decision = %+v, want ask/host_state", decOrd)
	}

	// Unknown discriminator value is rejected before staging.
	decBad := reach.AuthorizeWrite(rel, WriteRequest{
		Form:    WriteFormInsert,
		Columns: []string{"kind", "prompt"},
		Values:  map[string]any{"kind": "unknown_kind", "prompt": "x"},
		Context: WriteContextForegroundSQLite,
		Mode:    WriteModeNormal,
	})
	if decBad.Allowed || decBad.Refusal == nil || decBad.Refusal.Reason != ReasonUnknownOperation {
		t.Fatalf("unknown discriminator = %+v, want unknown_operation", decBad)
	}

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
	if dec := worker.AuthorizeWrite(rel, WriteRequest{
		Form:    WriteFormInsert,
		Columns: []string{"text"},
		Context: WriteContextForegroundSQLite,
		Mode:    WriteMode("bogus"),
	}); dec.Allowed || dec.Refusal == nil || dec.Refusal.Reason != ReasonReadOnlyMode {
		t.Fatalf("invalid mode = %+v, want read_only refusal", dec)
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

	// Conflict clause refused before staging.
	if dec := worker.AuthorizeWrite(rel, WriteRequest{
		Form:              WriteFormInsert,
		Columns:           []string{"text"},
		Context:           WriteContextForegroundSQLite,
		Mode:              WriteModeNormal,
		HasConflictClause: true,
	}); dec.Allowed || dec.Refusal == nil || dec.Refusal.Reason != ReasonConflictClauseNotAllowed {
		t.Fatalf("conflict clause = %+v, want conflict_clause_not_allowed", dec)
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
