package queryengine

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/sqlshape"
)

// runUntilIdle steps the engine only at the instants it names, as the host does.
func runUntilIdle(t *testing.T, eng *Engine, clk *manualClock) {
	t.Helper()
	for range 100 {
		at, ok := eng.NextStep()
		if !ok {
			return
		}
		if wait := at.Sub(clk.Now()); wait > 0 {
			clk.Advance(wait)
		}
		eng.StepDueDeadlines(t.Context())
		eng.StepScheduler(t.Context())
	}
	t.Fatal("the engine always has more work")
}

// Whatever fails once, one advance brings one delivery with no further signal,
// and then the engine has nothing left to wait for.
func TestEveryFailureIsFollowedByANamedInstant(t *testing.T) {
	failure := errors.New("store busy")
	for _, tc := range []struct {
		name string
		fail func(*faultyStore, *mockEvaluator, *error, *error)
	}{
		{"nothing", func(*faultyStore, *mockEvaluator, *error, *error) {}},
		{"read", func(_ *faultyStore, _ *mockEvaluator, read, _ *error) { *read = failure }},
		{"authority", func(_ *faultyStore, _ *mockEvaluator, read, _ *error) {
			*read = fmt.Errorf("%w: store busy", ErrAuthorityOutage)
		}},
		{"spoiled", func(_ *faultyStore, eval *mockEvaluator, _, _ *error) { eval.validateOK = false }},
		{"save", func(store *faultyStore, _ *mockEvaluator, _, _ *error) { store.failCommitEval = failure }},
		{"delivery", func(_ *faultyStore, _ *mockEvaluator, _, deliver *error) { *deliver = failure }},
		{"acknowledgement", func(store *faultyStore, _ *mockEvaluator, _, _ *error) { store.failCommitPres = failure }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
			var read, deliver error
			var rows []Row
			revision := int64(1)
			eval := &mockEvaluator{
				validateOK: true,
				authFn: func(RouteContext, sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
					return sqlshape.AuthorizerFacts{Compiled: true, Reads: []sqlshape.AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}}}
				},
			}
			eval.evalFn = func(RouteContext, *Subscription) (EvalSnapshot, error) {
				if read != nil {
					return EvalSnapshot{}, read
				}
				pos := NewPositionVector()
				pos.Entries[StoreKey{Store: "main", Table: "scan_findings"}] = revision
				return EvalSnapshot{Columns: []string{"id"}, Rows: rows, Complete: true, Position: pos, WallClock: clk.Now()}, nil
			}
			store := &faultyStore{inner: storeOn(openQueryEngineTestDB(t), clk)}
			delivered := map[string]int{}
			eng := NewEngine(Config{
				BootID: "b1", Clock: clk, Catalog: baseCatalog(), Evaluator: eval,
				KeyProvider: staticKeyProvider{key: []byte("k")}, Store: store,
				Arbiter: offeredTo(func(env DeliveryEnvelope) error {
					if deliver == nil {
						delivered[env.PresentationID]++
					}
					return deliver
				}),
			})
			_, refusal, err := eng.Register(t.Context(), RegisterInput{
				WatchID: "w", Handle: "watch#1", Repeat: true,
				Route:   RouteContext{ProjectID: "p", SessionID: "s", OwnerID: "o", VisibilityFingerprint: "v"},
				Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM scan_findings", Mode: sqlshape.ModeSatisfied},
			})
			if err != nil || refusal != nil {
				t.Fatalf("register: %v %v", refusal, err)
			}
			if at, ok := eng.NextStep(); ok {
				t.Fatalf("an idle watch asks for a step at %s", at)
			}

			tc.fail(store, eval, &read, &deliver)
			revision, rows = 2, []Row{{Values: []sqlshape.ParamValue{sqlshape.TextParam("a")}}}
			eng.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: "scan_findings"}})
			eng.StepScheduler(t.Context())
			if at, ok := eng.NextStep(); tc.name != "nothing" && (!ok || at.After(clk.Now()) == (tc.name == "spoiled")) {
				t.Fatalf("after the failure the next step is %s, %t", at, ok)
			}
			read, deliver, eval.validateOK, store.failCommitEval, store.failCommitPres = nil, nil, true, nil, nil
			runUntilIdle(t, eng, clk)
			if len(delivered) != 1 {
				t.Fatalf("one advance was delivered as %v", delivered)
			}
		})
	}
}
