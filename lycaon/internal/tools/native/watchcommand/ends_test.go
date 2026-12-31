package watchcommand

import (
	"context"
	"database/sql"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
	"github.com/lycaon/lycaon/pkg/api"
)

// endingWatch is a session whose subscription can end in every way there is. The
// database outlives its engines.
type endingWatch struct {
	stubWatchEval
	database *db.Store
	port     *EnginePort
	looks    atomic.Int64

	mu        sync.Mutex
	now       time.Time
	position  int64
	holds     bool
	revoked   bool
	removed   bool
	redefined bool
	fails     error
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

func (w *endingWatch) Authorize(ctx context.Context, route queryengine.RouteContext, req sqlshape.AnalyzeRequest) (sqlshape.AuthorizerFacts, error) {
	facts, err := w.stubWatchEval.Authorize(ctx, route, req)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.removed {
		facts.Removed = []string{"scan_findings"}
	}
	if w.redefined {
		facts.Redefined = []string{"open_findings"}
	}
	return facts, err
}

func (w *endingWatch) Evaluate(ctx context.Context, route queryengine.RouteContext, sub *queryengine.Subscription) (queryengine.EvalSnapshot, error) {
	facts, err := w.Authorize(ctx, route, sub.Request)
	if err != nil {
		return queryengine.EvalSnapshot{}, err
	}
	if _, err := queryengine.AnalyzeStored(sub.Request, testWatchCatalog(), facts); err != nil {
		return queryengine.EvalSnapshot{}, err
	}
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
	return true, nil
}

// boot replaces the engine, as a host that starts again does.
func (w *endingWatch) boot(t *testing.T) {
	t.Helper()
	route := queryengine.RouteContext{ProjectID: testdbseed.DefaultProjectID, SessionID: "s1", OwnerID: "u1", Role: "coordinator", VisibilityFingerprint: "vis-1"}
	retained := queryengine.NewSQLRetainedBodyStore(w.database, w, unscreened)
	arbiter := queryengine.NewSQLDeliveryArbiter(w.database, retained, nil)
	engine := queryengine.NewEngine(queryengine.Config{
		Clock: w, Catalog: testWatchCatalog(), Evaluator: w, KeyProvider: stubWatchKey{},
		Store: queryengine.NewSQLStore(w.database, retained), Arbiter: arbiter,
		LiveRouteResolver: func(context.Context, *queryengine.Subscription) (queryengine.RouteContext, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			if w.revoked {
				return queryengine.RouteContext{}, queryengine.ErrAuthorityRevoked
			}
			return route, nil
		},
	})
	w.port = &EnginePort{Engine: engine, Arbiter: arbiter, Route: route, RecordsDB: true, RouteFunc: func(context.Context) (queryengine.RouteContext, error) {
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
	w.port.Engine.SignalAdvance(queryengine.AdvanceEvent{Kind: queryengine.AdvanceData, Store: findingsTable})
	for range 20 {
		w.port.Engine.StepDueDeadlines(t.Context())
		step(t, w.port.Engine)
		w.change(func() { w.now = w.now.Add(3 * time.Second) })
	}
}

// take stores what a wait returned in a message, as the end of its call does. It
// returns whether the wait told something.
func (w *endingWatch) take(t *testing.T, res WaitResult, err error) bool {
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
	tx, err := w.database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin the message", err)
	testutil.FailErr(t, "show the result", owedresults.CloseShownTx(t.Context(), tx, "s1", "m", []api.ShownEnd{owedresults.KindWatchFire.End(res.fire.ID)}))
	testutil.FailErr(t, "commit the message", tx.Commit())
	res.fire.Release()
	return true
}

type watchEnd struct {
	name string
	// reason is what the store keeps, or "" for an end that leaves no row.
	reason queryengine.TerminalReason
	end    func(t *testing.T, w *endingWatch, handle string)
	// told is whether the end owes a result to whoever waits.
	told bool
	// unreadable says that its session may no longer read what it has read.
	unreadable bool
	// expiry says that only a subscription with --expires ends this way.
	expiry bool
	// atStart says that the host ends it when it starts, when no wait is left.
	atStart bool
}

func watchEnds() []watchEnd {
	failing := func(err error) func(*testing.T, *endingWatch, string) {
		return func(t *testing.T, w *endingWatch, _ string) {
			w.change(func() { w.fails = err })
			w.settle(t)
		}
	}
	return []watchEnd{
		{name: "the condition is met", reason: queryengine.TerminalCompleted, told: true, end: func(t *testing.T, w *endingWatch, _ string) {
			w.change(func() { w.holds = true })
			w.settle(t)
		}},
		{name: "it expires", reason: queryengine.TerminalExpired, told: true, expiry: true, end: func(t *testing.T, w *endingWatch, _ string) {
			w.change(func() { w.now = w.now.Add(2 * time.Hour) })
			w.settle(t)
		}},
		{name: "it is stopped", reason: queryengine.TerminalCanceled, end: func(t *testing.T, w *endingWatch, handle string) {
			testutil.FailErr(t, "stop", w.port.Engine.CancelForRoute(t.Context(), queryengine.RouteContext{SessionID: "s1", OwnerID: "u1"}, handle))
		}},
		{name: "the permission is taken away", reason: queryengine.TerminalAuthorityLost, told: true, unreadable: true, end: func(t *testing.T, w *endingWatch, _ string) {
			w.change(func() { w.revoked = true })
			w.settle(t)
		}},
		{name: "its relation is removed", reason: queryengine.TerminalRelationRemoved, told: true, unreadable: true, end: func(t *testing.T, w *endingWatch, _ string) {
			w.change(func() { w.removed = true })
			w.settle(t)
		}},
		{name: "a view that it reads is redefined", reason: queryengine.TerminalDefinitionChanged, told: true, unreadable: true, end: func(t *testing.T, w *endingWatch, _ string) {
			w.change(func() { w.redefined = true })
			w.settle(t)
		}},
		{name: "its stored state does not decode", reason: queryengine.TerminalUnreadable, told: true, atStart: true, end: func(t *testing.T, w *endingWatch, _ string) {
			_, err := w.database.ExecContext(t.Context(), `UPDATE watch_query_subscriptions SET position_json = '{}'`)
			testutil.FailErr(t, "damage the stored state", err)
			w.boot(t)
		}},
		{name: "a limit is exceeded", reason: queryengine.TerminalBudget, told: true, end: failing(&queryengine.EvalError{Code: queryengine.EvalErrBudget, Limit: "rows"})},
		{name: "the statement keeps failing", reason: queryengine.TerminalSQLError, told: true, end: failing(errors.New("no such column"))},
		{name: "a person stops the session", reason: queryengine.TerminalSessionStopped, told: true, end: func(t *testing.T, w *endingWatch, _ string) {
			tx, err := w.database.BeginTx(t.Context(), nil)
			testutil.FailErr(t, "begin the stop", err)
			testutil.FailErr(t, "stop the session", w.port.Engine.EndStoppedSessionsTx(t.Context(), tx, []string{"s1"}))
			testutil.FailErr(t, "commit the stop", tx.Commit())
			testutil.FailErr(t, "follow the stop", w.port.Engine.SessionsStopped(t.Context(), []string{"s1"}))
		}},
		{name: "another writer ended it in the store", reason: queryengine.TerminalCanceled, end: func(t *testing.T, w *endingWatch, _ string) {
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

// declaredEndReasons reads the reasons from their declaration, so that a new one
// needs its end in the table.
func declaredEndReasons(t *testing.T) map[queryengine.TerminalReason]bool {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join("..", "..", "..", "watch", "queryengine", "*.go"))
	testutil.FailErr(t, "list the engine's files", err)
	declared := map[queryengine.TerminalReason]bool{}
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		testutil.FailErr(t, "read "+path, err)
		for _, declaration := range file.Decls {
			group, ok := declaration.(*ast.GenDecl)
			if !ok || group.Tok != token.CONST {
				continue
			}
			for _, spec := range group.Specs {
				value := spec.(*ast.ValueSpec)
				if kind, ok := value.Type.(*ast.Ident); !ok || kind.Name != "TerminalReason" {
					continue
				}
				for i, name := range value.Names {
					literal, ok := value.Values[i].(*ast.BasicLit)
					if !ok {
						t.Fatalf("%s is not declared as a literal", name.Name)
					}
					reason, err := strconv.Unquote(literal.Value)
					testutil.FailErr(t, "read "+name.Name, err)
					declared[queryengine.TerminalReason(reason)] = true
				}
			}
		}
	}
	if len(declared) == 0 {
		t.Fatal("no end reason is declared")
	}
	return declared
}

// storedReason returns the reason that the store keeps, or "" without a row.
func (w *endingWatch) storedReason(t *testing.T) (reason queryengine.TerminalReason) {
	t.Helper()
	err := w.database.QueryRowContext(t.Context(), `SELECT terminal_reason FROM watch_query_subscriptions`).Scan(&reason)
	if !errors.Is(err, sql.ErrNoRows) {
		testutil.FailErr(t, "read the stored reason", err)
	}
	return reason
}

// Whoever waits on a subscription is woken by every way it can end: each wait
// returns, the end is told at most once, and a wait that begins later learns that
// nothing is left. It holds for several waits at once and after a restart.
func TestEveryEndOfASubscriptionEndsEveryWaitOnIt(t *testing.T) {
	parsed := queryengine.ParsedBuiltin{Database: "$db/records.db", SQL: findingsIn("open")}
	type result struct {
		res WaitResult
		err error
	}
	missing := declaredEndReasons(t)
	for _, end := range watchEnds() {
		delete(missing, end.reason)
		for waiters := range 3 {
			if end.atStart && waiters > 0 {
				break
			}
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
						go func(port *EnginePort) {
							res, err := port.WaitHandle(t.Context(), sub.Handle, nil, 0, nil)
							results <- result{res, err}
						}(w.port)
					}
					// A wait looks at its permission twice before it parks.
					testutil.WaitFor(t, "the waits have looked for a result", func() bool { return w.looks.Load() >= 1+2*int64(waiters) || len(results) > 0 })

					end.end(t, w, sub.Handle)
					if reason := w.storedReason(t); reason != end.reason {
						t.Fatalf("it ended for %q, want %q", reason, end.reason)
					}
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
						if res, err := w.port.WaitHandle(t.Context(), sub.Handle, nil, 0, nil); w.take(t, res, err) {
							told++
						}
					}
					if want := map[bool]int{true: 1}[end.told]; told != want {
						t.Fatalf("the end was told %d times, want %d", told, want)
					}
				})
			}
		}
		if end.expiry || end.atStart {
			continue
		}
		t.Run(end.name+"/a query is waited for", func(t *testing.T) {
			w := newEndingWatch(t)
			ended := make(chan result, 1)
			go func() {
				res, refusal, err := w.port.WaitQuery(t.Context(), parsed, nil, 0, nil)
				if refusal != nil {
					err = errors.New(string(refusal.Reason))
				}
				ended <- result{res, err}
			}()
			testutil.WaitFor(t, "the wait has looked for a result", func() bool { return w.looks.Load() >= 2 || len(ended) > 0 })
			live := w.port.Engine.LiveHandles("s1")
			if len(live) != 1 {
				t.Fatalf("the wait has %d subscriptions: %+v", len(live), <-ended)
			}
			end.end(t, w, live[0])
			got := testutil.Receive(t, "the wait returns", ended)
			// It holds no handle that could be refused, so the end itself is told.
			if told := w.take(t, got.res, got.err); told != end.told {
				t.Fatalf("the end was told: %t (%v)", told, got.err)
			}
			if live := w.port.Engine.LiveHandles("s1"); len(live) != 0 {
				t.Fatalf("still live: %v", live)
			}
		})
	}
	for reason := range missing {
		t.Errorf("no case ends a subscription for the declared reason %q", reason)
	}
}

// Whatever ends a subscription, its session can read everything that it is still
// owed, and then nothing counts as unread or asks for a turn. What it may no
// longer read is gone, unless a wait took it before.
func TestNothingOfAnEndedSubscriptionStaysUnreadable(t *testing.T) {
	for _, end := range watchEnds() {
		if end.reason == "" {
			continue
		}
		for _, restarts := range []bool{false, true} {
			t.Run(end.name+map[bool]string{true: ", then the host restarts"}[restarts], func(t *testing.T) {
				w := newEndingWatch(t)
				subscribed := queryengine.ParsedBuiltin{Database: "$db/records.db", SQL: findingsIn("open"), Deliver: queryengine.DeliverWake}
				// Only a subscription that tells once ends when its condition is met.
				subscribed.Repeat = end.reason != queryengine.TerminalCompleted
				if end.expiry {
					subscribed.Expires = "1h"
				}
				sub, refusal, err := w.port.Subscribe(t.Context(), "call", subscribed)
				testutil.FailErr(t, "subscribe", err)
				if refusal != nil {
					t.Fatalf("refused: %+v", refusal)
				}
				w.change(func() { w.holds = true })
				w.settle(t)
				if end.reason != queryengine.TerminalCompleted {
					end.end(t, w, sub.Handle)
				}
				if reason := w.storedReason(t); reason != end.reason {
					t.Fatalf("it ended for %q, want %q", reason, end.reason)
				}
				if restarts {
					w.boot(t)
				}
				rows, notices := 0, 0
				for {
					res, err := w.port.WaitHandle(t.Context(), sub.Handle, nil, 0, nil)
					if !w.take(t, res, err) {
						break
					}
					rows += len(res.Envelope.Rows)
					if res.Envelope.Reason == queryengine.DeliveryTerminal {
						notices++
					}
				}
				if (rows == 0) != end.unreadable {
					t.Errorf("%d rows were told", rows)
				}
				if want := end.told && end.reason != queryengine.TerminalCompleted; (notices == 1) != want || notices > 1 {
					t.Errorf("the end was told %d times", notices)
				}
				var unread, kept, owed int
				testutil.FailErr(t, "count what is left", w.database.QueryRowContext(t.Context(), `
SELECT (SELECT coalesce(sum(row_bytes), 0) FROM watch_query_deliveries WHERE shown_at IS NULL),
       (SELECT count(*) FROM watch_query_deliveries WHERE shown_at IS NULL),
       (SELECT count(*) FROM owed_results WHERE kind = 'watch_fire' AND closed_at IS NULL)`).Scan(&unread, &kept, &owed))
				if unread != 0 || kept != 0 || owed != 0 {
					t.Errorf("%d unread bytes, %d results and %d that the session is owed are left", unread, kept, owed)
				}
			})
		}
	}
}

// A permission that goes after a subscription has ended takes back what it still
// owes, and the wait for it says so.
func TestAPermissionLostAfterTheEndTakesBackTheResult(t *testing.T) {
	w := newEndingWatch(t)
	sub, refusal, err := w.port.Subscribe(t.Context(), "call", queryengine.ParsedBuiltin{Database: "$db/records.db", SQL: findingsIn("open"), Deliver: queryengine.DeliverCollect})
	testutil.FailErr(t, "subscribe", err)
	if refusal != nil {
		t.Fatalf("refused: %+v", refusal)
	}
	w.change(func() { w.holds = true })
	w.settle(t)
	w.change(func() { w.revoked = true })
	res, err := w.port.WaitHandle(t.Context(), sub.Handle, nil, 0, nil)
	if !w.take(t, res, err) || res.Envelope.TerminalReason != queryengine.TerminalAuthorityLost || len(res.Envelope.Rows) != 0 {
		t.Fatalf("the wait returned %+v, %v", res.Envelope, err)
	}
	if res, err := w.port.WaitHandle(t.Context(), sub.Handle, nil, 0, nil); w.take(t, res, err) {
		t.Fatalf("a second result was told: %+v", res.Envelope)
	}
}

// A wait on a query is the only reader of its watch, so a fire that comes as the
// wait is stopped stays with nobody.
func TestAStoppedWaitLeavesNoFire(t *testing.T) {
	w := newEndingWatch(t)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	route := w.port.RouteFunc
	w.port.RouteFunc = func(ctx context.Context) (queryengine.RouteContext, error) {
		current, err := route(ctx)
		// It is asked to register, to look, and to take the offered fire.
		if w.looks.Load() == 3 {
			stop()
			return queryengine.RouteContext{}, ctx.Err()
		}
		return current, err
	}
	ended := make(chan error, 1)
	go func() {
		_, _, err := w.port.WaitQuery(ctx, queryengine.ParsedBuiltin{Database: "$db/records.db", SQL: findingsIn("open")}, nil, 0, nil)
		ended <- err
	}()
	testutil.WaitFor(t, "the wait has looked for a result", func() bool { return w.looks.Load() == 2 })
	w.change(func() { w.holds = true })
	w.settle(t)
	if err := testutil.Receive(t, "the wait returns", ended); !errors.Is(err, context.Canceled) {
		t.Fatalf("the wait ended with %v", err)
	}
	var left int
	testutil.FailErr(t, "count what is left", w.database.QueryRowContext(t.Context(), `
SELECT (SELECT count(*) FROM watch_query_deliveries) + (SELECT count(*) FROM owed_results)`).Scan(&left))
	if left != 0 {
		t.Fatalf("%d rows stay for a fire that nobody can read", left)
	}
}

func TestAFireThatComesWithTheLimitIsTold(t *testing.T) {
	looks := 0
	res, err := awaitFire(t.Context(), nil, func() (WaitResult, bool, error) {
		looks++
		return WaitResult{Output: "fire"}, looks > 1, nil
	}, func() {}, nil, time.Nanosecond, "wait")
	testutil.FailErr(t, "wait", err)
	if res.Capped || res.Output != "fire" {
		t.Fatalf("the wait returns %+v", res)
	}
}
