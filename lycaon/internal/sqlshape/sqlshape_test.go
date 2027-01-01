package sqlshape

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

type stubCatalog struct {
	rels    map[string]RelationSpec
	effects map[string][]DeliveryEffect
}

func (s *stubCatalog) LookupRelation(_, name string) (RelationSpec, bool) {
	spec, ok := s.rels[name]
	return spec, ok
}

func (s *stubCatalog) DeliveryEffects(dest string) []DeliveryEffect {
	return s.effects[dest]
}

func testCatalog() *stubCatalog {
	return &stubCatalog{
		effects: map[string][]DeliveryEffect{
			"session": {{Relation: "messages"}},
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
				SinceOpen:        &SinceOpenSpec{},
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

				Columns:      []string{"ms"},
				ClockColumns: []ClockColumnSpec{{Column: "ms"}},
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

	// a scan + NOT accounted -> column_not_applicable
	_, ref = Analyze(
		AnalyzeRequest{
			SQL:    "SELECT id FROM tasks WHERE id = ? AND kind = 'scan' AND NOT accounted",
			Mode:   ModeSatisfied,
			Params: []ParamValue{TextParam("scan-1")},
		},
		cat,
		AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{{Schema: "main", Relation: "tasks", Column: "id"}, {Schema: "main", Relation: "tasks", Column: "accounted"}}},
	)
	if ref == nil || ref.Reason != RefusalColumnNotApplicable {
		t.Fatalf("got refusal %+v, want column_not_applicable", ref)
	}

	// An id alone defers kind resolution to IDKinds: first pass collects BoundIDs,
	// second pass refuses an unknown id with target_unbound.
	analysis, ref := Analyze(
		AnalyzeRequest{
			SQL:    "SELECT id FROM tasks WHERE id = ? AND state = 'done'",
			Mode:   ModeSatisfied,
			Params: []ParamValue{TextParam("missing-id")},
		},
		cat,
		AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{{Schema: "main", Relation: "tasks", Column: "id"}, {Schema: "main", Relation: "tasks", Column: "state"}}},
	)
	if ref != nil || len(analysis.BoundIDs["tasks"]) != 1 {
		t.Fatalf("pass 1 got refusal %+v, bound %+v, want nil refusal and 1 bound id", ref, analysis.BoundIDs)
	}
	_, ref = Analyze(
		AnalyzeRequest{
			SQL:    "SELECT id FROM tasks WHERE id = ? AND state = 'done'",
			Mode:   ModeSatisfied,
			Params: []ParamValue{TextParam("missing-id")},
		},
		cat,
		AuthorizerFacts{
			Compiled: true,
			Reads:    []AuthorizerRead{{Schema: "main", Relation: "tasks", Column: "id"}, {Schema: "main", Relation: "tasks", Column: "state"}},
			IDKinds:  map[string]string{},
		},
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

// Two joined tables may have a column of the same name.
func TestALimitOverAJoinIsOrderedByTheColumnsThatItShows(t *testing.T) {
	for statement, total := range map[string]bool{
		"SELECT f.id, p.id %s ORDER BY f.id LIMIT 5":              false,
		"SELECT f.id, p.id %s ORDER BY f.id, p.id LIMIT 5":        true,
		"SELECT f.id, p.ended_at %s ORDER BY p.id LIMIT 5":        false,
		"SELECT f.id AS a, p.id AS b %s ORDER BY a, p.id LIMIT 5": true,
	} {
		_, ref := Analyze(
			AnalyzeRequest{SQL: fmt.Sprintf(statement, "FROM scan_findings f JOIN process_details p ON p.ended_at = f.state"), Mode: ModeChange, On: []Transition{TransitionAdded}},
			testCatalog(),
			AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}, {Schema: "main", Relation: "process_details", Column: "id"}}},
		)
		if (ref == nil) != total || ref != nil && ref.Reason != RefusalUnstableOrder {
			t.Errorf("%s gives %+v, want total=%t", statement, ref, total)
		}
	}
}

// The ORDER BY that ends a compound orders all of its rows, not those of the last
// SELECT.
func TestTheLimitOfACompoundNeedsATotalOrder(t *testing.T) {
	for order, total := range map[string]bool{"ORDER BY state": false, "ORDER BY state, id": true, "": false} {
		_, ref := Analyze(
			AnalyzeRequest{SQL: "SELECT id, state FROM scan_findings WHERE severity = 'high' UNION ALL SELECT id, state FROM scan_findings WHERE line_no > 4 " + order + " LIMIT 5", Mode: ModeChange, On: []Transition{TransitionAdded}},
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

// In a join, and in a group, each row must be told apart by columns of its own table.
func TestAResultMayNotDependOnWhichRowIsReadFirst(t *testing.T) {
	const pair = " FROM scan_findings f JOIN process_details p ON p.ended_at = f.state"
	const same = " FROM scan_findings f JOIN process_details p ON p.id = f.id"
	for statement, refused := range map[string]bool{
		"SELECT group_concat(p.ended_at ORDER BY f.id)" + pair:                                                                             true,
		"SELECT group_concat(p.ended_at ORDER BY f.id, p.id)" + pair:                                                                       false,
		"SELECT group_concat(p.ended_at ORDER BY f.id)" + same:                                                                             false,
		"SELECT group_concat(a.state ORDER BY a.id) FROM scan_findings a JOIN scan_findings b ON a.state = b.state":                        true,
		"SELECT first_value(p.ended_at) OVER (ORDER BY f.id)" + pair:                                                                       true,
		"SELECT first_value(p.ended_at) OVER (ORDER BY f.id, p.id)" + pair:                                                                 false,
		"SELECT first_value(p.ended_at) OVER (ORDER BY f.id)" + same + " AND f.severity <> 'low'":                                          false,
		"SELECT first_value(f.state) OVER (ORDER BY f.id) FROM scan_findings f, process_details p":                                         true,
		"SELECT first_value(f.state) OVER (ORDER BY f.id, p.id) FROM scan_findings f, process_details p":                                   false,
		"SELECT count(*) FROM (scan_findings)":                                                                                             false,
		"WITH x AS (SELECT id, severity FROM scan_findings GROUP BY id, severity) SELECT row_number() OVER (ORDER BY id) FROM x":           true,
		"WITH x AS (SELECT id, severity FROM scan_findings GROUP BY id, severity) SELECT row_number() OVER (ORDER BY id, severity) FROM x": false,
		"WITH x AS (SELECT state AS id, id FROM scan_findings) SELECT row_number() OVER (ORDER BY id) FROM x":                              true,
		"SELECT rank() OVER (ORDER BY severity ROWS UNBOUNDED PRECEDING) FROM scan_findings":                                               false,
		"SELECT sum(line_no) OVER (ORDER BY severity) FROM scan_findings":                                                                  false,
		"SELECT sum(line_no) OVER (ORDER BY severity ROWS UNBOUNDED PRECEDING) FROM scan_findings":                                         true,
		"WITH x AS (SELECT state, line_no, count(*) AS n FROM scan_findings GROUP BY state, line_no) SELECT sum(n), sum(line_no) FROM x":   false,
		"WITH x AS (SELECT score FROM scan_findings) SELECT sum(score) FROM x":                                                             true,
		"SELECT row_number() OVER (ORDER BY id * 0) FROM scan_findings":                                                                    true,
		"SELECT row_number() OVER (ORDER BY id COLLATE NOCASE) FROM scan_findings":                                                         true,
		"SELECT row_number() OVER (ORDER BY id DESC NULLS LAST ROWS 2 PRECEDING) FROM scan_findings":                                       false,
		"SELECT row_number() OVER (ORDER BY id), (SELECT 1 FROM process_details) FROM scan_findings":                                       false,
		"SELECT (SELECT 1 FROM scan_findings), row_number() OVER (ORDER BY p.id)" + pair:                                                   true,
		"WITH f AS (SELECT a.id FROM scan_findings a, scan_findings b) SELECT row_number() OVER (ORDER BY f.id) FROM f":                    true,

		"SELECT *, count(*) FROM scan_findings":                                                 true,
		"SELECT *, count(*) FROM scan_findings GROUP BY id":                                     false,
		"SELECT f.*, count(*)" + pair + " GROUP BY p.id":                                        true,
		"SELECT lower(state), count(*) FROM scan_findings":                                      true,
		"SELECT lower(state), count(*) FROM scan_findings GROUP BY state":                       false,
		"SELECT lower(state) AS s, count(*) FROM scan_findings GROUP BY s ORDER BY s":           false,
		"SELECT p.id, count(*)" + pair + " GROUP BY f.id":                                       true,
		"SELECT f.id, f.state, count(*)" + pair + " GROUP BY f.id":                              false,
		"SELECT severity FROM scan_findings GROUP BY state":                                     true,
		"SELECT state, count(*) FROM scan_findings GROUP BY state HAVING severity = 'high'":     true,
		"SELECT state, count(*) AS n FROM scan_findings GROUP BY state HAVING n > 2 ORDER BY n": false,
		"SELECT state, count(*) FROM scan_findings GROUP BY state ORDER BY severity":            true,
		"SELECT *, max(id) FROM scan_findings GROUP BY state":                                   false,
		"SELECT *, max(line_no) FROM scan_findings GROUP BY state":                              true,
		"SELECT *, max(id), min(line_no) FROM scan_findings":                                    true,
		"SELECT f.state, max(p.id)" + pair:                                                      true,

		// Statements outside the strict grammar follow the same rules.
		"WITH f AS (SELECT * FROM scan_findings) SELECT *, count(*) FROM f":                                                                                        true,
		"WITH f AS (SELECT * FROM scan_findings) SELECT id, state, count(*) FROM f GROUP BY id":                                                                    false,
		"WITH f AS (SELECT id AS found, state FROM scan_findings) SELECT found, state, count(*) FROM f GROUP BY found":                                             false,
		"WITH f AS (SELECT state AS id, severity FROM scan_findings) SELECT id, severity, count(*) FROM f GROUP BY id":                                             true,
		"WITH f(a, b) AS (SELECT id, state FROM scan_findings) SELECT a, count(*) FROM f GROUP BY a":                                                               false,
		"WITH f(a, b) AS (SELECT id, state FROM scan_findings) SELECT b, count(*) FROM f GROUP BY a":                                                               true,
		"WITH f AS (SELECT state, severity, count(*) AS n FROM scan_findings GROUP BY state) SELECT state FROM f":                                                  true,
		"WITH f AS (SELECT state, count(*) AS n FROM scan_findings GROUP BY state) SELECT state, n, sum(1) FROM f GROUP BY state":                                  false,
		"WITH f AS (SELECT state, count(*) AS n FROM scan_findings GROUP BY state) SELECT * FROM f WHERE n > 3":                                                    false,
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 9) SELECT i, count(id) FROM n LEFT JOIN scan_findings ON line_no = i GROUP BY i": false,
		"SELECT state, count(*) FROM scan_findings GROUP BY 1":                                                                                                     false,
		"SELECT severity, count(*) FROM scan_findings GROUP BY 2 - 1":                                                                                              true,
		"SELECT state, severity, count(*) FROM scan_findings GROUP BY 1":                                                                                           true,
		"SELECT substr(state, 1, 2) || '-', count(*) FROM scan_findings GROUP BY substr(state, 1, 2) ORDER BY 2":                                                   false,
		"SELECT substr(state, 1, 3), count(*) FROM scan_findings GROUP BY substr(state, 1, 2)":                                                                     true,
		"SELECT state, count(*) FROM scan_findings GROUP BY state COLLATE NOCASE":                                                                                  true,
		"SELECT state, count(*), sum(count(*)) OVER () FROM scan_findings GROUP BY state":                                                                          false,
		"SELECT state, count(*), rank() OVER (ORDER BY severity) FROM scan_findings GROUP BY state":                                                                true,
		"SELECT state, count(*), rank() OVER w FROM scan_findings GROUP BY state WINDOW w AS (ORDER BY severity)":                                                  true,
		"SELECT state, count(*), rank() OVER (ORDER BY count(*) DESC) FROM scan_findings GROUP BY state":                                                           false,
		"SELECT id, state, count(*) OVER (PARTITION BY state) FROM scan_findings":                                                                                  false,
		"SELECT row_number() OVER w FROM scan_findings WINDOW w AS (ORDER BY id)":                                                                                  false,
		"SELECT sum(CASE WHEN state = 'open' THEN 1 ELSE 0 END) FROM scan_findings":                                                                                true,
		"SELECT count(CASE WHEN state = 'open' THEN 1 END), count(*) FILTER (WHERE severity IN ('high')) FROM scan_findings":                                       false,
		"SELECT CASE WHEN state IS NOT NULL THEN count(*) END FROM scan_findings":                                                                                  true,
		"SELECT CASE state WHEN 'open' THEN 'o' ELSE CAST(count(*) AS text) END FROM scan_findings GROUP BY state":                                                 false,
		"SELECT s, count(*) FROM (SELECT state AS s, severity FROM scan_findings) GROUP BY s":                                                                      false,
		"SELECT x.s, x.severity, count(*) FROM (SELECT state AS s, severity FROM scan_findings) AS x GROUP BY s":                                                   true,
		"SELECT count(*), (SELECT max(n) FROM (SELECT count(*) AS n FROM process_details GROUP BY ended_at)) FROM scan_findings":                                   false,
		"SELECT count(*), (SELECT p.id FROM process_details p WHERE p.ended_at = f.state) FROM scan_findings f":                                                    true,
		"SELECT f.id, f.state, count(*) FROM scan_findings f, process_details p WHERE p.ended_at = f.state GROUP BY f.id":                                          false,
		"SELECT id, count(*) FROM scan_findings JOIN process_details USING (id) GROUP BY id":                                                                       false,
		"SELECT state, count(*) FROM scan_findings WHERE id IN (SELECT id FROM process_details) AND line_no BETWEEN 1 AND 9 GROUP BY state":                        false,
		"SELECT state FROM scan_findings WHERE line_no = (SELECT max(line_no) FROM scan_findings)":                                                                 false,
		"SELECT state, max(id), (SELECT max(id) FROM process_details) FROM scan_findings":                                                                          false,
		"SELECT state, count(*), (SELECT max(id) FROM process_details) FROM scan_findings":                                                                         true,
		"SELECT max(state) FROM scan_findings UNION SELECT CASE WHEN 1 THEN severity END FROM scan_findings GROUP BY state":                                        true,

		// A query used as one value takes it from the first row.
		"SELECT (SELECT state FROM scan_findings)":                                                                               true,
		"SELECT (SELECT state FROM scan_findings WHERE severity = 'high')":                                                       true,
		"SELECT (SELECT state FROM scan_findings WHERE id = 'a' OR id = 'b')":                                                    true,
		"SELECT (SELECT state FROM scan_findings WHERE id = lower(severity))":                                                    true,
		"SELECT (SELECT count(*) FROM scan_findings GROUP BY state)":                                                             true,
		"SELECT (SELECT f.state FROM scan_findings f JOIN process_details p ON p.ended_at = f.state WHERE f.id = 'a')":           true,
		"SELECT p.id FROM process_details p WHERE p.ended_at > (SELECT state FROM scan_findings UNION SELECT 'a')":               true,
		"SELECT p.id FROM process_details p WHERE p.ended_at IN ((SELECT state FROM scan_findings))":                             true,
		"SELECT p.id FROM process_details p WHERE p.ended_at IN (SELECT state FROM scan_findings)":                               false,
		"SELECT p.id FROM process_details p WHERE NOT EXISTS (SELECT state FROM scan_findings) OR p.ended_at || '' = 'a'":        false,
		"SELECT (SELECT state FROM scan_findings WHERE id = 'a' AND severity <> 'low')":                                          false,
		"SELECT p.id, (SELECT f.state FROM scan_findings f WHERE f.id = p.id) FROM process_details p":                            false,
		"SELECT (SELECT p.ended_at FROM scan_findings f JOIN process_details p ON p.id = f.id WHERE f.id = 'a')":                 false,
		"SELECT p.id, (SELECT count(*) FROM scan_findings f WHERE f.state = p.ended_at GROUP BY f.state) FROM process_details p": false,
		"SELECT (SELECT state FROM scan_findings ORDER BY id)":                                                                   false,
		"SELECT (SELECT state FROM scan_findings ORDER BY severity)":                                                             true,
		"SELECT (SELECT state FROM scan_findings LIMIT 1)":                                                                       true,
		"SELECT (SELECT state FROM scan_findings LIMIT 5)":                                                                       true,
		"SELECT (SELECT state FROM scan_findings ORDER BY severity LIMIT 1)":                                                     true,
		"SELECT (SELECT state FROM (SELECT state FROM scan_findings LIMIT 1))":                                                   true,
		"SELECT (SELECT state FROM scan_findings GROUP BY state ORDER BY count(*) LIMIT 1)":                                      true,
		"SELECT (SELECT lower(state) FROM scan_findings ORDER BY state LIMIT 1)":                                                 true,
		"SELECT (SELECT state FROM scan_findings ORDER BY line_no, id LIMIT 1 OFFSET 2)":                                         false,
		"SELECT (SELECT state FROM scan_findings ORDER BY state DESC LIMIT 1)":                                                   false,
		"SELECT (SELECT lower(severity) FROM (SELECT severity, state AS id FROM scan_findings ORDER BY id LIMIT 1))":             true,
		"SELECT (SELECT lower(state) AS s FROM scan_findings ORDER BY s LIMIT 1)":                                                false,
		"SELECT (SELECT lower(state) FROM scan_findings ORDER BY 1 LIMIT 1)":                                                     false,
		"SELECT (SELECT count(*) FROM scan_findings GROUP BY state ORDER BY state LIMIT 1)":                                      false,
		"SELECT (SELECT state FROM (SELECT state FROM scan_findings ORDER BY id LIMIT 1))":                                       false,
		"SELECT (SELECT max(id) FROM scan_findings LIMIT 1)":                                                                     false,
		"SELECT (SELECT state FROM scan_findings WHERE state = 'open')":                                                          false,
		"WITH c AS (SELECT count(*) AS n FROM scan_findings) SELECT id FROM scan_findings WHERE line_no > (SELECT n FROM c)":     false,
		"SELECT id, max(line_no, 3) FROM scan_findings":                                                                          false,
		"SELECT count(*) FROM scan_findings f HAVING EXISTS (SELECT 1 FROM process_details p WHERE p.id = 'a')":                  false,
		"SELECT count(*) FROM scan_findings f HAVING EXISTS (SELECT 1 FROM process_details p WHERE p.id = f.id)":                 true,
	} {
		facts := AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}}}
		if strings.Contains(statement, "process_details") {
			facts.Reads = append(facts.Reads, AuthorizerRead{Schema: "main", Relation: "process_details", Column: "id"})
		}
		_, ref := Analyze(AnalyzeRequest{SQL: statement, Mode: ModeSatisfied}, testCatalog(), facts)
		if (ref != nil) != refused || ref != nil && ref.Reason != RefusalOrderSensitive && ref.Reason != RefusalSubqueryRows {
			t.Errorf("%s gives %+v, want refused=%t", statement, ref, refused)
		}
	}
}

// The refusal says what stands in the way.
func TestAStatementOutsideTheStrictGrammarIsRefusedForItsOwnReason(t *testing.T) {
	const with = "WITH f AS (SELECT * FROM scan_findings) "
	for statement, want := range map[string]Refusal{
		with + "SELECT id, random() FROM f":                                            {Reason: RefusalNondeterministic, Function: "random"},
		with + "SELECT id FROM f ORDER BY changes()":                                   {Reason: RefusalNondeterministic, Function: "changes"},
		with + "SELECT id FROM f WHERE state > date('now')":                            {Reason: RefusalClockDependent, Function: "date"},
		with + "SELECT id FROM f WHERE id IN (SELECT id FROM f LIMIT date('now') > 1)": {Reason: RefusalClockDependent, Function: "date"},
		"SELECT rank() OVER (ORDER BY state > date('now')) FROM scan_findings":         {Reason: RefusalClockDependent, Function: "date"},
		"SELECT *, count(*) FROM scan_findings GROUP BY 1":                             {Reason: RefusalOrderSensitive, Relation: "scan_findings", Column: "id"},
		"SELECT (SELECT state FROM scan_findings)":                                     {Reason: RefusalSubqueryRows, Column: "state"},
		"SELECT count(*) FROM (scan_findings f JOIN scan_findings g ON g.id = f.id)":   {Reason: RefusalUnreadRows},
	} {
		_, ref := Analyze(AnalyzeRequest{SQL: statement, Mode: ModeSatisfied}, testCatalog(),
			AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}}})
		if ref == nil || !reflect.DeepEqual(*ref, want) {
			t.Errorf("%s gives %+v, want %+v", statement, ref, want)
		}
	}
}

// A row found among some of the records is told only when the rest cannot take it
// away again.
func TestRowsHoldOnlyWhenMoreRecordsCannotTakeThemAway(t *testing.T) {
	const found, exists = "SELECT id FROM scan_findings", "EXISTS (SELECT 1 FROM scan_runs WHERE status = 'failed')"
	for statement, holds := range map[string]bool{
		found: true,
		found + " WHERE state = 'open' AND severity IN ('high', 'low')": true,
		found + " LIMIT 1":                                                          true,
		found + " ORDER BY id":                                                      true,
		"SELECT DISTINCT state FROM scan_findings":                                  true,
		found + " WHERE " + exists:                                                  true,
		found + " WHERE state = 'open' OR " + exists:                                true,
		found + " UNION SELECT run_id FROM scan_runs":                               true,
		found + " INTERSECT SELECT run_id FROM scan_runs":                           true,
		"SELECT f.id FROM scan_findings f JOIN scan_runs r ON r.run_id = f.id":      true,
		"SELECT f.id FROM scan_findings f LEFT JOIN scan_runs r ON r.run_id = f.id": false,
		found + " EXCEPT SELECT run_id FROM scan_runs":                              false,
		found + " WHERE NOT " + exists:                                              false,
		found + " WHERE (" + exists + ") = 0":                                       false,
		found + " ORDER BY id LIMIT 1":                                              false,
		found + " LIMIT 1 OFFSET 1":                                                 false,
		found + " LIMIT NOT " + exists:                                              false,
		"SELECT count(*) FROM scan_findings":                                        false,
		"SELECT state FROM scan_findings GROUP BY state":                            false,
		"SELECT 1 FROM scan_findings HAVING count(*) < 3":                           false,
		found + " UNION ALL SELECT max(id) FROM scan_findings":                      false,
	} {
		tokens, err := Lex(statement)
		if err != nil {
			t.Errorf("%s: %v", statement, err)
			continue
		}
		ast, err := ParseStrict(tokens)
		if got := err == nil && rowsHold(ast); got != holds {
			t.Errorf("%s: rows hold = %t (%v), want %t", statement, got, err, holds)
		}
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

func TestChangeKeyIdentifiesEveryTableOccurrence(t *testing.T) {
	for _, tc := range []struct {
		statement string
		reason    RefusalReason
	}{
		{"SELECT a.id FROM scan_findings a JOIN scan_findings b ON a.state = b.state", RefusalTransitionKey},
		{"SELECT a.id FROM scan_findings a JOIN scan_findings b ON a.id = b.id", ""},
		{"SELECT b.id FROM scan_findings a LEFT JOIN scan_findings b ON a.id = b.id", RefusalTransitionKey},
		{"SELECT *, a.id FROM scan_findings a LEFT JOIN scan_findings b ON a.id = b.id", RefusalTransitionKey},
		{"SELECT state AS id, id FROM scan_findings", RefusalTransitionKey},
		{"SELECT a.id FROM scan_findings a LEFT JOIN scan_findings b ON a.id = b.id", ""},
		{"SELECT c.id FROM scan_findings a JOIN scan_findings b ON a.id = b.id JOIN scan_findings c ON c.id = b.id", ""},
		{"SELECT a.id FROM scan_findings a JOIN scan_findings b ON a.state = b.state GROUP BY b.id", RefusalOrderSensitive},
		{"SELECT a.id FROM scan_findings a JOIN scan_findings b ON a.state = b.state GROUP BY a.id", ""},
	} {
		req := AnalyzeRequest{SQL: tc.statement, Mode: ModeChange, Keys: []string{"id"}, On: []Transition{TransitionUpdated}}
		_, refusal := Analyze(req, testCatalog(), AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{
			{Schema: "main", Relation: "scan_findings", Column: "id"},
			{Schema: "main", Relation: "scan_findings", Column: "state"},
		}})
		if refusal == nil && tc.reason != "" || refusal != nil && refusal.Reason != tc.reason {
			t.Errorf("%s: refused with %v, want %q", tc.statement, refusal, tc.reason)
		}
	}
}

// Nothing wakes a watch for the time in these places, so it may not depend on it.
func TestAWatchThatDependsOnTheTimeIsRefusedWhereverItReadsIt(t *testing.T) {
	joined := "SELECT f.id FROM scan_findings f JOIN process_details p ON %s"
	for name, c := range map[string]struct {
		sql    string
		reason RefusalReason
	}{
		"a time function in a join":            {fmt.Sprintf(joined, "p.id = f.id AND datetime('now') > f.state"), RefusalClockDependent},
		"a clock column in a join":             {fmt.Sprintf(joined, "p.quiet_ms = f.line_no"), RefusalTimeShape},
		"a snapshot column in a join":          {"SELECT f.id FROM scan_findings f JOIN calls c ON c.site_id = f.id", RefusalSnapshotScopedID},
		"a time function in the order":         {"SELECT id FROM scan_findings ORDER BY state > datetime('now')", RefusalClockDependent},
		"a clock column in the order":          {"SELECT id FROM process_details ORDER BY quiet_ms / 1000", RefusalTimeShape},
		"a snapshot column in the order":       {"SELECT path FROM calls ORDER BY site_id", RefusalSnapshotScopedID},
		"a time function in a nested order":    {"SELECT id FROM scan_findings WHERE EXISTS (SELECT 1 FROM calls ORDER BY datetime('now'))", RefusalClockDependent},
		"a time function in the limit":         {"SELECT id FROM scan_findings LIMIT unixepoch('now') > 0", RefusalClockDependent},
		"a time function in the offset":        {"SELECT id FROM scan_findings LIMIT 5 OFFSET unixepoch('now') > 0", RefusalClockDependent},
		"a time function in a nested limit":    {"SELECT id FROM scan_findings WHERE EXISTS (SELECT 1 FROM calls LIMIT unixepoch('now') > 0)", RefusalClockDependent},
		"a time function in a union's limit":   {"SELECT id FROM scan_findings UNION SELECT path FROM calls LIMIT unixepoch('now') > 0", RefusalClockDependent},
		"a negated text beside a clock column": {"SELECT id FROM process_details WHERE quiet_ms < -'5000'", RefusalTimeShape},
		"a join and an order without the time": {fmt.Sprintf(joined, "p.id = f.id") + " ORDER BY f.state", ""},
	} {
		facts := AuthorizerFacts{Compiled: true}
		for relation, columns := range map[string][]string{
			"scan_findings": {"id", "state", "line_no"}, "process_details": {"id", "quiet_ms"}, "calls": {"site_id", "path"},
		} {
			if strings.Contains(c.sql, relation) {
				for _, column := range columns {
					facts.Reads = append(facts.Reads, AuthorizerRead{Schema: "main", Relation: relation, Column: column})
				}
			}
		}
		_, ref := Analyze(AnalyzeRequest{SQL: c.sql, Mode: ModeSatisfied}, testCatalog(), facts)
		var got RefusalReason
		if ref != nil {
			got = ref.Reason
		}
		if got != c.reason {
			t.Errorf("%s: refused for %q (%+v), want %q", name, got, ref, c.reason)
		}
	}
}

// A column without a name cannot be found in the order, so rows may still tie.
func TestAnOrderOverAnUnnamedColumnIsNotTotal(t *testing.T) {
	for columns, total := range map[string]bool{"state, line_no + 1": false, "state, line_no": false, "state": true} {
		_, ref := Analyze(
			AnalyzeRequest{SQL: "SELECT " + columns + " FROM scan_findings ORDER BY state LIMIT 5", Mode: ModeChange, On: []Transition{TransitionAdded}},
			testCatalog(),
			AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "state"}, {Schema: "main", Relation: "scan_findings", Column: "line_no"}}},
		)
		if (ref == nil) != total || ref != nil && ref.Reason != RefusalUnstableOrder {
			t.Errorf("%q gives %+v, want total=%t", columns, ref, total)
		}
	}
}

func TestACalendarNamesItsTimesAsText(t *testing.T) {
	for times, admitted := range map[string]bool{"'09:00', '10:30'": true, "'09:00', 540, 541, 542, 543, 544, 545, 546, 547, 548": false} {
		_, ref := Analyze(
			AnalyzeRequest{SQL: "SELECT seq, epoch FROM calendar WHERE time IN (" + times + ")", Mode: ModeOccurrence},
			testCatalog(),
			AuthorizerFacts{Compiled: true, Reads: []AuthorizerRead{{Schema: "main", Relation: "calendar", Column: "seq"}, {Schema: "main", Relation: "calendar", Column: "time"}}},
		)
		if (ref == nil) != admitted || ref != nil && ref.Reason != RefusalTimeShape {
			t.Errorf("times %s give %+v, want admitted=%t", times, ref, admitted)
		}
	}
}

// Placeholders have the numbers that SQLite gives them.
func TestPlaceholdersAreNumberedAsInSQLite(t *testing.T) {
	for statement, want := range map[string][]int{
		"SELECT ?, ?": {1, 2}, "SELECT ?2, ?": {2, 3}, "SELECT ?1, ?, ?1, ?": {1, 2, 1, 3},
	} {
		tokens, err := Lex(statement)
		testutil.FailErr(t, statement, err)
		var got []int
		for _, tok := range tokens {
			if tok.Kind == TokParam {
				got = append(got, tok.Param)
			}
		}
		if !slices.Equal(got, want) || CountParamPlaceholders(tokens) != slices.Max(want) {
			t.Errorf("%s: numbers %v for %d values, want %v", statement, got, CountParamPlaceholders(tokens), want)
		}
	}
	for _, statement := range []string{"SELECT ?0", "SELECT ?99999999999999999999"} {
		if _, err := Lex(statement); err == nil {
			t.Errorf("%s was read", statement)
		}
	}
}
