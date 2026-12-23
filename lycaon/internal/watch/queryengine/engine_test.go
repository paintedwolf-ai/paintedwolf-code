package queryengine

import (
	"context"
	"database/sql"
	"errors"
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

func (k staticKeyProvider) HostWatchKey() ([]byte, error) { return k.key, nil }

type mockCatalog struct {
	rels map[string]sqlshape.RelationSpec
}

func (m *mockCatalog) LookupRelation(_, name string) (sqlshape.RelationSpec, bool) {
	r, ok := m.rels[name]
	return r, ok
}
func (m *mockCatalog) ResolveIDKind(_ string, _ sqlshape.ParamValue) (string, bool) {
	return "worker", true
}
func (m *mockCatalog) CheckTarget(_ string, _ sqlshape.ParamValue) sqlshape.TargetCheckResult {
	return sqlshape.TargetCheckResult{Permitted: true}
}
func (m *mockCatalog) DeliveryEffects(_ string) []sqlshape.DeliveryEffect { return nil }
func (m *mockCatalog) HasCalendarDueInstant(_ []sqlshape.CalendarPredicate, _ int) bool {
	return true
}

type mockEvaluator struct {
	mu           sync.Mutex
	authFn       func(route RouteContext, req sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts
	wmFn         func(ctx context.Context, tx *sql.Tx, route RouteContext, analysis *sqlshape.Analysis) (PositionVector, OccurrenceWatermark, error)
	evalFn       func(route RouteContext, sub *Subscription) (EvalSnapshot, error)
	validateOK   bool
	wm           PositionVector
	occWM        OccurrenceWatermark
	obsInterests map[string]bool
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

func (w mockWatermark) Read(ctx context.Context, tx *sql.Tx) (PositionVector, OccurrenceWatermark, error) {
	m := w.eval
	if m.wmFn != nil {
		return m.wmFn(ctx, tx, w.route, w.analysis)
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
func (m *mockEvaluator) RegisterObservedInterest(_ context.Context, subID string, _ []sqlshape.RevisionInput) (map[StoreKey]int64, error) {
	m.mu.Lock()
	if m.obsInterests == nil {
		m.obsInterests = map[string]bool{}
	}
	m.obsInterests[subID] = true
	m.mu.Unlock()
	return nil, nil
}
func (m *mockEvaluator) ReleaseObservedInterest(_ context.Context, subID string) error {
	m.mu.Lock()
	delete(m.obsInterests, subID)
	m.mu.Unlock()
	return nil
}
func (m *mockEvaluator) CheckKnownKeys(_ context.Context, _ RouteContext, _ sqlshape.AnalyzeRequest, _ *sqlshape.Analysis) (map[string]bool, error) {
	return nil, nil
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
				ClockColumns:   []sqlshape.ClockColumnSpec{{Column: "quiet_ms", Clock: sqlshape.ClockMonotonic, StoredInstantColumn: "last_write_mono"}},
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
			return EvalSnapshot{Columns: []string{"id", "severity"}, Rows: currentRows, Complete: true, Position: pos, WallClock: clk.Now(), MonoClock: clk.Mono()}, nil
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

	// Run 1 + 2 + 4 + 8 + 1 = 16 scheduler steps with zero additional advances.
	for i := 0; i < 20; i++ {
		eng.StepScheduler(t.Context())
	}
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

func TestDueTimeORNestedMonotonicQuietMS(t *testing.T) {
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	mono := 100 * time.Second
	lastWrite := 90 * time.Second // 10s quiet so far; threshold is 30,000ms -> due in 20s!
	due, ok := ComputeDueTime(
		[]sqlshape.ClockComparison{{
			Relation:            "process_details",
			Column:              "quiet_ms",
			Op:                  ">=",
			Value:               sqlshape.IntParam(30_000),
			Clock:               sqlshape.ClockMonotonic,
			StoredInstantColumn: "last_write_mono",
		}},
		[]Row{{StoredMono: &lastWrite}},
		nil,
		now,
		mono,
		now,
	)
	if !ok {
		t.Fatal("expected due time")
	}
	want := now.Add(20 * time.Second)
	if !due.Equal(want) {
		t.Fatalf("due = %v, want %v", due, want)
	}
}

func TestBuiltinParsingResumeAndEarlyWake(t *testing.T) {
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

	// Parked reason facts derived strictly from typed facts (Den/packs own UI prose)
	facts := BuildParkedReasonFacts(BuiltinQueryWait, "$db/records.db", []string{"tasks"}, "", 0, nil)
	if facts.Kind != BuiltinQueryWait || facts.DatabaseName != "records.db" || len(facts.Relations) != 1 || facts.Relations[0] != "tasks" {
		t.Fatalf("BuildParkedReasonFacts = %+v", facts)
	}

	// Resume command preserves timeout, params, and remainder using literal single-quoting; screened omits SQL
	resumed := BuildResumeCommand(q, 6*time.Minute, "&& npm test", false)
	if resumed != `timeout 360s wait --param 1 '$db/records.db' 'SELECT count(*) FROM tasks WHERE kind = '\''worker'\'' HAVING count(*) >= ?' && npm test` {
		t.Fatalf("BuildResumeCommand = %q", resumed)
	}
	screened := BuildResumeCommand(q, 6*time.Minute, "&& npm test", true)
	if screened != `timeout 360s wait '$db/records.db' && npm test` {
		t.Fatalf("screened BuildResumeCommand = %q", screened)
	}

	// Early wake structural classifier (SD21 §1c)
	if p := ClassifyEarlyWakeLoop(LoopSpec{
		Kind:          LoopUntil,
		BodyCommands:  [][]string{{"sleep", "30"}},
		ConditionArgv: []string{"test", "-e", "dist/app.js"},
	}); !p.Qualifies || p.Trigger != TriggerFileTest || !p.WakeOnCondTrue {
		t.Fatalf("file test loop should qualify: %+v", p)
	}
	if p := ClassifyEarlyWakeLoop(LoopSpec{
		Kind:          LoopUntil,
		BodyCommands:  [][]string{{"sleep", "1"}},
		ConditionArgv: []string{"curl", "-sf", "http://localhost:3000/health"},
	}); p.Qualifies {
		t.Fatalf("curl loop must NOT qualify for early wake: %+v", p)
	}
	if p := ClassifyEarlyWakeLoop(LoopSpec{
		Kind:              LoopUntil,
		BodyCommands:      [][]string{{"sleep", "30"}},
		ConditionArgv:     []string{"sqlite3", "$db/records.db", "SELECT 1"},
		ConditionPipeline: true,
	}); p.Qualifies {
		t.Fatalf("pipeline sqlite3 | grep loop must NOT qualify for early wake: %+v", p)
	}
	if p := ClassifyEarlyWakeLoop(LoopSpec{
		Kind:           LoopWhile,
		BodyCommands:   [][]string{{"sleep", "30"}},
		ConditionArgv:  []string{"[", "-z", "x", "]"},
		SubCommandArgv: []string{"sqlite3", "$db/records.db", "SELECT 1 FROM tasks"},
	}); !p.Qualifies || p.Trigger != TriggerSQLite || p.WakeOnCondTrue || p.ExpectNonEmpty {
		t.Fatalf("while [ -z \"$(sqlite3 ...)\" ] should qualify: %+v", p)
	}
}

func TestCapacityParkingAndEvidenceExpiredAfterBoot(t *testing.T) {
	clk := &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	var deliveries []DeliveryEnvelope
	bigText := string(make([]byte, 1500))
	eval := &mockEvaluator{
		validateOK: true,
		authFn: func(_ RouteContext, _ sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
			return sqlshape.AuthorizerFacts{Compiled: true, Reads: []sqlshape.AuthorizerRead{{Schema: "main", Relation: "events", Column: "seq"}, {Schema: "main", Relation: "events", Column: "epoch"}, {Schema: "main", Relation: "events", Column: "kind"}}}
		},
		evalFn: func(_ RouteContext, _ *Subscription) (EvalSnapshot, error) {
			pos := NewPositionVector()
			pos.Entries[StoreKey{Store: "main", Table: "event_log"}] = 2
			return EvalSnapshot{
				Columns:             []string{"seq", "epoch", "kind"},
				Complete:            true,
				Position:            pos,
				OccurrenceEpoch:     "ep1",
				LatestOccurrenceSeq: 3,
				Rows: []Row{
					{Values: []sqlshape.ParamValue{sqlshape.IntParam(1), sqlshape.TextParam(bigText)}, OccurrenceEpoch: "ep1", OccurrenceSeq: 1, Persistable: false},
					{Values: []sqlshape.ParamValue{sqlshape.IntParam(2), sqlshape.TextParam(bigText)}, OccurrenceEpoch: "ep1", OccurrenceSeq: 2, Persistable: false},
					{Values: []sqlshape.ParamValue{sqlshape.IntParam(3), sqlshape.TextParam(bigText)}, OccurrenceEpoch: "ep1", OccurrenceSeq: 3, Persistable: false},
				},
				WallClock: clk.Now(),
			}, nil
		},
	}
	eng := NewEngine(Config{
		BootID:      "boot-1",
		Clock:       clk,
		Catalog:     baseCatalog(),
		Evaluator:   eval,
		KeyProvider: staticKeyProvider{key: []byte("k")},
		OnDelivery:  func(env DeliveryEnvelope) error { deliveries = append(deliveries, env); return nil },
		PinQuota:    2,
	})
	route := RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "o1", Role: "coordinator", VisibilityFingerprint: "v1"}
	_, _, err := eng.Register(t.Context(), RegisterInput{
		WatchID: "w-occ", Handle: "watch#occ", Repeat: true,
		Route:   route,
		Request: sqlshape.AnalyzeRequest{SQL: "SELECT seq, epoch, kind FROM events WHERE kind = 'decision_opened'", Mode: sqlshape.ModeOccurrence},
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if len(deliveries) != 1 || deliveries[0].RetrievalHandle == "" {
		t.Fatalf("expected 1 delivery with retrieval handle, got %+v", deliveries)
	}
	rh := deliveries[0].RetrievalHandle

	// After boot, non-persistable handle returns ErrEvidenceExpired.
	eng.RecoverOnBoot("boot-2")
	_, readErr := eng.ReadRetrievalHandle(t.Context(), rh, route)
	if !errors.Is(readErr, ErrEvidenceExpired) {
		t.Fatalf("got %v, want ErrEvidenceExpired", readErr)
	}
}
