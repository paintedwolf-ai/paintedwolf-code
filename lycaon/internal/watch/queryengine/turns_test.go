package queryengine

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testutil"
)

// While a statement of one session runs, another session of the project is told
// what changed, and the engine asks for no step that it could not use.
func TestASlowStatementHoldsUpNoOtherSession(t *testing.T) {
	var mu sync.Mutex
	revision, slow := int64(1), false
	entered, finish, told := make(chan struct{}), make(chan struct{}), make(chan string, 4)
	stepped := make(chan struct{}, 16)
	eval := &mockEvaluator{
		validateOK: true,
		authFn: func(RouteContext, sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
			return sqlshape.AuthorizerFacts{Compiled: true, Reads: []sqlshape.AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}}}
		},
	}
	eval.evalFn = func(route RouteContext, _ *Subscription) (EvalSnapshot, error) {
		mu.Lock()
		at, wait := revision, slow && route.SessionID == "slow"
		mu.Unlock()
		if wait {
			entered <- struct{}{}
			<-finish
		}
		snap := EvalSnapshot{Columns: []string{"id"}, Complete: true, Position: NewPositionVector(), WallClock: time.Unix(0, 0)}
		snap.Position.Entries[StoreKey{Store: "main", Table: "scan_findings"}] = at
		if at > 1 {
			snap.Rows = []Row{{Values: []sqlshape.ParamValue{sqlshape.TextParam("a")}}}
		}
		return snap, nil
	}
	eng := NewEngine(Config{
		BootID: "b", Clock: &manualClock{now: time.Unix(0, 0)}, Catalog: baseCatalog(), Evaluator: eval,
		KeyProvider: staticKeyProvider{key: []byte("k")},
		OnScheduled: func() { stepped <- struct{}{} },
		Arbiter:     offeredTo(func(env DeliveryEnvelope) error { told <- env.WatchID; return nil }),
	})
	for watchID, session := range map[string]string{"first": "slow", "second": "slow", "other": "quick"} {
		_, refusal, err := eng.Register(t.Context(), RegisterInput{
			WatchID: watchID, Handle: "w_" + watchID, Repeat: true,
			Route:   RouteContext{ProjectID: "p", SessionID: session, OwnerID: "o", VisibilityFingerprint: "v"},
			Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM scan_findings", Mode: sqlshape.ModeSatisfied},
		})
		testutil.FailErr(t, "register", err)
		if refusal != nil {
			t.Fatalf("register: %v", refusal)
		}
	}
	mu.Lock()
	revision, slow = 2, true
	mu.Unlock()
	eng.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: "scan_findings"}})

	var running sync.WaitGroup
	eng.StartEvaluations(t.Context(), &running)
	<-entered
	reads := func(input sqlshape.RevisionInput) bool { return input.Table == "scan_findings" }
	if got := eng.ProjectsReading(reads); !slices.Equal(got, []string{"p"}) {
		t.Errorf("projects following scans while reading = %v", got)
	}
	if first := <-told; first != "other" {
		t.Fatalf("%s was told while its statement ran", first)
	}
	for eng.turnCount() > 1 {
		<-stepped
	}
	if at, ok := eng.NextStep(); ok {
		t.Errorf("a step is asked for at %s while the only session with work runs", at)
	}
	mu.Lock()
	slow = false
	mu.Unlock()
	close(finish)
	running.Wait()
	eng.StartEvaluations(t.Context(), &running)
	running.Wait()
	got := []string{<-told, <-told}
	slices.Sort(got)
	if !slices.Equal(got, []string{"first", "second"}) {
		t.Fatalf("after the slow statement %v were told", got)
	}
	eng.ForgetSession("slow")
	if got := eng.ProjectsReading(reads); !slices.Equal(got, []string{"p"}) {
		t.Errorf("losing two readers also lost the other session: %v", got)
	}
	eng.ForgetSession("quick")
	if got := eng.ProjectsReading(reads); len(got) != 0 {
		t.Errorf("still following scans after the last reader left: %v", got)
	}
}

func (e *Engine) turnCount() int {
	e.live.mu.Lock()
	defer e.live.mu.Unlock()
	return len(e.live.turnsLocked().sessions)
}
