package sqlshape

import (
	"testing"
)

type stubCatalog struct {
	rels      map[string]RelationSpec
	permitted map[string]bool
	effects   map[string][]DeliveryEffect
}

func (s *stubCatalog) LookupRelation(_, name string) (RelationSpec, bool) {
	spec, ok := s.rels[name]
	return spec, ok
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

func testCatalog() *stubCatalog {
	return &stubCatalog{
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
				Name:             "events",
				Watchable:        true,
				Kind:             RelationOccurrence,
				RevisionScope:    ScopeSession,
				OccurrenceKey:    "seq",
				EpochColumn:      "epoch",
				SinceOpen:        &SinceOpenSpec{EventKind: "decision_opened", StateKey: "requirement_id", StateRelation: "requirements", OpenState: "open"},
				QuestionRelation: true,
				Columns:          []string{"seq", "epoch", "kind", "task_id", "requirement_id"},
				RevisionInputs:   []RevisionInput{{Store: "main", Table: "event_log", Contract: ContractTransactional}},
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
				Name:          "elapsed",
				Watchable:     true,
				Kind:          RelationState,
				RevisionScope: ScopeSession,
				Columns:       []string{"ms"},
				ClockColumns:  []ClockColumnSpec{{Column: "ms"}},
			},
			"process_details": {
				Name:          "process_details",
				Watchable:     true,
				Kind:          RelationState,
				RevisionScope: ScopeSession,
				Columns:       []string{"id", "quiet_ms", "ended_at"},
				Keys:          []KeySpec{{Columns: []string{"id"}, Stability: KeyStable, Disclosure: KeyDisclosureRetained}},
				ClockColumns:  []ClockColumnSpec{{Column: "quiet_ms"}},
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
		AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{{Schema: "main", Relation: "tasks", Column: "id"}, {Schema: "main", Relation: "tasks", Column: "accounted"}}, IDKinds: map[string]string{IDKey("tasks", TextParam("scan-1")): "scan"}},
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
		AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{{Schema: "main", Relation: "tasks", Column: "id"}, {Schema: "main", Relation: "tasks", Column: "state"}}, IDKinds: map[string]string{}},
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

	// A key that the result does not show under its own name cannot tell its rows
	// apart.
	for _, statement := range []string{"SELECT state FROM scan_findings", "SELECT id AS finding, state FROM scan_findings", "SELECT state AS id FROM scan_findings"} {
		_, ref = Analyze(
			AnalyzeRequest{SQL: statement, Mode: ModeChange, On: []Transition{TransitionAdded}, Keys: []string{"id"}},
			cat,
			AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}, {Schema: "main", Relation: "scan_findings", Column: "state"}}},
		)
		if ref == nil || ref.Reason != RefusalTransitionKey {
			t.Fatalf("%s with the key id gives %+v", statement, ref)
		}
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

// A calendar watch says at which times of day it is due and in which zone, so
// its next instant can always be found.
func TestCalendarWatchesNameTheirTimes(t *testing.T) {
	for statement, want := range map[string]RefusalReason{
		"SELECT date FROM calendar WHERE time = '09:00'":                                        "",
		"SELECT date FROM calendar WHERE time IN ('09:00', '17:00') AND zone = 'Europe/Berlin'": "",
		"SELECT date FROM calendar WHERE is_weekday = 1":                                        RefusalTimeShape,
		"SELECT date FROM calendar WHERE time = '09:00' OR is_weekday = 1":                      RefusalTimeShape,
		"SELECT date FROM calendar WHERE time IN ('1','2','3','4','5','6','7','8','9')":         RefusalTimeShape,
		"SELECT date FROM calendar WHERE time = '09:00' AND zone = 'Nowhere/Land'":              RefusalTimeShape,
		"SELECT date FROM calendar WHERE time = '09:00' AND zone IN ('UTC', 'Europe/Berlin')":   RefusalTimeShape,
	} {
		for _, mode := range []Mode{ModeOccurrence, ModeSatisfied, ModeChange} {
			analysis, refusal := Analyze(AnalyzeRequest{SQL: statement, Mode: mode}, testCatalog(),
				AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{{Schema: "main", Relation: "calendar", Column: "time"}}})
			expected := want
			if mode != ModeOccurrence {
				expected = RefusalTimeShape
			}
			var got RefusalReason
			if refusal != nil {
				got = refusal.Reason
			} else if analysis.Generated != "calendar" {
				t.Errorf("%s: generated relation %q", statement, analysis.Generated)
			}
			if got != expected {
				t.Errorf("%s in %s mode: refusal %q, want %q", statement, mode, got, expected)
			}
		}
	}
}

// Rows that compare equal in the order may swap at the cut, and a watch would
// tell of a change that did not happen.
func TestALimitOverFullSQLNeedsATotalOrder(t *testing.T) {
	for order, total := range map[string]bool{
		"ORDER BY state":                   false,
		"ORDER BY state, id":               true,
		"ORDER BY 2 DESC NULLS LAST, 1":    true,
		"ORDER BY STATE, found.id":         true,
		"ORDER BY state COLLATE NOCASE, 1": false,
		"ORDER BY state || '', id":         false,
		"":                                 false,
	} {
		_, ref := Analyze(
			AnalyzeRequest{SQL: "WITH found AS (SELECT id, state FROM scan_findings) SELECT found.id, state FROM found " + order + " LIMIT 5", Mode: ModeChange, On: []Transition{TransitionAdded}},
			testCatalog(),
			AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}, {Schema: "main", Relation: "scan_findings", Column: "state"}}},
		)
		if (ref == nil) != total || ref != nil && ref.Reason != RefusalUnstableOrder {
			t.Errorf("%q gives %+v, want total=%t", order, ref, total)
		}
	}
}

// A call that depends on the order of rows gives another answer when SQLite reads
// them in another order, and a watch would tell of a change that did not happen.
func TestFullSQLRefusesResultsThatDependOnTheRowOrder(t *testing.T) {
	for call, refused := range map[string]bool{
		"rank() OVER (ORDER BY severity)":                                            false,
		"row_number() OVER (ORDER BY severity)":                                      true,
		"row_number() OVER (PARTITION BY state ORDER BY severity, f.id DESC)":        false,
		"lag(state) OVER w":                                                          true,
		"count(*) OVER (ORDER BY severity)":                                          false,
		"count(*) OVER (ORDER BY severity ROWS UNBOUNDED PRECEDING)":                 true,
		"count(*) FILTER (WHERE state = 'open') OVER (ORDER BY id ROWS 2 PRECEDING)": false,
		"(SELECT group_concat(state) FROM scan_findings)":                            true,
		"(SELECT group_concat(state ORDER BY severity) FROM scan_findings)":          true,
		"(SELECT group_concat(state, ',' ORDER BY severity, id) FROM scan_findings)": false,
		"(SELECT sum(score) FROM scan_findings)":                                     true,
		"(SELECT sum(1) FROM scan_findings)":                                         false,
		"(SELECT sum(count(*)) OVER () FROM scan_findings)":                          false,
		"(SELECT count(*) + max(line_no) FROM scan_findings)":                        false,
	} {
		_, ref := Analyze(
			AnalyzeRequest{SQL: "WITH f AS (SELECT * FROM scan_findings) SELECT " + call + " FROM f WINDOW w AS (ORDER BY severity)", Mode: ModeSatisfied},
			testCatalog(),
			AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}}},
		)
		if (ref != nil) != refused || ref != nil && ref.Reason != RefusalOrderSensitive {
			t.Errorf("%s gives %+v, want refused=%t", call, ref, refused)
		}
	}
}
