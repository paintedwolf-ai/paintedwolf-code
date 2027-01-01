package queryengine

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/sqlshape"
)

// An in-memory store wakes the watches that read it, before and after a
// restart. An advance of one part wakes only the watches that read that part.
func TestObservedStoreWakesItsWatches(t *testing.T) {
	clk := &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	catalog := baseCatalog()
	spec := catalog.rels["scan_findings"]
	spec.RevisionInputs = []sqlshape.RevisionInput{{Store: "process_registry", Contract: sqlshape.ContractObserved}}
	catalog.rels["scan_findings"] = spec
	evaluated := map[string]int{}
	eval := &mockEvaluator{
		validateOK: true,
		authFn: func(RouteContext, sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
			return sqlshape.AuthorizerFacts{Compiled: true, Roots: map[string]string{"$db/a.db": "ra"}, Reads: []sqlshape.AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}}}
		},
		evalFn: func(route RouteContext, _ *Subscription) (EvalSnapshot, error) {
			evaluated[route.SessionID]++
			return EvalSnapshot{Columns: []string{"id"}, Complete: true, Position: NewPositionVector(), WallClock: clk.Now()}, nil
		},
	}
	config := Config{BootID: "b1", Clock: clk, Catalog: catalog, Evaluator: eval,
		KeyProvider: staticKeyProvider{key: []byte("k")}, Store: storeOn(openQueryEngineTestDB(t), clk)}
	eng := NewEngine(config)
	for i, session := range []string{"s1", "s2"} {
		_, refusal, err := eng.Register(t.Context(), RegisterInput{
			WatchID: session, Handle: "watch#" + session, Repeat: true,
			Route:   RouteContext{ProjectID: []string{"p1", "p2"}[i], SessionID: session, OwnerID: session, VisibilityFingerprint: "v"},
			Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM scan_findings", Mode: sqlshape.ModeSatisfied, Database: []string{"$db/a.db", "$db/records.db"}[i]},
		})
		if err != nil || refusal != nil {
			t.Fatalf("register: %v %v", refusal, err)
		}
	}
	restarted := config
	restarted.BootID = "b2"
	for _, engine := range []*Engine{eng, NewEngine(restarted)} {
		if engine != eng {
			if n, err := engine.RestoreFromStore(t.Context()); err != nil || n != 2 {
				t.Fatalf("restored %d: %v", n, err)
			}
			engine.StepScheduler(t.Context())
		}
		for _, tc := range []struct {
			store, project, root, session string
			woken                         [2]int
		}{
			{"process_registry", "", "", "", [2]int{1, 1}},
			{"process_registry", "", "", "s1", [2]int{1, 0}},
			{"process_registry", "p1", "", "", [2]int{1, 0}},
			{"process_registry", "p1", "ra", "", [2]int{1, 0}},
			{"process_registry", "p1", "rb", "", [2]int{0, 0}},
			{"process_registry", "p2", "rb", "", [2]int{0, 1}},
			{"process_registry", "p3", "", "", [2]int{0, 0}},
			{"endpoint_prober", "", "", "", [2]int{0, 0}},
		} {
			clear(evaluated)
			engine.SignalAdvance(AdvanceEvent{Kind: AdvanceObserved, Store: StoreKey{Root: tc.root, Store: tc.store}, ProjectID: tc.project, SessionID: tc.session})
			engine.StepScheduler(t.Context())
			if got := [2]int{evaluated["s1"], evaluated["s2"]}; got != tc.woken {
				t.Errorf("boot %s: advance %+v evaluated %v, want %v", engine.bootID, tc, got, tc.woken)
			}
		}
	}
}
