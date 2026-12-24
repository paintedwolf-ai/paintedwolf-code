package sqlshape

import (
	"testing"
)

type stubCatalog struct {
	rels        map[string]RelationSpec
	idKinds     map[string]string
	permitted   map[string]bool
	effects     map[string][]DeliveryEffect
	calendarDue bool
}

func (s *stubCatalog) LookupRelation(_, name string) (RelationSpec, bool) {
	spec, ok := s.rels[name]
	return spec, ok
}

func (s *stubCatalog) ResolveIDKind(rel string, id ParamValue) (string, bool) {
	if id.Type != ParamText {
		return "", false
	}
	k, ok := s.idKinds[rel+":"+id.Text]
	return k, ok
}

func (s *stubCatalog) CheckTarget(rel string, target ParamValue) TargetCheckResult {
	if target.Type != ParamText {
		return TargetCheckResult{Permitted: false, Detail: "target must be text"}
	}
	ok := s.permitted[rel+":"+target.Text]
	return TargetCheckResult{Permitted: ok, Detail: "target not permitted"}
}

func (s *stubCatalog) DeliveryEffects(dest string) []DeliveryEffect {
	return s.effects[dest]
}

func (s *stubCatalog) HasCalendarDueInstant(_ []CalendarPredicate, _ int) bool {
	return s.calendarDue
}

func testCatalog() *stubCatalog {
	return &stubCatalog{
		calendarDue: true,
		idKinds: map[string]string{
			"tasks:task-1": "worker",
			"tasks:scan-1": "scan",
		},
		permitted: map[string]bool{
			"endpoint_readiness:http://localhost:3000/health": true,
		},
		effects: map[string][]DeliveryEffect{
			"session": {{Relation: "messages"}, {Relation: "events", Kind: "notice"}},
		},
		rels: map[string]RelationSpec{
			"tasks": {
				Name:             "tasks",
				Watchable:        true,
				Kind:             RelationState,
				RevisionScope:    ScopeSession,
				QuestionRelation: true,
				Columns:          []string{"id", "kind", "state", "outcome", "accounted"},
				Keys:             []KeySpec{{Columns: []string{"id"}, Stability: KeyStable, Disclosure: KeyDisclosureRetained}},
				Kinds: map[string]KindSpec{
					"worker": {
						Kind:           "worker",
						RevisionInputs: []RevisionInput{{Store: "main", Table: "worker_jobs", Contract: ContractTransactional}},
					},
					"scan": {
						Kind:                "scan",
						RevisionInputs:      []RevisionInput{{Store: "main", Table: "code_scans", Contract: ContractTransactional}},
						InapplicableColumns: []string{"accounted"},
					},
				},
			},
			"events": {
				Name:              "events",
				Watchable:         true,
				Kind:              RelationOccurrence,
				RevisionScope:     ScopeSession,
				OccurrenceKey:     "seq",
				EpochColumn:       "epoch",
				SupportsSinceOpen: true,
				QuestionRelation:  true,
				Columns:           []string{"seq", "epoch", "kind", "task_id", "requirement_id"},
				RevisionInputs:    []RevisionInput{{Store: "main", Table: "event_log", Contract: ContractTransactional}},
				Kinds: map[string]KindSpec{
					"decision_opened": {Kind: "decision_opened", RevisionInputs: []RevisionInput{{Store: "main", Table: "event_log", Contract: ContractTransactional}}},
					"notice":          {Kind: "notice", RevisionInputs: []RevisionInput{{Store: "main", Table: "event_log", Contract: ContractTransactional}}},
				},
			},
			"scan_findings": {
				Name:           "scan_findings",
				Watchable:      true,
				Kind:           RelationState,
				RevisionScope:  ScopeProject,
				Columns:        []string{"id", "severity", "state", "line_no", "score"},
				IntegerColumns: []string{"line_no"},
				Keys:           []KeySpec{{Columns: []string{"id"}, Stability: KeyPositional, Disclosure: KeyDisclosureHashed}},
				RevisionInputs: []RevisionInput{{Store: "main", Table: "scan_findings", Contract: ContractTransactional}},
			},
			"calls": {
				Name:           "calls",
				Watchable:      true,
				Kind:           RelationState,
				RevisionScope:  ScopeProject,
				Columns:        []string{"site_id", "caller", "callee", "path"},
				SnapshotScoped: []string{"site_id"},
				RevisionInputs: []RevisionInput{{Store: "graph", Table: "calls", Contract: ContractObserved}},
			},
			"elapsed": {
				Name:               "elapsed",
				Watchable:          true,
				Kind:               RelationState,
				RevisionScope:      ScopeSession,
				SubscriptionScoped: true,
				Columns:            []string{"ms"},
				ClockColumns:       []ClockColumnSpec{{Column: "ms", Clock: ClockWall}},
			},
			"process_details": {
				Name:          "process_details",
				Watchable:     true,
				Kind:          RelationState,
				RevisionScope: ScopeSession,
				Columns:       []string{"id", "quiet_ms", "ended_at"},
				Keys:          []KeySpec{{Columns: []string{"id"}, Stability: KeyStable, Disclosure: KeyDisclosureRetained}},
				ClockColumns:  []ClockColumnSpec{{Column: "quiet_ms", Clock: ClockMonotonic, StoredInstantColumn: "last_write_mono"}},
				RevisionInputs: []RevisionInput{
					{Store: "memory", Table: "bgprocess", Contract: ContractTransactional},
				},
			},
			"calendar": {
				Name:           "calendar",
				Watchable:      true,
				Kind:           RelationOccurrence,
				RevisionScope:  ScopeProject,
				Generated:      true,
				CoalesceNewest: true,
				OccurrenceKey:  "seq",
				EpochColumn:    "epoch",
				Columns:        []string{"seq", "epoch", "date", "time", "zone", "is_weekday"},
			},
			"endpoint_readiness": {
				Name:           "endpoint_readiness",
				Watchable:      true,
				Kind:           RelationState,
				RevisionScope:  ScopeSession,
				RequiresTarget: true,
				TargetColumn:   "target",
				Columns:        []string{"target", "protocol", "method", "ready"},
				RevisionInputs: []RevisionInput{{Store: "memory", Table: "endpoint_prober", Contract: ContractObserved}},
			},
			"included_results": {
				Name:           "included_results",
				Watchable:      true,
				Immutable:      true,
				Kind:           RelationState,
				RevisionScope:  ScopeSession,
				Columns:        []string{"result_id", "task_id"},
				Keys:           []KeySpec{{Columns: []string{"result_id"}, Stability: KeyStable, Disclosure: KeyDisclosureRetained}},
				RevisionInputs: []RevisionInput{{Store: "main", Table: "worker_results", Contract: ContractTransactional}},
			},
			"watch_history": {
				Name:               "watch_history",
				Watchable:          false,
				NonWatchableReason: NonWatchableFeedsDelivery,
			},
			"preview_calls": {
				Name:          "preview_calls",
				Watchable:     false,
				PreviewSource: true,
			},
		},
	}
}

func TestParamLiteralParsingAndTypedEquality(t *testing.T) {
	intOne, err := ParseSQLLiteral("1")
	if err != nil || intOne.Type != ParamInteger || intOne.Int64 != 1 {
		t.Fatalf("ParseSQLLiteral(1) = %+v, %v", intOne, err)
	}
	textOne, err := ParseSQLLiteral("'1'")
	if err != nil || textOne.Type != ParamText || textOne.Text != "1" {
		t.Fatalf("ParseSQLLiteral('1') = %+v, %v", textOne, err)
	}
	if intOne.Equal(textOne) {
		t.Fatal("integer 1 must not equal text '1'")
	}
	if _, err := ParseSQLLiteral("unquoted_word"); err == nil {
		t.Fatal("expected unquoted non-literal to be refused")
	}
	blob, err := ParseSQLLiteral("X'00FF'")
	if err != nil || blob.Type != ParamBlob || len(blob.Blob) != 2 || blob.Blob[1] != 0xff {
		t.Fatalf("ParseSQLLiteral(X'00FF') = %+v, %v", blob, err)
	}
	escaped, err := ParseSQLLiteral("'it''s $HOME'")
	if err != nil || escaped.Text != "it's $HOME" {
		t.Fatalf("escaped text = %+v, %v", escaped, err)
	}
	if got := FormatSQLLiteral(escaped); got != "'it''s $HOME'" {
		t.Fatalf("FormatSQLLiteral = %q", got)
	}
}

func TestAnalyzeQuestionKindsAndColumnApplicability(t *testing.T) {
	cat := testCatalog()
	// Missing kind -> kind_required
	_, ref := Analyze(
		AnalyzeRequest{SQL: "SELECT id FROM tasks WHERE state = 'done'", Mode: ModeSatisfied},
		cat,
		AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{{Schema: "main", Relation: "tasks", Column: "id"}, {Schema: "main", Relation: "tasks", Column: "state"}}},
	)
	if ref == nil || ref.Reason != RefusalKindRequired {
		t.Fatalf("got refusal %+v, want kind_required", ref)
	}

	// id = ? resolved to scan + NOT accounted -> column_not_applicable
	_, ref = Analyze(
		AnalyzeRequest{
			SQL:    "SELECT id FROM tasks WHERE id = ? AND NOT accounted",
			Mode:   ModeSatisfied,
			Params: []ParamValue{TextParam("scan-1")},
		},
		cat,
		AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{{Schema: "main", Relation: "tasks", Column: "id"}, {Schema: "main", Relation: "tasks", Column: "accounted"}}},
	)
	if ref == nil || ref.Reason != RefusalColumnNotApplicable {
		t.Fatalf("got refusal %+v, want column_not_applicable", ref)
	}

	// Unknown id -> target_unbound
	_, ref = Analyze(
		AnalyzeRequest{
			SQL:    "SELECT id FROM tasks WHERE id = ? AND state = 'done'",
			Mode:   ModeSatisfied,
			Params: []ParamValue{TextParam("missing-id")},
		},
		cat,
		AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{{Schema: "main", Relation: "tasks", Column: "id"}, {Schema: "main", Relation: "tasks", Column: "state"}}},
	)
	if ref == nil || ref.Reason != RefusalTargetUnbound {
		t.Fatalf("got refusal %+v, want target_unbound", ref)
	}
}

func TestAnalyzeClockAndTemporalRules(t *testing.T) {
	cat := testCatalog()
	// Empty read set + CURRENT_TIMESTAMP -> clock_dependent (not no_change_source)
	_, ref := Analyze(
		AnalyzeRequest{SQL: "SELECT CURRENT_TIMESTAMP", Mode: ModeSatisfied},
		cat,
		AuthorizerFacts{Compiled: true},
	)
	if ref == nil || ref.Reason != RefusalClockDependent {
		t.Fatalf("got %+v, want clock_dependent", ref)
	}

	// datetime('now') -> clock_dependent; datetime(col) -> unprovable; datetime('2026-12-20', '+1 day') -> admitted
	_, ref = Analyze(
		AnalyzeRequest{SQL: "SELECT id FROM scan_findings WHERE datetime('now') > '2026-01-01'", Mode: ModeSatisfied},
		cat,
		AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}}, Functions: []string{"datetime"}},
	)
	if ref == nil || ref.Reason != RefusalClockDependent {
		t.Fatalf("datetime('now') got %+v, want clock_dependent", ref)
	}

	_, ref = Analyze(
		AnalyzeRequest{SQL: "SELECT id FROM scan_findings WHERE datetime(state) > '2026-01-01'", Mode: ModeSatisfied},
		cat,
		AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}, {Schema: "main", Relation: "scan_findings", Column: "state"}}, Functions: []string{"datetime"}},
	)
	if ref == nil || ref.Reason != RefusalUnprovable {
		t.Fatalf("datetime(state) got %+v, want unprovable", ref)
	}

	// OR-nested clock comparison on process_details.quiet_ms is recorded!
	ana, ref := Analyze(
		AnalyzeRequest{
			SQL:    "SELECT id, quiet_ms FROM process_details WHERE id = ? AND (quiet_ms >= 30000 OR ended_at IS NOT NULL)",
			Mode:   ModeSatisfied,
			Params: []ParamValue{TextParam("proc-1")},
		},
		cat,
		AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{
			{Schema: "main", Relation: "process_details", Column: "id"},
			{Schema: "main", Relation: "process_details", Column: "quiet_ms"},
			{Schema: "main", Relation: "process_details", Column: "ended_at"},
		}},
	)
	if ref != nil {
		t.Fatalf("unexpected refusal for quiet_ms OR query: %+v", ref)
	}
	if len(ana.ClockComparisons) != 1 || ana.ClockComparisons[0].Column != "quiet_ms" || ana.ClockComparisons[0].Value.Int64 != 30000 {
		t.Fatalf("ClockComparisons = %+v", ana.ClockComparisons)
	}
}

func TestAnalyzeOccurrenceAugmentationAndShapeRefusals(t *testing.T) {
	cat := testCatalog()
	// Occurrence without seq/epoch in projection -> automatically augmented
	ana, ref := Analyze(
		AnalyzeRequest{
			SQL:  "SELECT kind, task_id FROM events WHERE kind = 'decision_opened'",
			Mode: ModeOccurrence,
		},
		cat,
		AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{
			{Schema: "main", Relation: "events", Column: "kind"},
			{Schema: "main", Relation: "events", Column: "task_id"},
		}},
	)
	if ref != nil {
		t.Fatalf("unexpected refusal: %+v", ref)
	}
	if !ana.OccurrenceKeyAdded {
		t.Fatal("expected OccurrenceKeyAdded=true when seq, epoch omitted")
	}
	if ana.EvaluatedSQL == ana.NormalizedSQL || ana.EvaluatedSQL == "SELECT kind, task_id FROM events WHERE kind = 'decision_opened'" {
		t.Fatalf("EvaluatedSQL was not augmented: %q", ana.EvaluatedSQL)
	}

	// Occurrence with ORDER BY -> occurrence_shape
	_, ref = Analyze(
		AnalyzeRequest{
			SQL:  "SELECT seq, epoch FROM events WHERE kind = 'decision_opened' ORDER BY seq",
			Mode: ModeOccurrence,
		},
		cat,
		AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{{Schema: "main", Relation: "events", Column: "seq"}}},
	)
	if ref == nil || ref.Reason != RefusalOccurrenceShape {
		t.Fatalf("got %+v, want occurrence_shape", ref)
	}
}

func TestAnalyzeChangeKeysSnapshotScopedAndImmutable(t *testing.T) {
	cat := testCatalog()
	// Graph snapshot_scoped column calls.site_id refused
	_, ref := Analyze(
		AnalyzeRequest{
			SQL:  "SELECT site_id, caller FROM calls WHERE callee = 'pkg.Name'",
			Mode: ModeChange,
		},
		cat,
		AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{
			{Schema: "main", Relation: "calls", Column: "site_id"},
			{Schema: "main", Relation: "calls", Column: "caller"},
		}},
	)
	if ref == nil || ref.Reason != RefusalSnapshotScopedID {
		t.Fatalf("got %+v, want snapshot_scoped_id", ref)
	}

	// Value-keyed GROUP BY calls watch admitted
	ana, ref := Analyze(
		AnalyzeRequest{
			SQL:    "SELECT caller, callee FROM calls WHERE callee = ? GROUP BY caller, callee",
			Mode:   ModeChange,
			On:     []Transition{TransitionAdded},
			Keys:   []string{"caller", "callee"},
			Params: []ParamValue{TextParam("pkg.Name")},
		},
		cat,
		AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{
			{Schema: "main", Relation: "calls", Column: "caller"},
			{Schema: "main", Relation: "calls", Column: "callee"},
		}},
	)
	if ref != nil {
		t.Fatalf("unexpected refusal for value-keyed calls watch: %+v", ref)
	}
	if ana.KeyStability != KeyStable {
		t.Fatalf("KeyStability = %q, want stable", ana.KeyStability)
	}

	// updated without --key refused with transition_key
	_, ref = Analyze(
		AnalyzeRequest{
			SQL:  "SELECT id, state FROM scan_findings",
			Mode: ModeChange,
			On:   []Transition{TransitionUpdated},
		},
		cat,
		AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}}},
	)
	if ref == nil || ref.Reason != RefusalTransitionKey {
		t.Fatalf("got %+v, want transition_key", ref)
	}

	// immutable_source alone refused, joined to mutable relation admitted
	_, ref = Analyze(
		AnalyzeRequest{SQL: "SELECT result_id FROM included_results", Mode: ModeSatisfied},
		cat,
		AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{{Schema: "main", Relation: "included_results", Column: "result_id"}}},
	)
	if ref == nil || ref.Reason != RefusalImmutableSource {
		t.Fatalf("got %+v, want immutable_source", ref)
	}

	_, ref = Analyze(
		AnalyzeRequest{SQL: "SELECT i.result_id FROM included_results i JOIN tasks t ON t.id = i.task_id WHERE t.kind = 'worker'", Mode: ModeSatisfied},
		cat,
		AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{
			{Schema: "main", Relation: "included_results", Column: "result_id"},
			{Schema: "main", Relation: "tasks", Column: "id"},
			{Schema: "main", Relation: "tasks", Column: "kind"},
		}},
	)
	if ref != nil {
		t.Fatalf("immutable joined to mutable should be admitted, got %+v", ref)
	}
}

// A saved object keeps its own meaning when it shares a catalog relation's
// name, and a catalog relation is recognized through any alias.
func TestSavedObjectsAndCatalogRelationsShareNames(t *testing.T) {
	catalog := &feedbackCatalog{}
	req := AnalyzeRequest{SQL: "SELECT id FROM messages", Mode: ModeSatisfied, Database: "$db/app.db", Destination: "session_wake"}
	facts := AuthorizerFacts{Compiled: true, Schemas: []string{"main"}, Reads: []AuthorizerRead{{Schema: "main", Relation: "messages", Column: "id"}}}
	facts.Saved = []SavedObject{{Schema: "main", Name: "messages", Database: "app.db"}}
	analysis, refusal := Analyze(req, catalog, facts)
	if refusal != nil {
		t.Fatalf("own table refused: %v", refusal)
	}
	want := RevisionInput{Database: "app.db", Store: UserDataStore, Contract: ContractTransactional}
	if len(analysis.RevisionInputs) != 1 || analysis.RevisionInputs[0] != want {
		t.Fatalf("revision inputs = %+v", analysis.RevisionInputs)
	}

	req.SQL, req.Attached = "SELECT id FROM r.messages", map[string]string{"r": "$db/records.db"}
	facts.Schemas, facts.Reads, facts.Saved = []string{"r"}, []AuthorizerRead{{Schema: "r", Relation: "messages", Column: "id"}}, nil
	if _, refusal = Analyze(req, catalog, facts); refusal == nil || refusal.Reason != RefusalFeedsOwnDelivery {
		t.Fatalf("attached relation that a delivery writes: refusal = %v", refusal)
	}
}

// feedbackCatalog holds one relation, which a wake writes.
type feedbackCatalog struct{ CatalogView }

func (*feedbackCatalog) LookupRelation(_, name string) (RelationSpec, bool) {
	return RelationSpec{Name: name, Watchable: true, Kind: RelationState, RevisionInputs: []RevisionInput{{Database: "host", Store: "main", Table: name, Contract: ContractTransactional}}}, name == "messages"
}

func (*feedbackCatalog) DeliveryEffects(string) []DeliveryEffect {
	return []DeliveryEffect{{Relation: "messages"}}
}
