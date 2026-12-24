package queryengine

import (
	"context"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/sqlshape"
)

type manualClock struct {
	mu   sync.Mutex
	now  time.Time
	mono time.Duration
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualClock) Mono() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mono
}

func (c *manualClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d).UTC()
	c.mono += d
	c.mu.Unlock()
}

func (c *manualClock) AdvanceWallOnly(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d).UTC()
	c.mu.Unlock()
}

type staticKeyProvider struct{ key []byte }

func (k staticKeyProvider) HostWatchKey(context.Context) ([]byte, error) { return k.key, nil }

type mockCatalog struct {
	rels map[string]sqlshape.RelationSpec
}

func (m *mockCatalog) LookupRelation(_, name string) (sqlshape.RelationSpec, bool) {
	r, ok := m.rels[name]
	return r, ok
}
func (m *mockCatalog) CheckTarget(_ string, _ sqlshape.ParamValue) sqlshape.TargetCheckResult {
	return sqlshape.TargetCheckResult{Permitted: true}
}
func (m *mockCatalog) DeliveryEffects(_ string) []sqlshape.DeliveryEffect { return nil }

type mockEvaluator struct {
	mu         sync.Mutex
	authFn     func(route RouteContext, req sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts
	wmFn       func(ctx context.Context, route RouteContext, analysis *sqlshape.Analysis) (PositionVector, OccurrenceWatermark, error)
	evalFn     func(route RouteContext, sub *Subscription) (EvalSnapshot, error)
	validateOK bool
	wm         PositionVector
	occWM      OccurrenceWatermark
}

func (m *mockEvaluator) Authorize(_ context.Context, route RouteContext, req sqlshape.AnalyzeRequest) (sqlshape.AuthorizerFacts, error) {
	return m.authFn(route, req), nil
}

// mockWatermark reads the evaluator's watermark function for one registration.
type mockWatermark struct {
	eval     *mockEvaluator
	route    RouteContext
	analysis *sqlshape.Analysis
}

func (m *mockEvaluator) OpenWatermark(_ context.Context, route RouteContext, _ sqlshape.AnalyzeRequest, analysis *sqlshape.Analysis) (WatermarkSource, error) {
	return mockWatermark{eval: m, route: route, analysis: analysis}, nil
}

func (mockWatermark) Close() error { return nil }

func (w mockWatermark) Read(ctx context.Context) (PositionVector, OccurrenceWatermark, error) {
	m := w.eval
	if m.wmFn != nil {
		return m.wmFn(ctx, w.route, w.analysis)
	}
	if m.wm.Entries == nil {
		return NewPositionVector(), m.occWM, nil
	}
	return m.wm.Clone(), m.occWM, nil
}
func (m *mockEvaluator) Evaluate(_ context.Context, route RouteContext, sub *Subscription) (EvalSnapshot, error) {
	return m.evalFn(route, sub)
}
func (m *mockEvaluator) ValidateBasis(_ context.Context, _ RouteContext, _ EvalSnapshot) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.validateOK, nil
}
func baseCatalog() *mockCatalog {
	return &mockCatalog{
		rels: map[string]sqlshape.RelationSpec{
			"scan_findings": {
				Name:           "scan_findings",
				Watchable:      true,
				Kind:           sqlshape.RelationState,
				RevisionScope:  sqlshape.ScopeProject,
				Columns:        []string{"id", "severity"},
				Keys:           []sqlshape.KeySpec{{Columns: []string{"id"}, Stability: sqlshape.KeyStable, Disclosure: sqlshape.KeyDisclosureRetained}},
				RevisionInputs: []sqlshape.RevisionInput{{Store: "main", Table: "scan_findings", Contract: sqlshape.ContractTransactional}},
			},
			"events": {
				Name:             "events",
				Watchable:        true,
				Kind:             sqlshape.RelationOccurrence,
				RevisionScope:    sqlshape.ScopeSession,
				OccurrenceKey:    "seq",
				EpochColumn:      "epoch",
				QuestionRelation: true,
				Columns:          []string{"seq", "epoch", "kind", "task_id"},
				RevisionInputs:   []sqlshape.RevisionInput{{Store: "main", Table: "event_log", Contract: sqlshape.ContractTransactional}},
				Kinds: map[string]sqlshape.KindSpec{
					"decision_opened": {Kind: "decision_opened", RevisionInputs: []sqlshape.RevisionInput{{Store: "main", Table: "event_log", Contract: sqlshape.ContractTransactional}}},
				},
			},
			"process_details": {
				Name:           "process_details",
				Watchable:      true,
				Kind:           sqlshape.RelationState,
				RevisionScope:  sqlshape.ScopeSession,
				Columns:        []string{"id", "quiet_ms", "ended_at"},
				ClockColumns:   []sqlshape.ClockColumnSpec{{Column: "quiet_ms"}},
				RevisionInputs: []sqlshape.RevisionInput{{Store: "memory", Table: "bgprocess", Contract: sqlshape.ContractTransactional}},
			},
		},
	}
}

func TestDigestCanonicalFramingAndOrderIndependence(t *testing.T) {
	key, err := DeriveWatchHMACKey([]byte("host-secret-root-key"), "watch-1")
	if err != nil {
		t.Fatalf("DeriveWatchHMACKey: %v", err)
	}
	// -0.0 and +0.0 must hash identically
	negZero := -0.0
	h1 := RowHash(key, []sqlshape.ParamValue{sqlshape.RealParam(negZero)})
	h2 := RowHash(key, []sqlshape.ParamValue{sqlshape.RealParam(0.0)})
	if h1 != h2 {
		t.Fatal("-0.0 and +0.0 produced different row hashes")
	}
	// Order independence of ResultDigest
	rA := Row{Values: []sqlshape.ParamValue{sqlshape.TextParam("A")}}
	rB := Row{Values: []sqlshape.ParamValue{sqlshape.TextParam("B")}}
	d1 := ResultDigest([]string{"x"}, BuildRowMultiset(key, []Row{rA, rB}))
	d2 := ResultDigest([]string{"x"}, BuildRowMultiset(key, []Row{rB, rA}))
	if d1 != d2 {
		t.Fatal("ResultDigest depended on row traversal order")
	}
}

func TestChangeModeBaselineAdvancesEvenWithoutFiring(t *testing.T) {
	clk := &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	var deliveries []DeliveryEnvelope
	currentRows := []Row{
		{Values: []sqlshape.ParamValue{sqlshape.TextParam("A"), sqlshape.TextParam("high")}},
		{Values: []sqlshape.ParamValue{sqlshape.TextParam("B"), sqlshape.TextParam("high")}},
	}
	rev := int64(1)
	eval := &mockEvaluator{
		validateOK: true,
		authFn: func(_ RouteContext, _ sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
			return sqlshape.AuthorizerFacts{Compiled: true, Reads: []sqlshape.AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}, {Schema: "main", Relation: "scan_findings", Column: "severity"}}}
		},
		evalFn: func(_ RouteContext, _ *Subscription) (EvalSnapshot, error) {
			pos := NewPositionVector()
			pos.Entries[StoreKey{Store: "main", Table: "scan_findings"}] = rev
			return EvalSnapshot{Columns: []string{"id", "severity"}, Rows: currentRows, Complete: true, Position: pos, WallClock: clk.Now()}, nil
		},
	}

	eng := NewEngine(Config{
		Clock:       clk,
		Catalog:     baseCatalog(),
		Evaluator:   eval,
		KeyProvider: staticKeyProvider{key: []byte("root-key")},
		OnDelivery:  func(env DeliveryEnvelope) error { deliveries = append(deliveries, env); return nil },
	})

	route := RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "o1", Role: "coordinator", VisibilityFingerprint: "v1"}
	_, ref, err := eng.Register(t.Context(), RegisterInput{
		WatchID: "w1",
		Handle:  "watch#1",
		Route:   route,
		Repeat:  true,
		Request: sqlshape.AnalyzeRequest{
			SQL:  "SELECT id, severity FROM scan_findings",
			Mode: sqlshape.ModeChange,
			On:   []sqlshape.Transition{sqlshape.TransitionAdded},
			Keys: []string{"id"},
		},
	})
	if err != nil || ref != nil {
		t.Fatalf("Register failed: ref=%+v err=%v", ref, err)
	}
	if len(deliveries) != 0 {
		t.Fatalf("change mode must not fire on registration, got %d", len(deliveries))
	}

	// Step 1: A,B -> A (removal only; on=[added] does not fire, MUST advance baseline!)
	rev = 2
	currentRows = currentRows[:1]
	eng.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: "scan_findings"}, Revision: rev})
	eng.StepScheduler(t.Context())
	if len(deliveries) != 0 {
		t.Fatalf("expected no fire on removal when on=[added], got %d", len(deliveries))
	}

	// Step 2: A -> A,B (B re-added; MUST fire added=1 because baseline advanced to {A}!)
	rev = 3
	currentRows = []Row{
		{Values: []sqlshape.ParamValue{sqlshape.TextParam("A"), sqlshape.TextParam("high")}},
		{Values: []sqlshape.ParamValue{sqlshape.TextParam("B"), sqlshape.TextParam("high")}},
	}
	eng.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: "scan_findings"}, Revision: rev})
	eng.StepScheduler(t.Context())
	if len(deliveries) != 1 || deliveries[0].Change == nil || deliveries[0].Change.Added != 1 {
		t.Fatalf("expected added=1 after baseline advance, got %+v", deliveries)
	}
}

// Without keys a fire holds the rows that were added, also when equal rows were
// there before, and none for a removal.
func TestAChangeWithoutKeysTellsTheRowsThatWereAdded(t *testing.T) {
	row := func(name string) Row {
		return Row{Values: []sqlshape.ParamValue{sqlshape.TextParam(name)}, Persistable: true}
	}
	rows, rev := []Row{row("A"), row("B")}, int64(1)
	store := StoreKey{Store: "main", Table: "scan_findings"}
	var fires []DeliveryEnvelope
	eng := NewEngine(Config{
		Clock:   &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)},
		Catalog: baseCatalog(),
		Evaluator: &mockEvaluator{
			validateOK: true,
			authFn: func(RouteContext, sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
				return sqlshape.AuthorizerFacts{Compiled: true, Reads: []sqlshape.AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}}}
			},
			evalFn: func(RouteContext, *Subscription) (EvalSnapshot, error) {
				return EvalSnapshot{Columns: []string{"id"}, Rows: rows, Complete: true, Position: PositionVector{Entries: map[StoreKey]int64{store: rev}}}, nil
			},
		},
		KeyProvider: staticKeyProvider{key: []byte("root-key")},
		OnDelivery:  func(env DeliveryEnvelope) error { fires = append(fires, env); return nil },
	})
	_, ref, err := eng.Register(t.Context(), RegisterInput{
		WatchID: "w1", Handle: "watch#1", Repeat: true,
		Route:   RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "o1", Role: "coordinator", VisibilityFingerprint: "v1"},
		Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM scan_findings", Mode: sqlshape.ModeChange, On: []sqlshape.Transition{sqlshape.TransitionAdded, sqlshape.TransitionRemoved}},
	})
	if err != nil || ref != nil {
		t.Fatalf("register: %+v, %v", ref, err)
	}
	for _, step := range []struct {
		rows  []Row
		added []Row
	}{
		{rows: []Row{row("A"), row("B"), row("C")}, added: []Row{row("C")}},
		{rows: []Row{row("A"), row("A"), row("C")}, added: []Row{row("A")}},
		{rows: []Row{row("C")}},
	} {
		rows, fires = step.rows, nil
		rev++
		eng.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: store, Revision: rev})
		eng.StepScheduler(t.Context())
		if len(fires) != 1 || !reflect.DeepEqual(fires[0].Rows, step.added) {
			t.Fatalf("after %+v the fires are %+v, want the rows %+v", step.rows, fires, step.added)
		}
	}
}

func TestVisibilityNarrowingDeliversBasisChangedNoFalseRemovals(t *testing.T) {
	clk := &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	var deliveries []DeliveryEnvelope
	currentRows := []Row{
		{Values: []sqlshape.ParamValue{sqlshape.TextParam("A"), sqlshape.TextParam("high")}},
		{Values: []sqlshape.ParamValue{sqlshape.TextParam("B"), sqlshape.TextParam("high")}},
	}
	eval := &mockEvaluator{
		validateOK: true,
		authFn: func(_ RouteContext, _ sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
			return sqlshape.AuthorizerFacts{Compiled: true, Reads: []sqlshape.AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}, {Schema: "main", Relation: "scan_findings", Column: "severity"}}}
		},
		evalFn: func(_ RouteContext, _ *Subscription) (EvalSnapshot, error) {
			pos := NewPositionVector()
			pos.Entries[StoreKey{Store: "main", Table: "scan_findings"}] = 1
			return EvalSnapshot{Columns: []string{"id", "severity"}, Rows: currentRows, Complete: true, Position: pos, WallClock: clk.Now()}, nil
		},
	}
	eng := NewEngine(Config{
		Clock:       clk,
		Catalog:     baseCatalog(),
		Evaluator:   eval,
		KeyProvider: staticKeyProvider{key: []byte("root-key")},
		OnDelivery:  func(env DeliveryEnvelope) error { deliveries = append(deliveries, env); return nil },
	})
	route := RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "o1", Role: "coordinator", VisibilityFingerprint: "v1"}
	_, ref, err := eng.Register(t.Context(), RegisterInput{
		WatchID: "w-vis", Handle: "watch#vis", Route: route, Repeat: true,
		Request: sqlshape.AnalyzeRequest{SQL: "SELECT id, severity FROM scan_findings", Mode: sqlshape.ModeChange, Keys: []string{"id"}},
	})
	if err != nil || ref != nil {
		t.Fatalf("Register: %v %+v", err, ref)
	}

	// Narrow visibility (root_detached): B disappears from view
	currentRows = currentRows[:1]
	newRoute := route
	newRoute.VisibilityFingerprint = "v2"
	eng.SignalAdvance(AdvanceEvent{Kind: AdvanceVisibility, VisibilityReason: VisRootDetached, NewRoute: &newRoute})
	eng.StepScheduler(t.Context())

	if len(deliveries) != 1 || deliveries[0].Reason != DeliveryBasisChanged || deliveries[0].VisibilityReason != VisRootDetached || deliveries[0].Change != nil {
		t.Fatalf("expected single basis_changed with no row diff, got %+v", deliveries)
	}
}

func TestContentionBackoffEndsUnsettledInputsInSilence(t *testing.T) {
	clk := &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	var deliveries []DeliveryEnvelope
	eval := &mockEvaluator{
		validateOK: true,
		authFn: func(_ RouteContext, _ sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
			return sqlshape.AuthorizerFacts{Compiled: true, Reads: []sqlshape.AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}}}
		},
		evalFn: func(_ RouteContext, _ *Subscription) (EvalSnapshot, error) {
			pos := NewPositionVector()
			pos.Entries[StoreKey{Store: "main", Table: "scan_findings"}] = 1
			return EvalSnapshot{Columns: []string{"id"}, Complete: true, Position: pos, WallClock: clk.Now()}, nil
		},
	}
	eng := NewEngine(Config{
		Clock: clk, Catalog: baseCatalog(), Evaluator: eval, KeyProvider: staticKeyProvider{key: []byte("k")},
		OnDelivery: func(env DeliveryEnvelope) error { deliveries = append(deliveries, env); return nil },
	})
	_, _, err := eng.Register(t.Context(), RegisterInput{
		WatchID: "w-cont", Handle: "watch#cont", Repeat: true,
		Route:   RouteContext{ProjectID: "p1", SessionID: "s1", VisibilityFingerprint: "v1"},
		Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM scan_findings", Mode: sqlshape.ModeSatisfied},
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	// Inject permanent contention and send one advance, then complete silence.
	eval.validateOK = false
	eng.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: "scan_findings"}, Revision: 2})

	runUntilIdle(t, eng, clk)
	sub, _ := eng.Subscription("w-cont")
	if sub.State != StateTerminal || sub.Terminal != TerminalUnsettledInputs {
		t.Fatalf("got state=%q terminal=%q, want terminal/unsettled_inputs", sub.State, sub.Terminal)
	}
	if len(deliveries) != 1 || deliveries[0].TerminalReason != TerminalUnsettledInputs {
		t.Fatalf("expected unsettled_inputs delivery, got %+v", deliveries)
	}
}

func TestCausalCycleDetectionThreeWatches(t *testing.T) {
	clk := &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	var deliveries []DeliveryEnvelope
	eval := &mockEvaluator{
		validateOK: true,
		authFn: func(_ RouteContext, _ sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
			return sqlshape.AuthorizerFacts{Compiled: true, Reads: []sqlshape.AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}}}
		},
		evalFn: func(_ RouteContext, _ *Subscription) (EvalSnapshot, error) {
			pos := NewPositionVector()
			pos.Entries[StoreKey{Store: "main", Table: "scan_findings"}] = 2
			return EvalSnapshot{Columns: []string{"id"}, Complete: true, Position: pos, WallClock: clk.Now()}, nil
		},
	}
	eng := NewEngine(Config{
		Clock: clk, Catalog: baseCatalog(), Evaluator: eval, KeyProvider: staticKeyProvider{key: []byte("k")},
		OnDelivery: func(env DeliveryEnvelope) error { deliveries = append(deliveries, env); return nil },
	})
	_, _, _ = eng.Register(t.Context(), RegisterInput{
		WatchID: "w-A", Handle: "watch#A", Repeat: true,
		Route:   RouteContext{ProjectID: "p1", SessionID: "s1", VisibilityFingerprint: "v1"},
		Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM scan_findings", Mode: sqlshape.ModeSatisfied},
	})

	// Advance carrying ancestry [w-A, w-B, w-C] (3-watch cycle returning to w-A)
	eng.SignalAdvance(AdvanceEvent{
		Kind:           AdvanceData,
		Store:          StoreKey{Store: "main", Table: "scan_findings"},
		Revision:       3,
		CausalWatchIDs: []string{"w-A", "w-B", "w-C"},
	})
	eng.StepScheduler(t.Context())
	sub, _ := eng.Subscription("w-A")
	if sub.State != StateTerminal || sub.Terminal != TerminalFeedsOwnDelivery {
		t.Fatalf("expected feeds_own_delivery termination on 3-watch cycle, got %q/%q", sub.State, sub.Terminal)
	}
}

// Until the due time no comparison with a growing value changes its answer, and
// at the due time one does.
func TestDueTimeIsTheFirstChangeOfAComparison(t *testing.T) {
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	answer := func(op string, value int64, limit float64) bool {
		switch op {
		case "<":
			return float64(value) < limit
		case "<=":
			return float64(value) <= limit
		case ">":
			return float64(value) > limit
		default:
			return float64(value) >= limit
		}
	}
	values := []int64{0, 3, 7}
	for _, op := range []string{"<", "<=", ">", ">="} {
		for _, limit := range []float64{-1, 0, 2.5, 3, 7, 7.5, 9} {
			var changes []int64
			for _, value := range values {
				for ms := int64(1); ms < 20; ms++ {
					if answer(op, value+ms, limit) != answer(op, value, limit) {
						changes = append(changes, ms)
						break
					}
				}
			}
			snap := EvalSnapshot{WallClock: now}
			for _, value := range values {
				snap.ClockValues = append(snap.ClockValues, ClockValue{Relation: "elapsed", Column: "ms", Ms: value})
			}
			due, ok := ComputeDueTime([]sqlshape.ClockComparison{{Relation: "elapsed", Column: "ms", Op: op, Value: sqlshape.RealParam(limit)}}, snap)
			if ok != (len(changes) > 0) || ok && !due.Equal(now.Add(time.Duration(slices.Min(changes))*time.Millisecond)) {
				t.Errorf("ms %s %v: due %v (%v), changes after %v ms", op, limit, due, ok, changes)
			}
		}
	}
}

func TestBuiltinParsing(t *testing.T) {
	// Bash 5.1 wait -n -p won 12 34 preserved
	b, ref, err := ParseWaitArgs([]string{"-n", "-p", "won", "12", "34"}, true)
	if err != nil || ref != nil || b.Kind != BuiltinBashJobWait || !b.WaitNext || b.WaitVar != "won" || len(b.JobIDs) != 2 {
		t.Fatalf("ParseWaitArgs bash -n: %+v ref=%+v err=%v", b, ref, err)
	}

	// Query wait with typed --param
	q, ref, err := ParseWaitArgs([]string{"--param", "1", "$db/records.db", "SELECT count(*) FROM tasks WHERE kind = 'worker' HAVING count(*) >= ?"}, true)
	if err != nil || ref != nil || q.Kind != BuiltinQueryWait || len(q.Params) != 1 || q.Params[0].Type != sqlshape.ParamInteger {
		t.Fatalf("ParseWaitArgs query: %+v ref=%+v err=%v", q, ref, err)
	}

	for on, valid := range map[string]bool{"added,became_empty": true, "adde": false} {
		if _, _, err := ParseWaitArgs([]string{"--change", "--on", on, "$db/records.db", "SELECT 1"}, true); (err == nil) != valid {
			t.Errorf("--on %s: %v", on, err)
		}
	}

	// A flag of another mode would have no effect.
	for _, flags := range [][]string{{"--on", "added"}, {"--key", "id"}, {"--since", "start"}, {"--new", "--key", "id"}, {"--change", "--since", "open"}} {
		if parsed, _, err := ParseWaitArgs(append(flags, "$db/records.db", "SELECT 1"), true); err == nil {
			t.Errorf("%v gives %+v", flags, parsed)
		}
	}
}

func TestMissedInstantsLeaveOutTheDeliveredOne(t *testing.T) {
	at := func(hour int) Row {
		due := time.Date(2026, 12, 20, hour, 0, 0, 0, time.UTC)
		return Row{DueInstant: &due}
	}
	rows := []Row{at(9), at(7), at(8), at(8), at(9)}
	missed := missedInstants(rows, rows[4])
	if missed == nil || missed.Count != 2 || missed.First.Hour() != 7 || missed.Last.Hour() != 8 {
		t.Fatalf("missed %+v", missed)
	}
	if missed := missedInstants([]Row{at(9), at(9)}, at(9)); missed != nil {
		t.Fatalf("one due instant gives %+v", missed)
	}
}
