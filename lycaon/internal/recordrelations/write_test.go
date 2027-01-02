package recordrelations

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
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
					Approval: RowApproval{Unjudged: "a fixture"}, Facts: []OperationFact{},
					Label: "Change a row", Several: "Change rows", Chat: ChatItem{Step: true},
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
					Approval: RowApproval{Unjudged: "a fixture"}, Facts: []OperationFact{},
					Label: "Change a row", Several: "Change rows", Chat: ChatItem{Step: true},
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
		Label:   "Change rows",
		Columns: map[string]WriteColumnSpec{"text": {Authority: ColumnAgent}},
		Operations: []WriteOperation{
			{
				Approval: RowApproval{Unjudged: "a fixture"}, Facts: []OperationFact{},
				Label: "Change a row", Several: "Change rows", Chat: ChatItem{Step: true},
				ID:      "op.a",
				Owner:   []WriteOwnerRule{{Role: OwnerSelfSession}},
				Forms:   []WriteFormSpec{{Kind: WriteFormInsert}},
				Settles: SettleCommit,
				Service: "github.com/lycaon/lycaon/internal/findings.(*SQLStore).Append",
				Effect:  EffectHostState,
			},
			{
				Approval: RowApproval{Unjudged: "a fixture"}, Facts: []OperationFact{},
				Label: "Change a row", Several: "Change rows", Chat: ChatItem{Step: true},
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

// A row can decide the turn only once its call has ended.
func TestATurnRuleNeedsTheEndOfTheCall(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		settles SettlePoint
		turn    api.TurnEffectKind
		valid   bool
	}{
		{SettleCommit, "", true},
		{SettleInvocationEnd, "", true},
		{SettleInvocationEnd, api.TurnEffectKindEnds, true},
		{SettleInvocationEnd, api.TurnEffectKindParks, true},
		{SettleCommit, api.TurnEffectKindEnds, false},
		{SettleCommit, api.TurnEffectKindParks, false},
		{SettleInvocationEnd, "other", false},
	} {
		err := validateWriteOperation(&WriteOperation{
			ID: "notes.write", Owner: []WriteOwnerRule{{Role: OwnerSelfSession}}, Forms: []WriteFormSpec{{Kind: WriteFormInsert}},
			Settles: tc.settles, Turn: tc.turn, Service: "github.com/lycaon/lycaon/internal/findings.(*RowService).Apply", Effect: EffectHostState,
			Approval: RowApproval{Tier: "reversible", Title: "Send a message", Text: "{text}"}, Facts: []OperationFact{},
		}, map[string]WriteColumnSpec{"text": {Authority: ColumnAgent}})
		if (err == nil) != tc.valid {
			t.Errorf("turn %q settling at %s: %v", tc.turn, tc.settles, err)
		}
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
					Approval: RowApproval{Unjudged: "a fixture"}, Facts: []OperationFact{},
					Label: "Change a row", Several: "Change rows", Chat: ChatItem{Step: true},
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

	// An INSERT is open to an actor who must name some columns.
	coordinator := worker
	coordinator.Topology = Topology{SessionID: "sess-coord", ChildWorkerSessions: map[string]string{"w1": "sess-w1"}}
	want := []string{"`INSERT`", "`UPDATE (text)`", "`DELETE`"}
	if got := coordinator.Statements(rel, WriteModeNormal, func(string) bool { return true }); !slices.Equal(got, want) {
		t.Fatalf("coordinator statements = %v, want %v", got, want)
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
					Approval: RowApproval{Unjudged: "a fixture"}, Facts: []OperationFact{},
					Label: "Change a row", Several: "Change rows", Chat: ChatItem{Step: true},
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
	for what, tc := range map[string]struct {
		row    map[string]any
		admits bool
	}{
		"by name":                          {map[string]any{"worker_id": "helper"}, true},
		"started by the same command":      {map[string]any{"worker_id": "w-new"}, true},
		"without a name":                   {map[string]any{"worker_id": ""}, false},
		"in a session that is not its own": {map[string]any{"worker_id": "w1", "session_id": "sess-other"}, false},
	} {
		got := coord.AuthorizeWrite(dualRel, WriteAttempt{
			Form: WriteFormInsert, Columns: []string{"note"}, TargetRow: tc.row,
			Context: WriteContextForegroundSQLite, Mode: WriteModeNormal,
		})
		if got.Allowed != tc.admits {
			t.Errorf("a new row for a worker %s = %+v, want admitted: %t", what, got, tc.admits)
		}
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

func TestWriteOperationHostDefaultsValidation(t *testing.T) {
	t.Parallel()
	cols := map[string]WriteColumnSpec{
		"worker_id":     {Authority: ColumnHost},
		"name":          {Authority: ColumnAgent},
		"results_ahead": {Authority: ColumnAgent},
	}
	base := func(hostDefaults []string, defaults map[string]any) *WriteOperation {
		return &WriteOperation{
			Approval: RowApproval{Unjudged: "a fixture"}, Facts: []OperationFact{},
			Label: "Change a row", Several: "Change rows", Chat: ChatItem{Step: true},
			ID:           "workers.insert",
			Owner:        []WriteOwnerRule{{Role: OwnerCoordinatorSession}},
			Forms:        []WriteFormSpec{{Kind: WriteFormInsert}},
			Settles:      SettleCommit,
			Service:      "github.com/lycaon/lycaon/internal/worker.(*WorkerRows).Apply",
			Effect:       EffectHostState,
			IDColumn:     "worker_id",
			Defaults:     defaults,
			HostDefaults: hostDefaults,
		}
	}
	if err := validateWriteOperation(base([]string{"name", "results_ahead"}, nil), cols); err != nil {
		t.Fatalf("valid host_defaults rejected: %v", err)
	}
	for name, op := range map[string]*WriteOperation{
		"undeclared":   base([]string{"missing"}, nil),
		"host column":  base([]string{"worker_id"}, nil),
		"duplicate":    base([]string{"name", "name"}, nil),
		"with literal": base([]string{"name"}, map[string]any{"name": ""}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if err := validateWriteOperation(op, cols); err == nil {
				t.Fatalf("expected validation error for %s", name)
			}
		})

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
					Approval: RowApproval{Unjudged: "a fixture"}, Facts: []OperationFact{},
					Label: "Change a row", Several: "Change rows", Chat: ChatItem{Step: true},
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

	rel, ok := Lookup(string(PathReservations))
	if !ok || rel.Write == nil {
		t.Fatal("path_reservations write spec missing")
	}
	if got := rel.Write.OutcomeNotice("blocked", ""); got == "" {
		t.Fatal("path_reservations blocked outcome notice must be non-empty")
	}
	if got := rel.Write.OutcomeNotice("reserved", ""); got != "" {
		t.Fatalf("path_reservations reserved outcome notice = %q, want empty", got)
	}
	var nilSpec *WriteSpec
	if got := nilSpec.OutcomeNotice("blocked", ""); got != "" {
		t.Fatalf("nil WriteSpec OutcomeNotice = %q, want empty", got)
	}

	valid := &WriteSpec{
		Columns:        map[string]WriteColumnSpec{"path": {Authority: ColumnAgent}},
		OutcomeNotices: map[string]string{"blocked": "held by another worker"},
		Operations: []WriteOperation{{
			Approval: RowApproval{Unjudged: "a fixture"}, Facts: []OperationFact{},
			Label: "Change a row", Several: "Change rows", Chat: ChatItem{Step: true},
			ID:      "t.insert",
			Owner:   []WriteOwnerRule{{Role: OwnerWorkerLeg}},
			Forms:   []WriteFormSpec{{Kind: WriteFormInsert}},
			Settles: SettleCommit,
			Service: "github.com/lycaon/lycaon/internal/call.(*ReservationRows).Apply",
			Effect:  EffectHostState,
		}},
	}
	if err := valid.validate(); err != nil {
		t.Fatalf("valid OutcomeNotices rejected: %v", err)
	}
	valid.OutcomeNotices = map[string]string{"": "held"}
	if err := valid.validate(); err == nil {
		t.Fatal("expected blank outcome name to fail validation")
	}
	valid.OutcomeNotices = map[string]string{"blocked": "   "}
	if err := valid.validate(); err == nil {
		t.Fatal("expected blank outcome notice message to fail validation")
	}
}

// An insert whose key the host gives says when that key is known.
func TestAnInsertSaysWhenItsHostKeyIsKnown(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		edit  func(*WriteOperation)
		valid bool
	}{
		{"before the commit", func(op *WriteOperation) { op.IDColumn = "id" }, true},
		{"at the commit", func(op *WriteOperation) { op.KeyAtCommit = true }, true},
		{"unsaid", func(*WriteOperation) {}, false},
		{"both", func(op *WriteOperation) { op.IDColumn, op.KeyAtCommit = "id", true }, false},
		{"a key of the agent", func(op *WriteOperation) { op.StableKey, op.KeyAtCommit = []string{"text"}, true }, false},
	} {
		op := WriteOperation{
			Approval: RowApproval{Unjudged: "a fixture"}, Facts: []OperationFact{},
			Label: "Change a row", Several: "Change rows", Chat: ChatItem{Step: true},
			ID: "notes.insert", Owner: []WriteOwnerRule{{Role: OwnerSelfSession}}, Forms: []WriteFormSpec{{Kind: WriteFormInsert}},
			Settles: SettleCommit, Service: "github.com/lycaon/lycaon/internal/findings.(*RowService).Apply", Effect: EffectHostState,
			Ask: AskAllowed, StableKey: []string{"id"}, PermanentRows: true, ImmutableRows: true,
		}
		tc.edit(&op)
		spec := &WriteSpec{OwnRows: true, Columns: map[string]WriteColumnSpec{"id": {Authority: ColumnHost}, "text": {Authority: ColumnAgent}}, Operations: []WriteOperation{op}}
		if err := spec.validate(); (err == nil) != tc.valid {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

// A discriminator takes its column's closed values, and can name no other.
func TestADiscriminatorNamesValuesOfItsColumn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ own, want []string }{
		{nil, []string{"requested", "withdrawn"}},
		{[]string{"withdrawn"}, []string{"withdrawn"}},
		{[]string{"other"}, nil},
	} {
		spec := &WriteSpec{
			Columns: map[string]WriteColumnSpec{"id": {Authority: ColumnHost}, "stop": {Authority: ColumnAgent, Values: []string{"requested", "withdrawn"}}},
			Operations: []WriteOperation{{
				Approval: RowApproval{Unjudged: "a fixture"}, Facts: []OperationFact{},
				Label: "Change a row", Several: "Change rows", Chat: ChatItem{Step: true},
				ID: "rows.stop", Owner: []WriteOwnerRule{{Role: OwnerSelfSession}}, Forms: []WriteFormSpec{{Kind: WriteFormUpdate, Columns: []string{"stop"}}},
				Discriminator: &WriteDiscriminator{Column: "stop", Values: tc.own},
				Settles:       SettleCommit, Service: "github.com/lycaon/lycaon/internal/findings.(*RowService).Apply", Effect: EffectHostState,
				Ask: AskAllowed, StableKey: []string{"id"}, PermanentRows: true,
			}},
		}
		spec.resolve()
		err := spec.validate()
		if (err == nil) != (tc.want != nil) || err == nil && !slices.Equal(spec.Operations[0].Discriminator.Values, tc.want) {
			t.Errorf("own values %v: %v, %v", tc.own, spec.Operations[0].Discriminator.Values, err)
		}
	}
}
