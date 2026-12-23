package queryengine

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/sqlshape"
)

func sq97TestKey() staticKeyProvider {
	return staticKeyProvider{key: []byte("0123456789abcdef0123456789abcdef")}
}

func sq97TestCatalog() *mockCatalog {
	return &mockCatalog{
		rels: map[string]sqlshape.RelationSpec{
			"scan_findings": {
				Name:          "scan_findings",
				Watchable:     true,
				Kind:          sqlshape.RelationState,
				RevisionScope: sqlshape.ScopeProject,
				RevisionInputs: []sqlshape.RevisionInput{
					{Store: "main", Table: "scan_findings", Contract: sqlshape.ContractTransactional},
				},
				Columns: []string{"id", "status"},
				Keys:    []sqlshape.KeySpec{{Columns: []string{"id"}, Stability: sqlshape.KeyStable, Disclosure: sqlshape.KeyDisclosureRetained}},
			},
			"items": {
				Name:          "items",
				Watchable:     true,
				Kind:          sqlshape.RelationState,
				RevisionScope: sqlshape.ScopeProject,
				RevisionInputs: []sqlshape.RevisionInput{
					{Store: "main", Table: "items", Contract: sqlshape.ContractTransactional},
				},
				Columns: []string{"id"},
				Keys:    []sqlshape.KeySpec{{Columns: []string{"id"}, Stability: sqlshape.KeyStable, Disclosure: sqlshape.KeyDisclosureRetained}},
			},
			"events": {
				Name:          "events",
				Watchable:     true,
				Kind:          sqlshape.RelationOccurrence,
				RevisionScope: sqlshape.ScopeProject,
				OccurrenceKey: "seq",
				EpochColumn:   "epoch",
				RevisionInputs: []sqlshape.RevisionInput{
					{Store: "main", Table: "events", Contract: sqlshape.ContractTransactional},
				},
				Columns: []string{"seq", "epoch"},
			},
		},
	}
}

func TestSQ97RoundTripRouteStandingIncludedResultsAndCollisionFreeRecurringRestart(t *testing.T) {
	ctx := t.Context()
	database := openQueryEngineTestDB(t)
	cat := sq97TestCatalog()

	var mu sync.Mutex
	rev := int64(1)
	rows := []Row{}
	eval := &mockEvaluator{
		validateOK: true,
		authFn: func(_ RouteContext, _ sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
			return sqlshape.AuthorizerFacts{
				Compiled: true,
				Reads:    []sqlshape.AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}},
			}
		},
		wmFn: func(_ context.Context, _ *sql.Tx, _ RouteContext, _ *sqlshape.Analysis) (PositionVector, OccurrenceWatermark, error) {
			mu.Lock()
			defer mu.Unlock()
			return PositionVector{Entries: map[StoreKey]int64{{Database: "$db/records.db", Store: "main", Table: "scan_findings"}: rev}}, OccurrenceWatermark{}, nil
		},
		evalFn: func(_ RouteContext, _ *Subscription) (EvalSnapshot, error) {
			mu.Lock()
			defer mu.Unlock()
			return EvalSnapshot{
				Columns:  []string{"id", "status"},
				Rows:     append([]Row(nil), rows...),
				Complete: true,
				Position: PositionVector{Entries: map[StoreKey]int64{{Database: "$db/records.db", Store: "main", Table: "scan_findings"}: rev}},
			}, nil
		},
	}

	retained := NewSQLRetainedBodyStore(database, nil, nil)
	var delivered []DeliveryEnvelope
	arbiter := NewSQLDeliveryArbiter(database, retained, func(env DeliveryEnvelope) {
		delivered = append(delivered, env)
	})
	store := NewSQLStoreWithRetained(database, retained)

	route := RouteContext{
		ProjectID:             "proj-1",
		SessionID:             "sess-1",
		OwnerID:               "owner-1",
		Role:                  "coordinator",
		VisibilityFingerprint: "vis-1",
		WorkspaceID:           "ws-alpha",
		BaselineID:            "base-42",
		IncludedResults:       []string{"scan-a", "scan-b"},
		CatalogVersion:        7,
	}

	eng1 := NewEngine(Config{
		BootID:        "boot-1",
		Catalog:       cat,
		Evaluator:     eval,
		KeyProvider:   sq97TestKey(),
		Store:         store,
		RetainedStore: retained,
		Arbiter:       arbiter,
	})
	_, ref, err := eng1.Register(ctx, RegisterInput{
		WatchID:  "sub-recur",
		Handle:   "w_recur",
		Class:    ClassAgent,
		Route:    route,
		Request:  sqlshape.AnalyzeRequest{Database: "$db/records.db", SQL: "SELECT id, status FROM scan_findings", Mode: sqlshape.ModeSatisfied},
		Repeat:   true,
		Standing: true,
	})
	if err != nil || ref != nil {
		t.Fatalf("Register failed: ref=%v err=%v", ref, err)
	}

	// First firing before restart.
	mu.Lock()
	rev = 2
	rows = []Row{{Values: []sqlshape.ParamValue{sqlshape.TextParam("f1"), sqlshape.TextParam("open")}, Persistable: true}}
	mu.Unlock()
	eng1.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Database: "$db/records.db", Store: "main", Table: "scan_findings"}, Revision: 2})
	eng1.StepScheduler(ctx)
	if len(delivered) != 1 {
		t.Fatalf("expected 1 delivery before restart, got %d", len(delivered))
	}
	firstPresID := delivered[0].PresentationID

	// Disarm by becoming empty so recurring watch re-arms.
	mu.Lock()
	rev = 3
	rows = nil
	mu.Unlock()
	eng1.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Database: "$db/records.db", Store: "main", Table: "scan_findings"}, Revision: 3})
	eng1.StepScheduler(ctx)

	// Restart into a fresh engine and verify complete route + standing + included_results round-trip.
	eng2 := NewEngine(Config{
		BootID:        "boot-2",
		Catalog:       cat,
		Evaluator:     eval,
		KeyProvider:   sq97TestKey(),
		Store:         store,
		RetainedStore: retained,
		Arbiter:       arbiter,
	})
	restored, err := eng2.RestoreFromStore(ctx)
	if err != nil || restored != 1 {
		t.Fatalf("RestoreFromStore = (%d, %v), want (1, nil)", restored, err)
	}
	sub2, ok := eng2.Subscription("sub-recur")
	if !ok {
		t.Fatalf("expected restored subscription sub-recur")
	}
	if !sub2.Standing || !sub2.Request.Standing {
		t.Fatalf("expected Standing=true on sub and Request, got sub=%v req=%v", sub2.Standing, sub2.Request.Standing)
	}
	if sub2.Route.WorkspaceID != "ws-alpha" || sub2.Route.BaselineID != "base-42" || len(sub2.Route.IncludedResults) != 2 || sub2.Route.IncludedResults[0] != "scan-a" || sub2.Route.IncludedResults[1] != "scan-b" {
		t.Fatalf("route did not round-trip completely: %+v", sub2.Route)
	}

	// Second firing AFTER restart MUST get a collision-free PresentationID and deliver once!
	mu.Lock()
	rev = 4
	rows = []Row{{Values: []sqlshape.ParamValue{sqlshape.TextParam("f2"), sqlshape.TextParam("open")}, Persistable: true}}
	mu.Unlock()
	eng2.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Database: "$db/records.db", Store: "main", Table: "scan_findings"}, Revision: 4})
	eng2.StepScheduler(ctx)
	if len(delivered) != 2 {
		t.Fatalf("expected 2 deliveries across restart, got %d", len(delivered))
	}
	if delivered[1].PresentationID == firstPresID {
		t.Fatalf("presentation ID collided across restart: %s", firstPresID)
	}
	var offered int
	if err := database.QueryRowContext(ctx, `SELECT count(*) FROM watch_query_deliveries WHERE watch_id = 'sub-recur' AND offered_at IS NOT NULL`).Scan(&offered); err != nil || offered != 2 {
		t.Fatalf("offered fires = (%d, %v), want (2, nil)", offered, err)
	}

	// Retrying the exact same occurrence with the same PresentationID is a no-op.
	if err := arbiter.Present(ctx, firstPresID, delivered[0]); err != nil {
		t.Fatalf("idempotent retry Present failed: %v", err)
	}
	if len(delivered) != 2 {
		t.Fatalf("idempotent retry must not re-fire onEffect, got %d deliveries", len(delivered))
	}
}

func TestSQ97SerializeInitialEvalAgainstRegistration(t *testing.T) {
	ctx := t.Context()
	cat := sq97TestCatalog()
	inEval := make(chan struct{})
	releaseEval := make(chan struct{})
	var activeEvals atomic.Int32
	var maxConcurrent atomic.Int32
	var callNum atomic.Int32

	eval := &mockEvaluator{
		validateOK: true,
		authFn: func(_ RouteContext, _ sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
			return sqlshape.AuthorizerFacts{
				Compiled: true,
				Reads:    []sqlshape.AuthorizerRead{{Schema: "main", Relation: "items", Column: "id"}},
			}
		},
		wmFn: func(_ context.Context, _ *sql.Tx, _ RouteContext, _ *sqlshape.Analysis) (PositionVector, OccurrenceWatermark, error) {
			return PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "items"}: 1}}, OccurrenceWatermark{}, nil
		},
		evalFn: func(_ RouteContext, _ *Subscription) (EvalSnapshot, error) {
			cur := activeEvals.Add(1)
			defer activeEvals.Add(-1)
			for {
				prev := maxConcurrent.Load()
				if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
					break
				}
			}
			n := callNum.Add(1)
			if n == 1 {
				close(inEval)
				<-releaseEval
				return EvalSnapshot{
					Columns:  []string{"id"},
					Complete: true,
					Position: PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "items"}: 1}},
				}, nil
			}
			return EvalSnapshot{
				Columns:  []string{"id"},
				Rows:     []Row{{Values: []sqlshape.ParamValue{sqlshape.IntParam(1)}, Persistable: true}},
				Complete: true,
				Position: PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "items"}: 2}},
			}, nil
		},
	}

	var delivered []DeliveryEnvelope
	eng := NewEngine(Config{
		BootID:      "boot-ser",
		Catalog:     cat,
		Evaluator:   eval,
		KeyProvider: sq97TestKey(),
		OnDelivery: func(env DeliveryEnvelope) error {
			delivered = append(delivered, env)
			return nil
		},
	})

	doneReg := make(chan error, 1)
	go func() {
		_, _, err := eng.Register(ctx, RegisterInput{
			WatchID: "w-ser",
			Handle:  "w_ser",
			Route:   RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "u1", VisibilityFingerprint: "v1"},
			Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM items", Mode: sqlshape.ModeSatisfied},
		})
		doneReg <- err
	}()

	<-inEval
	// Signal an advance and step the scheduler while Register's initial eval is in flight.
	eng.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: "items"}, Revision: 2})
	ranDuringReg := eng.StepScheduler(ctx)
	if ranDuringReg != 0 {
		t.Fatalf("StepScheduler must not evaluate a subscription while Register is in progress, ran=%d", ranDuringReg)
	}
	close(releaseEval)
	if err := <-doneReg; err != nil {
		t.Fatalf("Register failed: %v", err)
	}
	if maxConcurrent.Load() != 1 {
		t.Fatalf("expected strictly serialized evaluations (maxConcurrent=1), got %d", maxConcurrent.Load())
	}
	// Now the pending advance runs cleanly on the next step.
	if ran := eng.StepScheduler(ctx); ran != 1 {
		t.Fatalf("expected pending advance to run after Register, ran=%d", ran)
	}
	if len(delivered) != 1 {
		t.Fatalf("expected 1 delivery after post-register step, got %d", len(delivered))
	}
}

func TestSQ97ContinueAfterOverflowAndEpochResetWithoutSilentLoss(t *testing.T) {
	ctx := t.Context()
	cat := sq97TestCatalog()
	var snap EvalSnapshot
	eval := &mockEvaluator{
		validateOK: true,
		authFn: func(_ RouteContext, _ sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
			return sqlshape.AuthorizerFacts{
				Compiled: true,
				Reads:    []sqlshape.AuthorizerRead{{Schema: "main", Relation: "events", Column: "seq"}, {Schema: "main", Relation: "events", Column: "epoch"}},
			}
		},
		wmFn: func(_ context.Context, _ *sql.Tx, _ RouteContext, _ *sqlshape.Analysis) (PositionVector, OccurrenceWatermark, error) {
			return PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "events"}: 1}}, OccurrenceWatermark{Epoch: "ep1", LatestSeq: 1, OldestRetainedSeq: 1}, nil
		},
		evalFn: func(_ RouteContext, _ *Subscription) (EvalSnapshot, error) {
			return snap, nil
		},
	}

	var delivered []DeliveryEnvelope
	eng := NewEngine(Config{
		BootID:      "boot-occ",
		Catalog:     cat,
		Evaluator:   eval,
		KeyProvider: sq97TestKey(),
		OnDelivery: func(env DeliveryEnvelope) error {
			delivered = append(delivered, env)
			return nil
		},
	})

	snap = EvalSnapshot{
		Columns:             []string{"seq", "epoch"},
		Complete:            true,
		Position:            PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "events"}: 1}},
		OccurrenceEpoch:     "ep1",
		OldestRetainedSeq:   1,
		LatestOccurrenceSeq: 1,
	}
	_, ref, err := eng.Register(ctx, RegisterInput{
		WatchID: "w-occ",
		Handle:  "w_occ",
		Route:   RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "u1", VisibilityFingerprint: "v1"},
		Request: sqlshape.AnalyzeRequest{SQL: "SELECT seq, epoch FROM events", Mode: sqlshape.ModeOccurrence},
		Repeat:  true,
	})
	if err != nil || ref != nil {
		t.Fatalf("Register failed: ref=%v err=%v", ref, err)
	}

	// Overflow: seq 2..4 evicted, retained starts at 5, row 5 is present.
	snap = EvalSnapshot{
		Columns:             []string{"seq", "epoch"},
		Complete:            true,
		Position:            PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "events"}: 5}},
		OccurrenceEpoch:     "ep1",
		OldestRetainedSeq:   5,
		LatestOccurrenceSeq: 5,
		Rows:                []Row{{Values: []sqlshape.ParamValue{sqlshape.IntParam(5)}, OccurrenceEpoch: "ep1", OccurrenceSeq: 5, Persistable: true}},
	}
	eng.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: "events"}, Revision: 5})
	eng.StepScheduler(ctx)
	// Follow-up step WITHOUT any new write must deliver seq 5!
	eng.StepScheduler(ctx)
	if len(delivered) != 2 || delivered[0].Reason != DeliveryOverflow || delivered[1].Reason != DeliveryOccurrences || len(delivered[1].Rows) != 1 {
		t.Fatalf("expected overflow followed by retained seq 5 without new write, got %+v", delivered)
	}

	// Epoch reset: new epoch ep2 with row seq 1 already present.
	snap = EvalSnapshot{
		Columns:             []string{"seq", "epoch"},
		Complete:            true,
		Position:            PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "events"}: 6}},
		OccurrenceEpoch:     "ep2",
		OldestRetainedSeq:   1,
		LatestOccurrenceSeq: 1,
		Rows:                []Row{{Values: []sqlshape.ParamValue{sqlshape.IntParam(1)}, OccurrenceEpoch: "ep2", OccurrenceSeq: 1, Persistable: true}},
	}
	eng.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: "events"}, Revision: 6})
	eng.StepScheduler(ctx)
	// Follow-up step WITHOUT any new write must deliver ep2 seq 1!
	eng.StepScheduler(ctx)
	if len(delivered) != 4 || delivered[2].Reason != DeliveryEpochReset || delivered[3].Reason != DeliveryOccurrences || len(delivered[3].Rows) != 1 {
		t.Fatalf("expected epoch_reset followed by ep2 seq 1 without new write, got %+v", delivered)
	}
}

func TestSQ97NestedExistsDatabaseIdentityAndAttachedOnlyChanges(t *testing.T) {
	ctx := t.Context()
	cat := sq97TestCatalog()
	req := sqlshape.AnalyzeRequest{
		Database: "$db/root-a.db",
		Attached: map[string]string{"other": "$db/root-b.db"},
		SQL:      "SELECT a.id FROM items a WHERE EXISTS (SELECT 1 FROM other.items b WHERE b.id = a.id AND EXISTS (SELECT 1 FROM other.items c WHERE c.id = b.id))",
		Mode:     sqlshape.ModeSatisfied,
	}
	auth := sqlshape.AuthorizerFacts{
		Compiled: true,
		Schemas:  []string{"main", "other"},
		Reads: []sqlshape.AuthorizerRead{
			{Schema: "main", Relation: "items", Column: "id"},
			{Schema: "other", Relation: "items", Column: "id"},
		},
	}
	ana, ref := sqlshape.Analyze(req, cat, auth)
	if ref != nil {
		t.Fatalf("expected nested EXISTS with attached DB to admit, got refusal %+v", ref)
	}
	if len(ana.RevisionInputs) != 2 {
		t.Fatalf("expected 2 distinct RevisionInputs (main + attached), got %+v", ana.RevisionInputs)
	}

	var revB int64 = 1
	eval := &mockEvaluator{
		validateOK: true,
		authFn:     func(_ RouteContext, _ sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts { return auth },
		wmFn: func(_ context.Context, _ *sql.Tx, _ RouteContext, _ *sqlshape.Analysis) (PositionVector, OccurrenceWatermark, error) {
			return PositionVector{Entries: map[StoreKey]int64{
				{Database: "$db/root-a.db", Store: "main", Table: "items"}: 1,
				{Database: "$db/root-b.db", Store: "main", Table: "items"}: revB,
			}}, OccurrenceWatermark{}, nil
		},
		evalFn: func(_ RouteContext, _ *Subscription) (EvalSnapshot, error) {
			var rows []Row
			if revB > 1 {
				rows = []Row{{Values: []sqlshape.ParamValue{sqlshape.IntParam(1)}, Persistable: true}}
			}
			return EvalSnapshot{
				Columns:  []string{"id"},
				Rows:     rows,
				Complete: true,
				Position: PositionVector{Entries: map[StoreKey]int64{
					{Database: "$db/root-a.db", Store: "main", Table: "items"}: 1,
					{Database: "$db/root-b.db", Store: "main", Table: "items"}: revB,
				}},
			}, nil
		},
	}
	var delivered []DeliveryEnvelope
	eng := NewEngine(Config{
		BootID:      "boot-att",
		Catalog:     cat,
		Evaluator:   eval,
		KeyProvider: sq97TestKey(),
		OnDelivery:  func(env DeliveryEnvelope) error { delivered = append(delivered, env); return nil },
	})
	_, regRef, err := eng.Register(ctx, RegisterInput{
		WatchID: "w-att",
		Handle:  "w_att",
		Route:   RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "u1", VisibilityFingerprint: "v1"},
		Request: req,
	})
	if err != nil || regRef != nil {
		t.Fatalf("Register failed: ref=%v err=%v", regRef, err)
	}

	// Unrelated root-c advance must NOT wake this subscription.
	eng.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Database: "$db/root-c.db", Store: "main", Table: "items"}, Revision: 2})
	if ran := eng.StepScheduler(ctx); ran != 0 {
		t.Fatalf("unrelated root advance should not schedule eval, ran=%d", ran)
	}

	// Attached-only change on root-b MUST wake and deliver!
	revB = 2
	eng.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Database: "$db/root-b.db", Store: "main", Table: "items"}, Revision: 2})
	if ran := eng.StepScheduler(ctx); ran != 1 || len(delivered) != 1 {
		t.Fatalf("expected attached-only change to wake and deliver, ran=%d delivered=%d", ran, len(delivered))
	}
}

func TestSQ97NonFiniteValuesAndResumeMetacharacters(t *testing.T) {
	vals := []sqlshape.ParamValue{
		sqlshape.RealParam(math.NaN()),
		sqlshape.RealParam(math.Inf(1)),
		sqlshape.RealParam(math.Inf(-1)),
	}
	raw, err := json.Marshal(vals)
	if err != nil {
		t.Fatalf("json.Marshal nonfinite ParamValues failed: %v", err)
	}
	var decoded []sqlshape.ParamValue
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal nonfinite ParamValues failed: %v", err)
	}
	if !math.IsNaN(decoded[0].Float64) || !math.IsInf(decoded[1].Float64, 1) || !math.IsInf(decoded[2].Float64, -1) {
		t.Fatalf("nonfinite round-trip mismatch: %+v", decoded)
	}
	// Canonical row encoding must be deterministic for NaN.
	h1 := EncodeCanonicalRow([]sqlshape.ParamValue{sqlshape.RealParam(math.NaN())})
	h2 := EncodeCanonicalRow([]sqlshape.ParamValue{sqlshape.RealParam(math.Float64frombits(0x7ff8000000000123))})
	if string(h1) != string(h2) {
		t.Fatalf("expected canonical NaN encoding to match across NaN payloads")
	}

	// Resume command must single-quote metacharacters so zero shell expansion occurs.
	cmd := BuildResumeCommand(ParsedBuiltin{
		Kind:     BuiltinQueryWait,
		Mode:     sqlshape.ModeSatisfied,
		Database: `$db/root-$(id).db`,
		SQL:      `SELECT name FROM items WHERE val = '$HOME' AND tag = "$(rm -rf /)" AND tick = ` + "`uname`",
		Attached: map[string]string{"b": `$db/other;touch /tmp/pwn.db`},
		Params:   []sqlshape.ParamValue{sqlshape.TextParam(`$(whoami)`)},
	}, 30*time.Second, "", false)
	if strings.Contains(cmd, `"$db/`) || strings.Contains(cmd, `"SELECT`) {
		t.Fatalf("resume command must not use double quotes that allow shell expansion: %s", cmd)
	}
	if !strings.Contains(cmd, `'$db/root-$(id).db'`) {
		t.Fatalf("expected single-quoted database operand in resume command: %s", cmd)
	}
}

func TestSQ97WaitJobSpecsOptionsAndMalformedExpiry(t *testing.T) {
	// %1 %2 resolve as bash jobs.
	p, ref, err := ParseWaitArgs([]string{"%1", "%2"}, true)
	if err != nil || ref != nil || p.Kind != BuiltinBashJobWait || len(p.JobIDs) != 2 || p.JobIDs[0] != "%1" || p.JobIDs[1] != "%2" {
		t.Fatalf("expected wait %%1 %%2 as bash job wait, got %+v ref=%v err=%v", p, ref, err)
	}
	// -n and -p var parse cleanly.
	p, ref, err = ParseWaitArgs([]string{"-n", "-p", "done_pid", "%1", "%2"}, true)
	if err != nil || ref != nil || p.Kind != BuiltinBashJobWait || !p.WaitNext || p.WaitVar != "done_pid" {
		t.Fatalf("expected wait -n -p done_pid to parse, got %+v ref=%v err=%v", p, ref, err)
	}
	// Unsupported options rejected.
	for _, bad := range [][]string{{"-f", "%1"}, {"-z"}, {"-p"}, {"-p", "123bad"}} {
		if _, _, err := ParseWaitArgs(bad, true); err == nil {
			t.Fatalf("expected ParseWaitArgs(%v) to reject unsupported/malformed option", bad)
		}
	}
	// Malformed expiry rejected.
	for _, badExp := range []string{"banana", "-5s", "0s", "0d", ""} {
		if _, _, err := ParseSubscribeArgs([]string{"--expires", badExp, "$db/records.db", "SELECT 1 FROM items"}); err == nil {
			t.Fatalf("expected ParseSubscribeArgs(--expires %q) to reject malformed expiry", badExp)
		}
	}
	// Valid expiry accepted.
	for _, goodExp := range []string{"30m", "2d", "2026-12-31T00:00:00Z"} {
		if _, _, err := ParseSubscribeArgs([]string{"--expires", goodExp, "$db/records.db", "SELECT 1 FROM items"}); err != nil {
			t.Fatalf("expected ParseSubscribeArgs(--expires %q) to accept valid expiry, got %v", goodExp, err)
		}
	}
}

func TestParkedDrainReauthorizesRetainsOnFailureAndSettlesTerminalWork(t *testing.T) {
	ctx := t.Context()
	database := openQueryEngineTestDB(t)
	cat := sq97TestCatalog()
	retained := NewSQLRetainedBodyStore(database, nil, nil)
	store := NewSQLStoreWithRetained(database, retained)

	// 1. Strict retained store MUST fail closed when screening authority is missing.
	strictNoScreen := NewSQLRetainedBodyStoreStrict(database, nil, nil)
	if _, err := strictNoScreen.StoreRetainedRows(ctx, "w-noscreen", "r1", []Row{{
		Values:      []sqlshape.ParamValue{sqlshape.TextParam("secret")},
		Persistable: true,
	}}, time.Now().UTC().Add(time.Hour)); err != ErrScreeningUnavailable {
		t.Fatalf("expected ErrScreeningUnavailable when screening authority missing, got %v", err)
	}

	// 2. Parked drain: outage retains pending ownership with zero pin leaks;
	//    delivery failure retains pending ownership with zero pin leaks;
	//    recovery delivers once; revocation retires without disclosure.
	var liveErr error
	var failDelivery atomic.Bool
	var delivered []DeliveryEnvelope
	arbiter := NewSQLDeliveryArbiter(database, retained, func(env DeliveryEnvelope) {
		delivered = append(delivered, env)
	})
	eval := &mockEvaluator{
		validateOK: true,
		authFn: func(_ RouteContext, _ sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
			return sqlshape.AuthorizerFacts{
				Compiled: true,
				Reads:    []sqlshape.AuthorizerRead{{Schema: "main", Relation: "events", Column: "seq"}, {Schema: "main", Relation: "events", Column: "epoch"}},
			}
		},
		wmFn: func(_ context.Context, _ *sql.Tx, _ RouteContext, _ *sqlshape.Analysis) (PositionVector, OccurrenceWatermark, error) {
			return PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "events"}: 1}}, OccurrenceWatermark{Epoch: "ep1", LatestSeq: 1, OldestRetainedSeq: 1}, nil
		},
		evalFn: func(_ RouteContext, _ *Subscription) (EvalSnapshot, error) {
			return EvalSnapshot{
				Columns:             []string{"seq", "epoch"},
				Complete:            true,
				Position:            PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: "events"}: 1}},
				OccurrenceEpoch:     "ep1",
				OldestRetainedSeq:   1,
				LatestOccurrenceSeq: 1,
			}, nil
		},
	}

	route := RouteContext{ProjectID: "proj-drain", SessionID: "s-drain", OwnerID: "u-drain", VisibilityFingerprint: "vis-drain"}
	eng := NewEngine(Config{
		BootID:        "boot-drain",
		Catalog:       cat,
		Evaluator:     eval,
		KeyProvider:   sq97TestKey(),
		Store:         store,
		RetainedStore: retained,
		PinQuota:      2,
		LiveRouteResolver: func(_ context.Context, sub *Subscription) (RouteContext, error) {
			if liveErr != nil {
				return RouteContext{}, liveErr
			}
			return sub.Route, nil
		},
		OnDelivery: func(env DeliveryEnvelope) error {
			if failDelivery.Load() {
				return context.DeadlineExceeded
			}
			return arbiter.Present(ctx, env.PresentationID, env)
		},
	})
	_, ref, err := eng.Register(ctx, RegisterInput{
		WatchID: "w-park",
		Handle:  "w_park",
		Route:   route,
		Request: sqlshape.AnalyzeRequest{SQL: "SELECT seq, epoch FROM events", Mode: sqlshape.ModeOccurrence},
		Repeat:  true,
	})
	if err != nil || ref != nil {
		t.Fatalf("Register failed: ref=%v err=%v", ref, err)
	}
	sub, _ := eng.Subscription("w-park")

	// Install a retrieval requiring 2 pins and park an envelope while quota is occupied.
	retEntry := &RetrievalEntry{
		Handle: "ret-park-1", WatchID: "w-park", ProjectID: "proj-drain",
		SessionID: route.SessionID, OwnerID: route.OwnerID, VisibilityFingerprint: route.VisibilityFingerprint,
		Persistable: true, BootID: "boot-drain", PinnedCount: 2,
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}
	eng.mu.Lock()
	eng.retrievals[retEntry.Handle] = retEntry
	eng.projectPins["proj-drain"] = 2 // occupy quota
	eng.mu.Unlock()

	env := DeliveryEnvelope{
		Handle: "w_park", WatchID: "w-park", Mode: sqlshape.ModeOccurrence, Reason: DeliveryOccurrences,
		RetrievalHandle: retEntry.Handle, VisibilityFingerprint: route.VisibilityFingerprint,
		RecipientSessionID: route.SessionID, RecipientOwnerID: route.OwnerID,
		PresentationID: "pres-park-1", Complete: true,
	}
	if _, err := database.ExecContext(ctx, `INSERT INTO watch_query_deliveries (presentation_id, watch_id, handle, envelope_json, created_at) VALUES ('pres-park-1', 'w-park', 'w_park', '{}', '')`); err != nil {
		t.Fatal(err)
	}
	if err := eng.emitOrPark(ctx, sub, env); err != nil {
		t.Fatalf("emitOrPark failed: %v", err)
	}
	if !sub.DeliveryParked || len(sub.ParkedEnvelopes) != 1 {
		t.Fatalf("expected envelope to park while quota full")
	}

	// Free quota, then trigger drain under transient outage -> must retain ownership & leak 0 pins!
	eng.mu.Lock()
	eng.projectPins["proj-drain"] = 0
	eng.mu.Unlock()
	liveErr = ErrAuthorityOutage
	eng.drainParkedDeliveries(ctx, "proj-drain")
	if !sub.DeliveryParked || len(sub.ParkedEnvelopes) != 1 || eng.ProjectPinCount("proj-drain") != 0 || len(delivered) != 0 {
		t.Fatalf("outage drain must retain parked envelope with 0 pins and 0 deliveries: parked=%v pins=%d del=%d",
			sub.DeliveryParked, eng.ProjectPinCount("proj-drain"), len(delivered))
	}

	// Clear outage, inject transient delivery failure -> must retain ownership & roll back pins!
	liveErr = nil
	failDelivery.Store(true)
	eng.drainParkedDeliveries(ctx, "proj-drain")
	if !sub.DeliveryParked || len(sub.ParkedEnvelopes) != 1 || eng.ProjectPinCount("proj-drain") != 0 || len(delivered) != 0 {
		t.Fatalf("failed delivery drain must retain parked envelope and roll back pins: parked=%v pins=%d del=%d",
			sub.DeliveryParked, eng.ProjectPinCount("proj-drain"), len(delivered))
	}

	// Clear delivery failure -> drains and delivers ONCE with 2 pins accounted!
	failDelivery.Store(false)
	eng.drainParkedDeliveries(ctx, "proj-drain")
	if sub.DeliveryParked || len(sub.ParkedEnvelopes) != 0 || eng.ProjectPinCount("proj-drain") != 2 || len(delivered) != 1 {
		t.Fatalf("expected clean drain once with 2 pins: parked=%v pins=%d del=%d",
			sub.DeliveryParked, eng.ProjectPinCount("proj-drain"), len(delivered))
	}

	// Park a second envelope and revoke authority -> drain must retire WITHOUT disclosure!
	eng.mu.Lock()
	eng.projectPins["proj-drain"] = 0
	sub.ParkedEnvelopes = []DeliveryEnvelope{{
		Handle: "w_park", WatchID: "w-park", Mode: sqlshape.ModeOccurrence, Reason: DeliveryOccurrences,
		VisibilityFingerprint: route.VisibilityFingerprint, PresentationID: "pres-park-revoked", Complete: true,
	}}
	sub.DeliveryParked = true
	eng.parkedQueue["proj-drain"] = []string{"w-park"}
	eng.mu.Unlock()

	liveErr = ErrAuthorityRevoked
	eng.drainParkedDeliveries(ctx, "proj-drain")
	if sub.DeliveryParked || len(sub.ParkedEnvelopes) != 0 || len(delivered) != 1 {
		t.Fatalf("revoked drain must retire envelope without disclosure: parked=%v del=%d", sub.DeliveryParked, len(delivered))
	}
}
