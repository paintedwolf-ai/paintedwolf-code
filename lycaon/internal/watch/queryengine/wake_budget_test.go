package queryengine

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

// exchange is a session with a subscription on asks and one on answers. Each
// turn that tells of one writes the other, so they wake each other forever.
type exchange struct {
	t        *testing.T
	sessions *store.Repositories
	clock    *testutil.FakeClock
	route    RouteContext
	rows     map[string]int64
	acts     bool

	engine  *Engine
	watches *watch.Store
	// turns holds the subscriptions that each turn told of.
	turns chan []string
}

func newExchange(t *testing.T) *exchange {
	t.Helper()
	sessions := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := sessions.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	x := &exchange{
		t: t, sessions: sessions, clock: testutil.NewFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)),
		rows: map[string]int64{"asks": 0, "answers": 0}, acts: true, turns: make(chan []string, 64),
		route: RouteContext{ProjectID: testdbseed.DefaultProjectID, SessionID: sess.ID, OwnerID: sess.ID, Role: "coordinator", VisibilityFingerprint: "v"},
	}
	x.boot()
	for table := range x.rows {
		_, refusal, err := x.engine.Register(t.Context(), RegisterInput{
			WatchID: table, Handle: "w_" + table, Route: x.route, Repeat: true, DeliveryMode: DeliverWake,
			Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM " + table, Mode: sqlshape.ModeChange, On: []sqlshape.Transition{sqlshape.TransitionAdded}, Keys: []string{"id"}},
		})
		if err != nil || refusal != nil {
			t.Fatalf("register %s: refusal %v, error %v", table, refusal, err)
		}
	}
	return x
}

// boot starts the engine and the session's watches, as a started host does.
func (x *exchange) boot() {
	x.t.Helper()
	database := x.sessions.DB()
	position := func(table string) PositionVector {
		return PositionVector{Entries: map[StoreKey]int64{{Store: "main", Table: table}: x.rows[table]}}
	}
	relations := map[string]sqlshape.RelationSpec{}
	for table := range x.rows {
		relations[table] = sqlshape.RelationSpec{
			Name: table, Watchable: true, Kind: sqlshape.RelationState, RevisionScope: sqlshape.ScopeSession, Columns: []string{"id"},
			RevisionInputs: []sqlshape.RevisionInput{{Store: "main", Table: table, Contract: sqlshape.ContractTransactional}},
			Keys:           []sqlshape.KeySpec{{Columns: []string{"id"}, Stability: sqlshape.KeyStable, Disclosure: sqlshape.KeyDisclosureRetained}},
		}
	}
	x.watches = watch.NewStore(database, x.clock, watch.ProjectRootAuthority(database))
	x.watches.SetAmbientWakeGate(watch.AmbientWakeGate{DispatchTurn: x.turn})
	retained := NewSQLRetainedBodyStore(database, nil, nil)
	arbiter := NewSQLDeliveryArbiter(database, retained, func(env DeliveryEnvelope) { x.watches.OfferAmbientWake(env.RecipientSessionID) })
	x.watches.SetQueryFires(arbiter.OwesTurn)
	x.engine = NewEngine(Config{
		Clock: x.clock, KeyProvider: staticKeyProvider{key: []byte("k")}, Catalog: &mockCatalog{rels: relations},
		Store: NewSQLStoreWithRetained(database, retained), Arbiter: arbiter,
		Evaluator: &mockEvaluator{
			validateOK: true,
			authFn: func(_ RouteContext, req sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
				table := strings.TrimPrefix(req.SQL, "SELECT id FROM ")
				return sqlshape.AuthorizerFacts{Compiled: true, Reads: []sqlshape.AuthorizerRead{{Schema: "main", Relation: table, Column: "id"}}}
			},
			wmFn: func(_ context.Context, _ RouteContext, analysis *sqlshape.Analysis) (PositionVector, OccurrenceWatermark, error) {
				return position(analysis.RevisionInputs[0].Table), OccurrenceWatermark{}, nil
			},
			evalFn: func(_ RouteContext, sub *Subscription) (EvalSnapshot, error) {
				snap := EvalSnapshot{Columns: []string{"id"}, Complete: true, Position: position(sub.WatchID), WallClock: x.clock.Now()}
				for id := range x.rows[sub.WatchID] {
					snap.Rows = append(snap.Rows, Row{Values: []sqlshape.ParamValue{sqlshape.IntParam(id)}, Persistable: true})
				}
				return snap, nil
			},
		},
	})
	_, err := x.engine.RestoreFromStore(x.t.Context())
	testutil.FailErr(x.t, "restore subscriptions", err)
	testutil.FailErr(x.t, "recover watches", x.watches.Recover(x.t.Context()))
}

func (x *exchange) write(table string) {
	x.rows[table]++
	x.engine.SignalAdvance(AdvanceEvent{Kind: AdvanceData, Store: StoreKey{Store: "main", Table: table}, Revision: x.rows[table]})
	x.engine.StepScheduler(x.t.Context())
}

// turn admits a wake as the prompt store does, tells what the session is owed
// as the opening of a turn does, and then acts on it.
func (x *exchange) turn(ctx context.Context, sessionID, submissionID, _ string, admission *store.SubmissionAdmission) error {
	if !admission.Eligible(ctx) {
		return nil
	}
	if err := x.inTx(ctx, func(tx *sql.Tx) error { return admission.BeforeCommit(ctx, tx) }); err != nil {
		return err
	}
	if err := admission.AfterCommit(); err != nil {
		return err
	}
	owed, err := owedresults.Open(ctx, x.sessions.DB(), sessionID)
	if err != nil {
		return err
	}
	var told []string
	var shown []owedresults.Occurrence
	for _, row := range owed {
		told, shown = append(told, strings.TrimPrefix(row.Handle, "w_")), append(shown, row.Occurrence)
	}
	if err := x.inTx(ctx, func(tx *sql.Tx) error {
		_, err := owedresults.CloseTx(ctx, tx, sessionID, owedresults.ClosedByOpening, submissionID, shown)
		return err
	}); err != nil {
		return err
	}
	if x.acts {
		for _, table := range told {
			x.write(map[string]string{"asks": "answers", "answers": "asks"}[table])
		}
	}
	x.turns <- told
	return nil
}

func (x *exchange) inTx(ctx context.Context, do func(*sql.Tx) error) error {
	tx, err := x.sessions.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := do(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Two subscriptions that wake each other share the hourly wakes of their
// session with its other watches. The wake past the budget keeps its fire
// through a restart and starts one turn when the hour is over.
func TestSubscriptionsThatWakeEachOtherStayWithinTheWakeBudget(t *testing.T) {
	x := newExchange(t)
	x.write("asks")
	for i := range watch.DefaultHourlyWakeBudget {
		woke, err := x.watches.TriggerAmbientWake(t.Context(), x.route.SessionID)
		testutil.FailErr(t, fmt.Sprint("wake ", i+1), err)
		want := []string{[]string{"asks", "answers"}[i%2]}
		if !woke {
			t.Fatalf("wake %d started no turn", i+1)
		}
		if told := <-x.turns; !slices.Equal(told, want) {
			t.Fatalf("turn %d tells of %v, want %v", i+1, told, want)
		}
	}
	held := func(when string) {
		t.Helper()
		woke, err := x.watches.TriggerAmbientWake(t.Context(), x.route.SessionID)
		testutil.FailErr(t, when, err)
		owed, err := owedresults.Open(t.Context(), x.sessions.DB(), x.route.SessionID)
		testutil.FailErr(t, "list owed results", err)
		if woke || len(x.turns) != 0 || len(owed) != 1 || owed[0].Handle != "w_asks" {
			t.Fatalf("%s: woke %t, owed %+v", when, woke, owed)
		}
	}
	held("past the budget")
	x.boot()
	held("after a restart")

	x.acts = false
	x.clock.Advance(time.Hour)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); x.watches.RunAmbientWakes(ctx) }()
	testutil.FailErr(t, "advance the due retry", x.watches.AdvanceDue(t.Context()))
	if told := <-x.turns; !slices.Equal(told, []string{"asks"}) {
		t.Fatalf("the held wake tells of %v", told)
	}
	stop()
	<-done
	if owes, err := x.watches.TriggerAmbientWake(t.Context(), x.route.SessionID); err != nil || owes || len(x.turns) != 0 {
		t.Fatalf("the held wake came twice: %t, %v", owes, err)
	}
}

// The first fire of a session that no watch ever woke starts its turn, also when
// the host stops before that and a new one finds it.
func TestTheFirstWakeOfASessionSurvivesARestart(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			x := newExchange(t)
			x.acts = false
			x.write("asks")
			if restart {
				x.boot()
			}
			ctx, stop := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { defer close(done); x.watches.RunAmbientWakes(ctx) }()
			if told := testutil.Receive(t, "the session's turn", x.turns); !slices.Equal(told, []string{"asks"}) {
				t.Fatalf("the turn tells of %v", told)
			}
			stop()
			<-done
			if len(x.turns) != 0 {
				t.Fatal("the fire started a second turn")
			}
		})
	}
}
