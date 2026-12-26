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

func TestAuthorizeWriteDecidesEachRowByItsValues(t *testing.T) {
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
					ID:            "user_questions.ask",
					Owner:         []WriteOwnerRule{{Role: OwnerSelfSession}},
					Forms:         []WriteFormSpec{{Kind: WriteFormInsert}, {Kind: WriteFormUpdate, Columns: []string{"prompt"}}},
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
		},
	}

	reach := Reach{
		Kinds:           AllKinds(),
		WriteOperations: map[string]bool{"user_questions.ask": true, "user_questions.ask_secret": true},
		Topology:        Topology{SessionID: "sess-1"},
	}

	// Two rows of one statement can be two operations with different effects.
	insert := func(r Reach, kind string) WriteDecision {
		return r.AuthorizeWrite(uqRel, WriteAttempt{
			Form:    WriteFormInsert,
			Columns: []string{"kind", "prompt"},
			Values:  map[string]any{"kind": kind, "prompt": "text"},
			Context: WriteContextForegroundSQLite,
			Mode:    WriteModeNormal,
		})
	}
	narrowed := reach
	narrowed.WriteOperations = map[string]bool{"user_questions.ask": true}
	for _, tc := range []struct {
		reach  Reach
		kind   string
		id     string
		effect EffectClass
		reason WriteRefusalReason
	}{
		{reach, "ordinary", "user_questions.ask", EffectHostState, ""},
		{reach, "secret", "user_questions.ask_secret", EffectCredential, ""},
		{reach, "other", "", "", ReasonUnknownOperation},
		{narrowed, "ordinary", "user_questions.ask", EffectHostState, ""},
		{narrowed, "secret", "", "", ReasonOperationDenied},
	} {
		if got := insert(tc.reach, tc.kind); got.OperationID != tc.id || got.Effect != tc.effect || got.Reason != tc.reason || got.Allowed != (tc.reason == "") {
			t.Errorf("%s = %+v, want %s %s %q", tc.kind, got, tc.id, tc.effect, tc.reason)
		}
	}

	update := func(cols ...string) WriteDecision {
		return reach.AuthorizeWrite(uqRel, WriteAttempt{
			Form:      WriteFormUpdate,
			Columns:   cols,
			Before:    map[string]any{"kind": "ordinary", "prompt": "old"},
			Values:    map[string]any{"kind": "ordinary", "prompt": "new"},
			TargetRow: map[string]any{"session_id": "sess-1"},
			Context:   WriteContextForegroundSQLite,
			Mode:      WriteModeNormal,
		})
	}
	if got := update("prompt"); !got.Allowed {
		t.Errorf("update of the prompt: %+v", got)
	}
	// Writing the kind is refused even when the value stays the same.
	if got := update("prompt", "kind"); got.Reason != ReasonCheckImmutable {
		t.Errorf("update of the kind: %+v", got)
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
		Kinds:           AllKinds(),
		WriteOperations: map[string]bool{"notes.write": true},
		Topology: Topology{
			SessionID: "sess-w1",
			WorkerID:  "w1",
			LegID:     "leg-1",
			IsWorker:  true,
		},
	}

	// A profile that grants no operation writes nothing.
	noGrant := worker
	noGrant.WriteOperations = nil
	if dec := noGrant.AuthorizeWrite(rel, WriteAttempt{
		Form:    WriteFormInsert,
		Columns: []string{"text"},
		Context: WriteContextForegroundSQLite,
		Mode:    WriteModeNormal,
	}); dec.Allowed || dec.Reason != ReasonOperationDenied {
		t.Fatalf("no granted operation = %+v, want operation_denied", dec)
	}

	// A mode that the host has not stated writes nothing.
	if dec := worker.AuthorizeWrite(rel, WriteAttempt{
		Form:    WriteFormInsert,
		Columns: []string{"text"},
		Context: WriteContextForegroundSQLite,
	}); dec.Allowed || dec.Reason != ReasonReadOnlyMode {
		t.Fatalf("unstated mode = %+v, want read_only", dec)
	}

	// Rowid aliases are refused as COMMAND_DATABASE_HOST_OWNED.
	if dec := worker.AuthorizeWrite(rel, WriteAttempt{
		Form:    WriteFormInsert,
		Columns: []string{"rowid", "text"},
		Context: WriteContextForegroundSQLite,
		Mode:    WriteModeNormal,
	}); dec.Allowed || dec.Reason != ReasonHostOwnedColumn {
		t.Fatalf("rowid alias insert = %+v, want COMMAND_DATABASE_HOST_OWNED", dec)
	}

	// A rule against coordination bars new rounds, not the writes of a worker
	// that already runs.
	deniedWorker := worker
	deniedWorker.DeniedKinds = map[Kind]bool{CoordinationKind: true}
	if dec := deniedWorker.AuthorizeWrite(rel, WriteAttempt{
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
		Kinds:           AllKinds(),
		WriteOperations: map[string]bool{"workers.start": true},
		DeniedKinds:     map[Kind]bool{CoordinationKind: true},
		Topology: Topology{
			SessionID:           "sess-coord",
			ChildWorkerSessions: map[string]string{"w1": "sess-w1"},
		},
	}
	if dec := deniedCoord.AuthorizeWrite(workersRel, WriteAttempt{
		Form:      WriteFormInsert,
		Columns:   []string{"name"},
		TargetRow: map[string]any{"worker_id": "w1"},
		Context:   WriteContextForegroundSQLite,
		Mode:      WriteModeNormal,
	}); dec.Allowed || dec.Reason != ReasonRoleDenied {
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
		Kinds:           AllKinds(),
		WriteOperations: map[string]bool{"dual_coord.insert": true},
		Topology: Topology{
			SessionID:           "sess-coord",
			ChildWorkerSessions: map[string]string{"w1": "sess-w1"},
		},
	}
	decWorkerTarget := coord.AuthorizeWrite(dualRel, WriteAttempt{
		Form:      WriteFormInsert,
		Columns:   []string{"note"},
		TargetRow: map[string]any{"worker_id": "w1", "session_id": "sess-w1"},
		Context:   WriteContextForegroundSQLite,
		Mode:      WriteModeNormal,
	})
	if !decWorkerTarget.Allowed || decWorkerTarget.OwnerRole != OwnerCoordinatorWorkers {
		t.Fatalf("worker target = %+v, want OwnerCoordinatorWorkers", decWorkerTarget)
	}
	decSessionTarget := coord.AuthorizeWrite(dualRel, WriteAttempt{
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

func TestJobColumnValidationAndOwnership(t *testing.T) {
	baseSpec := func() *WriteSpec {
		return &WriteSpec{
			JobColumn: "task_id",
			Columns: map[string]WriteColumnSpec{
				"path":    {Authority: ColumnAgent},
				"task_id": {Authority: ColumnHost},
			},
			Operations: []WriteOperation{
				{
					ID:        "path_reservations.release",
					Owner:     []WriteOwnerRule{{Role: OwnerWorkerLeg}},
					Forms:     []WriteFormSpec{{Kind: WriteFormDelete}},
					Settles:   SettleCommit,
					Service:   "github.com/lycaon/lycaon/internal/call.(*ReservationRows).Apply",
					Effect:    EffectHostState,
					StableKey: []string{"path", "task_id"},
				},
			},
		}
	}

	if err := baseSpec().validate(); err != nil {
		t.Fatalf("valid job column spec rejected: %v", err)
	}

	nonHost := baseSpec()
	nonHost.Columns["task_id"] = WriteColumnSpec{Authority: ColumnAgent}
	if err := nonHost.validate(); err == nil {
		t.Fatal("expected error for non-host job column")
	}

	ownRows := baseSpec()
	ownRows.OwnRows = true
	if err := ownRows.validate(); err == nil {
		t.Fatal("expected error for job column combined with OwnRows")
	}

	nonWorker := baseSpec()
	nonWorker.Operations[0].Owner = []WriteOwnerRule{{Role: OwnerCoordinatorSession}}
	if err := nonWorker.validate(); err == nil {
		t.Fatal("expected error for non-worker owner on job column relation")
	}

	rel := Relation{
		Name:    "path_reservations",
		Kind:    CoordinationKind,
		Columns: []string{"path", "task_id"},
		Write:   baseSpec(),
	}
	worker := Reach{
		Kinds:           AllKinds(),
		WriteOperations: map[string]bool{"path_reservations.release": true},
		Topology: Topology{
			IsWorker:  true,
			SessionID: "sess-w1",
			WorkerID:  "w1",
			LegID:     "leg-1",
			JobID:     "job-1",
		},
	}
	ownDecision := worker.AuthorizeWrite(rel, WriteAttempt{
		Form:      WriteFormDelete,
		TargetRow: map[string]any{"path": "a.go", "task_id": "job-1"},
		Context:   WriteContextForegroundSQLite,
		Mode:      WriteModeNormal,
	})
	if !ownDecision.Allowed {
		t.Fatalf("own job row delete refused: %+v", ownDecision)
	}
	otherDecision := worker.AuthorizeWrite(rel, WriteAttempt{
		Form:      WriteFormDelete,
		TargetRow: map[string]any{"path": "a.go", "task_id": "job-2"},
		Context:   WriteContextForegroundSQLite,
		Mode:      WriteModeNormal,
	})
	if otherDecision.Allowed || otherDecision.Reason != ReasonNotOwnWorker {
		t.Fatalf("other job row delete = %+v, want ReasonNotOwnWorker", otherDecision)
	}
}

func TestWriteSpecOutcomeNotices(t *testing.T) {
	t.Parallel()

	rel, ok := Lookup(PathReservations)
	if !ok || rel.Write == nil {
		t.Fatal("path_reservations write spec missing")
	}
	if got := rel.Write.OutcomeNotice("blocked"); got == "" {
		t.Fatal("path_reservations blocked outcome notice must be non-empty")
	}
	if got := rel.Write.OutcomeNotice("reserved"); got != "" {
		t.Fatalf("path_reservations reserved outcome notice = %q, want empty", got)
	}
	var nilSpec *WriteSpec
	if got := nilSpec.OutcomeNotice("blocked"); got != "" {
		t.Fatalf("nil WriteSpec OutcomeNotice = %q, want empty", got)
	}

	valid := &WriteSpec{
		Columns:        map[string]WriteColumnSpec{"path": {Authority: ColumnAgent}},
		OutcomeNotices: map[string]string{"blocked": "held by another worker"},
		Operations: []WriteOperation{{
			ID:      "t.insert",
			Owner:   []WriteOwnerRule{{Role: OwnerWorkerLeg}},
			Forms:   []WriteFormSpec{{Kind: WriteFormInsert}},
			Settles: SettleCommit,
			Service: "github.com/lycaon/lycaon/internal/call.(*ReservationRows).Apply",
			Effect:  EffectHostState,
		}},
	}
	if err := validateWrite(valid); err != nil {
		t.Fatalf("valid OutcomeNotices rejected: %v", err)
	}
	valid.OutcomeNotices = map[string]string{"": "held"}
	if err := validateWrite(valid); err == nil {
		t.Fatal("expected blank outcome name to fail validation")
	}
	valid.OutcomeNotices = map[string]string{"blocked": "   "}
	if err := validateWrite(valid); err == nil {
		t.Fatal("expected blank outcome notice message to fail validation")
	}
}
