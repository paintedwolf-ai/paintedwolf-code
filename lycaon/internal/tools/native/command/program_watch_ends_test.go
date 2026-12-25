package command

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
)

// endingWatch is a session whose subscription can end in every way there is. The
// database outlives its engines.
type endingWatch struct {
	stubWatchEval
	database *db.Store
	port     *EngineWatchPort
	looks    atomic.Int64

	mu       sync.Mutex
	now      time.Time
	position int64
	holds    bool
	revoked  bool
	unstable bool
	fails    error
}

func newEndingWatch(t *testing.T) *endingWatch {
	t.Helper()
	w := &endingWatch{database: testdbfixture.Open(t, "watches.db"), now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), position: 1}
	testdbseed.InsertSession(t, w.database, "s1", testdbseed.DefaultProjectID)
	w.boot(t)
	return w
}

func (w *endingWatch) Now() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.now
}

func (w *endingWatch) Mono() time.Duration {
	return w.Now().Sub(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
}

func (w *endingWatch) change(change func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	change()
}

func (w *endingWatch) Evaluate(context.Context, queryengine.RouteContext, *queryengine.Subscription) (queryengine.EvalSnapshot, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fails != nil {
		return queryengine.EvalSnapshot{}, w.fails
	}
	if w.holds {
		return findingsAt(w.position, "open"), nil
	}
	return findingsAt(w.position), nil
}

func (w *endingWatch) ValidateBasis(context.Context, queryengine.RouteContext, queryengine.EvalSnapshot) (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.unstable, nil
}

// boot replaces the engine, as a host that starts again does.
func (w *endingWatch) boot(t *testing.T) {
	t.Helper()
	route := queryengine.RouteContext{ProjectID: testdbseed.DefaultProjectID, SessionID: "s1", OwnerID: "u1", Role: "coordinator", VisibilityFingerprint: "vis-1"}
	retained := queryengine.NewSQLRetainedBodyStore(w.database, nil, nil)
	arbiter := queryengine.NewSQLDeliveryArbiter(w.database, retained, nil)
	engine := queryengine.NewEngine(queryengine.Config{
		Clock: w, Catalog: testWatchCatalog(), Evaluator: w, KeyProvider: stubWatchKey{},
		Store: queryengine.NewSQLStoreWithRetained(w.database, retained), Arbiter: arbiter,
		LiveRouteResolver: func(context.Context, *queryengine.Subscription) (queryengine.RouteContext, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			if w.revoked {
				return queryengine.RouteContext{}, queryengine.ErrAuthorityRevoked
			}
			return route, nil
		},
	})
	w.port = &EngineWatchPort{Engine: engine, Arbiter: arbiter, RecordsDB: true, RouteFunc: func(context.Context) (queryengine.RouteContext, error) {
		w.looks.Add(1)
		return route, nil
	}}
	_, err := engine.RestoreFromStore(t.Context())
	testutil.FailErr(t, "restore", err)
}

// settle writes to the source and runs the engine until its retries are over.
func (w *endingWatch) settle(t *testing.T) {
	t.Helper()
	w.change(func() { w.position++ })
	w.port.Engine.SignalAdvance(queryengine.AdvanceEvent{Kind: queryengine.AdvanceData, Store: findingsTable, Revision: w.position})
	for range 20 {
		w.port.Engine.StepDueDeadlines(t.Context())
		w.port.Engine.StepScheduler(t.Context())
		w.change(func() { w.now = w.now.Add(3 * time.Second) })
	}
}

// take stores what a wait returned in a message, as the end of its call does. It
// returns whether the wait told something.
func (w *endingWatch) take(t *testing.T, res WatchWaitResult, err error) bool {
	t.Helper()
	if err != nil {
		reject := toolrejection.AsToolReject(err)
		if reject == nil || reject.Code != policycode.WaitHandleDrained && reject.Code != policycode.CommandOperandInvalid {
			t.Fatalf("a wait ends with %v", err)
		}
		return false
	}
	if res.Envelope == nil {
		t.Fatalf("a wait ends without a result or a reason: %+v", res)
	}
	_, err = w.database.ExecContext(t.Context(), `UPDATE watch_query_deliveries SET shown_at = 'now', shown_ref = 'm' WHERE presentation_id = ?`, res.fire.ID)
	testutil.FailErr(t, "show the result", err)
	res.fire.Release()
	return true
}

type watchEnd struct {
	name string
	end  func(t *testing.T, w *endingWatch, handle string)
	// told is whether a wait on the handle is given a result about the end.
	told bool
	// expiry says that only a subscription with --expires ends this way.
	expiry bool
}

func watchEnds() []watchEnd {
	failing := func(err error) func(*testing.T, *endingWatch, string) {
		return func(t *testing.T, w *endingWatch, _ string) {
			w.change(func() { w.fails = err })
			w.settle(t)
		}
	}
	return []watchEnd{
		{name: "the condition is met", told: true, end: func(t *testing.T, w *endingWatch, _ string) {
			w.change(func() { w.holds = true })
			w.settle(t)
		}},
		{name: "it expires", told: true, expiry: true, end: func(t *testing.T, w *endingWatch, _ string) {
			w.change(func() { w.now = w.now.Add(2 * time.Hour) })
			w.settle(t)
		}},
		{name: "it is stopped", end: func(t *testing.T, w *endingWatch, handle string) {
			testutil.FailErr(t, "stop", w.port.Engine.CancelForRoute(t.Context(), queryengine.RouteContext{SessionID: "s1", OwnerID: "u1"}, handle))
		}},
		{name: "the permission is taken away", end: func(t *testing.T, w *endingWatch, _ string) {
			w.change(func() { w.revoked = true })
			w.settle(t)
		}},
		{name: "a limit is exceeded", told: true, end: failing(&queryengine.EvalError{Code: queryengine.EvalErrBudget, Limit: "rows"})},
		{name: "the statement keeps failing", told: true, end: failing(errors.New("no such column"))},
		{name: "its inputs never settle", told: true, end: func(t *testing.T, w *endingWatch, _ string) {
			w.change(func() { w.unstable = true })
			w.settle(t)
		}},
		{name: "a person stops the session", told: true, end: func(t *testing.T, w *endingWatch, _ string) {
			tx, err := w.database.BeginTx(t.Context(), nil)
			testutil.FailErr(t, "begin the stop", err)
			testutil.FailErr(t, "stop the session", w.port.Engine.EndStoppedSessionsTx(t.Context(), tx, []string{"s1"}))
			testutil.FailErr(t, "commit the stop", tx.Commit())
			testutil.FailErr(t, "follow the stop", w.port.Engine.SessionsStopped(t.Context(), []string{"s1"}))
		}},
		{name: "another writer ended it in the store", end: func(t *testing.T, w *endingWatch, _ string) {
			_, err := w.database.ExecContext(t.Context(), `UPDATE watch_query_subscriptions SET state = 'terminal', terminal_reason = 'canceled'`)
			testutil.FailErr(t, "end in the store", err)
			w.settle(t)
		}},
		{name: "its session is deleted", end: func(t *testing.T, w *endingWatch, _ string) {
			_, err := w.database.ExecContext(t.Context(), `DELETE FROM sessions WHERE id = 's1'`)
			testutil.FailErr(t, "delete the session", err)
			w.port.Engine.ForgetSession("s1")
			w.port.Arbiter.ForgetSession("s1")
		}},
	}
}

// Whoever waits on a subscription is woken by every way it can end: each wait
// returns, the end is told at most once, and a wait that begins later learns that
// nothing is left. It holds for several waits at once and after a restart.
func TestEveryEndOfASubscriptionEndsEveryWaitOnIt(t *testing.T) {
	parsed := queryengine.ParsedBuiltin{Database: "$db/records.db", SQL: findingsIn("open")}
	type result struct {
		res WatchWaitResult
		err error
	}
	for _, end := range watchEnds() {
		for waiters := range 3 {
			for _, restarts := range []bool{false, true} {
				t.Run(end.name+"/"+[]string{"nobody waits", "one waits", "two wait"}[waiters]+map[bool]string{true: ", then the host restarts"}[restarts], func(t *testing.T) {
					w := newEndingWatch(t)
					subscribed := parsed
					subscribed.Deliver = queryengine.DeliverCollect
					if end.expiry {
						subscribed.Expires = "1h"
					}
					sub, refusal, err := w.port.Subscribe(t.Context(), "call", subscribed)
					testutil.FailErr(t, "subscribe", err)
					if refusal != nil {
						t.Fatalf("refused: %+v", refusal)
					}
					results := make(chan result, waiters)
					for range waiters {
						go func(port *EngineWatchPort) {
							res, err := port.WaitHandle(t.Context(), sub.Handle, nil, 0)
							results <- result{res, err}
						}(w.port)
					}
					// A wait looks at its permission twice before it parks.
					testutil.WaitFor(t, "the waits have looked for a result", func() bool { return w.looks.Load() >= 1+2*int64(waiters) })

					end.end(t, w, sub.Handle)
					told := 0
					for range waiters {
						if got := testutil.Receive(t, "a wait returns", results); w.take(t, got.res, got.err) {
							told++
						}
					}
					if restarts {
						w.boot(t)
					}
					for range 2 {
						if res, err := w.port.WaitHandle(t.Context(), sub.Handle, nil, 0); w.take(t, res, err) {
							told++
						}
					}
					if want := map[bool]int{true: 1}[end.told]; told != want {
						t.Fatalf("the end was told %d times, want %d", told, want)
					}
				})
			}
		}
		if end.expiry {
			continue
		}
		t.Run(end.name+"/a query is waited for", func(t *testing.T) {
			w := newEndingWatch(t)
			ended := make(chan result, 1)
			go func() {
				res, refusal, err := w.port.WaitQuery(t.Context(), parsed, nil, 0)
				if refusal != nil {
					err = errors.New(string(refusal.Reason))
				}
				ended <- result{res, err}
			}()
			testutil.WaitFor(t, "the wait has looked for a result", func() bool { return w.looks.Load() >= 2 })
			end.end(t, w, w.port.Engine.LiveHandles("s1")[0])
			got := testutil.Receive(t, "the wait returns", ended)
			// This wait reads its own watch, so it is told of a lost permission too.
			if told := w.take(t, got.res, got.err); told != (end.told || end.name == "the permission is taken away") {
				t.Fatalf("the end was told: %t (%v)", told, got.err)
			}
			if live := w.port.Engine.LiveHandles("s1"); len(live) != 0 {
				t.Fatalf("still live: %v", live)
			}
		})
	}
}
