package loopwake

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/turnclock"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

// clockEdges records the running state of each published turn clock edge.
type clockEdges struct {
	mu      sync.Mutex
	running []bool
}

func (r *clockEdges) ObserveTurnClock(ev api.TurnClock) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.running = append(r.running, ev.Running)
}

func (r *clockEdges) snapshot() []bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.running)
}

// clockedSession is one coordinator session whose published wait edges drive
// a real turn clock, as promptsource.Loop.PublishWaitLease does.
type clockedSession struct {
	id       string
	loop     *LoopEngine
	store    *awaitstore.Store
	database *db.Store
	clocks   *turnclock.Service
	edges    *clockEdges
	// successors receives the running edges published by the time each
	// successor run began.
	successors chan []bool
}

func newClockedSession(t *testing.T) *clockedSession {
	t.Helper()
	database := testdbfixture.Open(t, "store.db")
	id := uuid.NewString()
	testdbseed.InsertSession(t, database, id, testdbseed.DefaultProjectID)
	t.Cleanup(func() { progress.ForgetClock(id) })
	return newClockedSessionOn(t, database, id)
}

// newClockedSessionOn builds a fresh engine and clock over an existing store,
// as a restarted host does.
func newClockedSessionOn(t *testing.T, database *db.Store, id string) *clockedSession {
	t.Helper()
	progress.ForgetClock(id)
	s := &clockedSession{
		id: id, loop: NewLoopEngine(), store: &awaitstore.Store{DB: database}, database: database,
		clocks: turnclock.New(testutil.StandaloneChats{}, nil), edges: &clockEdges{}, successors: make(chan []bool, 4),
	}
	s.clocks.Publisher = &events.Publisher{TurnClockObserver: s.edges}
	s.loop.Subscriptions.SetWaitStore(s.store)
	t.Cleanup(func() { s.loop.ForgetSession(context.Background(), id) })
	deps := loopDepsForTest()
	deps.GetSession = func(context.Context, string) (*api.Session, error) {
		return &api.Session{ID: id, Status: api.SessionStatusIdle}, nil
	}
	deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) (api.WakeReason, error) { return "", nil }
	// Host-turn admission acknowledges the delivery, publishing its done edge,
	// before the admitted run begins.
	deps.RunWaitResume = func(ctx context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
		if err := delivery.Admitted(); err != nil {
			return nil, err
		}
		s.run(ctx)
		return &promptresult.Result{}, nil
	}
	deps.RunPrompt = func(ctx context.Context, _ HostWakeActionableInput) (*promptresult.Result, error) {
		s.run(ctx)
		return &promptresult.Result{}, nil
	}
	deps.PublishWaitLease = func(ctx context.Context, sessionID string, lease WaitLease) {
		s.clocks.Lease(ctx, sessionID, lease.ActivityID, lease.Active)
	}
	s.loop.SetDeps(deps)
	return s
}

// run is the successor model run the wait owed the turn.
func (s *clockedSession) run(ctx context.Context) {
	finish := s.clocks.Begin(ctx, s.id, false)
	edges := s.edges.snapshot()
	if !progress.Clock(s.id).Running() {
		edges = append(edges, false)
	}
	finish()
	s.successors <- edges
}

// awaitSuccessor checks that the clock ran without a stop edge from the wait's
// opening to the successor run.
func (s *clockedSession) awaitSuccessor(t *testing.T) {
	t.Helper()
	select {
	case edges := <-s.successors:
		if !slices.Equal(edges, []bool{true}) {
			t.Fatalf("running edges when the successor run began %v, want only the turn's start", edges)
		}
	case <-t.Context().Done():
		t.Fatal("the wait never resumed the turn")
	}
	s.loop.Turns.WaitForAsyncTurns(t.Context())
}

func (s *clockedSession) toolContext(callID string) tools.ToolContext {
	return tools.ToolContext{Identity: tools.InvocationIdentity{
		SessionID: s.id, ProjectID: testdbseed.DefaultProjectID, ToolCallID: callID, Agent: orchestration.ProfileCoordinator,
	}}
}

func (s *clockedSession) runWaitTool(t *testing.T, timeoutMS int) {
	t.Helper()
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register wait", RegisterWaitTool(reg, s.loop.Subscriptions, WaitToolDeps{
		Store: s.store, WorkerKnown: func(context.Context, string, string) (bool, error) { return true, nil },
	}))
	_, err := reg.Run(t.Context(), "wait", map[string]any{"timeout_ms": timeoutMS}, s.toolContext("wait-"+uuid.NewString()))
	testutil.FailErr(t, "wait", err)
}

// resolveByWatch settles the session's durable lease on a watch match and
// hands it to delivery, as watch selection does.
func resolveByWatch(t *testing.T, s *clockedSession) {
	t.Helper()
	lease, ok, err := s.store.ForSession(t.Context(), s.id)
	testutil.FailErr(t, "read lease", err)
	if !ok {
		t.Fatal("no durable lease to resolve")
	}
	winner := awaitstore.Condition{Kind: watch.ConditionWatchMatch, Outcome: "matched"}
	won, err := s.store.SettleLease(t.Context(), lease.ID, "resolved", winner)
	testutil.FailErr(t, "settle lease", err)
	if !won {
		t.Fatal("watch match lost the lease")
	}
	s.loop.Deliveries.NotifyWatchLeaseResolved(t.Context(), s.id, lease.ID, winner)
}

// waitSource arms one kind of wait inside the turn's first run and, when it
// can end on its own, ends it.
type waitSource struct {
	name    string
	mover   SleepMover
	durable bool
	// timed waits end on their own timer and admit no other ending.
	timed   bool
	arm     func(t *testing.T, s *clockedSession)
	resolve func(t *testing.T, s *clockedSession)
}

func waitSources() []waitSource {
	var programs sync.Map
	return []waitSource{
		{
			name: "parked program", mover: SleepMoverHost, durable: true,
			arm: func(t *testing.T, s *clockedSession) {
				parked, err := ProgramParking{Subscriptions: s.loop.Subscriptions}.ParkProgram(t.Context(), s.toolContext("call-program"), tools.ProgramPark{
					ProgramID: "program-1", Reason: "sleep 60", Claim: func() bool { return true },
					Interrupt: func(context.Context) tools.ProgramReceipt {
						return tools.ProgramReceipt{State: api.CommandProgramStateInterrupted, Result: `{"state":"interrupted"}`}
					},
				})
				testutil.FailErr(t, "park program", err)
				programs.Store(s.id, parked)
			},
			resolve: func(t *testing.T, s *clockedSession) {
				parked, _ := programs.Load(s.id)
				parked.(tools.ParkedProgram).Settle(t.Context(), `{"state":"completed","status":0}`, nil, nil)
			},
		},
		{
			name: "wait tool ended by watch selection", mover: SleepMoverHost, durable: true,
			arm:     func(t *testing.T, s *clockedSession) { s.runWaitTool(t, 600_000) },
			resolve: resolveByWatch,
		},
		{
			name: "wait tool timer expiry", mover: SleepMoverHost, durable: true, timed: true,
			arm:     func(t *testing.T, s *clockedSession) { s.runWaitTool(t, MinWaitSeconds*1000) },
			resolve: func(*testing.T, *clockedSession) {},
		},
		{
			name: "workflow obligation sleep", mover: SleepMoverHost,
			arm: func(t *testing.T, s *clockedSession) {
				s.loop.Waits.EnterSleep(t.Context(), s.id, time.Now().UTC().Add(time.Hour), "workflow obligations open",
					WorkflowObligationWaitTriggers(false), nil, SleepMoverHost, SleepHoldWorkflowObligation)
				s.loop.Waits.MarkWaitCalled(s.id)
			},
		},
		{
			name: "awaiting user", mover: SleepMoverUser,
			arm: func(t *testing.T, s *clockedSession) {
				s.loop.Waits.EnterSleep(t.Context(), s.id, time.Now().UTC().Add(time.Hour), "awaiting user",
					AwaitUserWaitTriggers(false), nil, SleepMoverUser, SleepHoldIdleAfterHost)
			},
		},
	}
}

// turnClockEnding takes the turn from its parked state to the point where the
// session settles. It returns the session whose clock settles, which is a new
// one after a restart.
type turnClockEnding struct {
	name    string
	applies func(waitSource) bool
	end     func(t *testing.T, s *clockedSession, source waitSource) *clockedSession
}

func turnClockEndings() []turnClockEnding {
	return []turnClockEnding{
		{
			name:    "resolved and resumed",
			applies: func(w waitSource) bool { return w.resolve != nil },
			end: func(t *testing.T, s *clockedSession, w waitSource) *clockedSession {
				w.resolve(t, s)
				s.awaitSuccessor(t)
				return s
			},
		},
		{
			name:    "re-armed outside a run, then resolved",
			applies: func(w waitSource) bool { return w.resolve != nil && !w.timed },
			end: func(t *testing.T, s *clockedSession, w waitSource) *clockedSession {
				s.loop.Waits.rearmSleepAfterSkip(t.Context(), s.id)
				assertParkedClock(t, "re-armed", s, []bool{true})
				w.resolve(t, s)
				s.awaitSuccessor(t)
				return s
			},
		},
		{
			name:    "broken by a person's prompt",
			applies: func(w waitSource) bool { return !w.timed },
			end: func(t *testing.T, s *clockedSession, _ waitSource) *clockedSession {
				finish := s.clocks.Begin(t.Context(), s.id, false)
				s.loop.Waits.InterruptSleep(t.Context(), s.id)
				finish()
				return s
			},
		},
		{
			name:    "stopped",
			applies: func(w waitSource) bool { return !w.timed },
			end: func(t *testing.T, s *clockedSession, _ waitSource) *clockedSession {
				s.loop.StopSession(t.Context(), s.id)
				return s
			},
		},
		{
			name:    "recovered after a restart, then resolved",
			applies: func(w waitSource) bool { return w.durable && !w.timed },
			end: func(t *testing.T, s *clockedSession, w waitSource) *clockedSession {
				after := newClockedSessionOn(t, s.database, s.id)
				testutil.FailErr(t, "recover wait leases", RecoverWaitLeases(t.Context(), after.loop.Subscriptions, after.store))
				if after.loop.Waits.IsSleeping(after.id) {
					// The re-armed wait counts onto the restarted clock.
					assertParkedClock(t, "recovered", after, []bool{true})
					w.resolve(t, after)
				}
				after.awaitSuccessor(t)
				return after
			},
		},
	}
}

func assertParkedClock(t *testing.T, step string, s *clockedSession, edges []bool) {
	t.Helper()
	if !progress.Clock(s.id).Running() {
		t.Fatalf("%s: the clock stopped while the host owes the turn a wait", step)
	}
	if got := s.edges.snapshot(); !slices.Equal(got, edges) {
		t.Fatalf("%s: running edges %v, want %v", step, got, edges)
	}
}

// For every wait source and every way its wait ends, a host-owed wait keeps
// the turn clock running from the run's return through the done edge to the
// successor, and the turn publishes exactly one stop edge; a person's wait lets
// the clock stop when the run returns.
func TestTurnClockSpansHostOwedWaits(t *testing.T) {
	for _, source := range waitSources() {
		if !source.mover.OwesFutureWork() {
			t.Run(source.name, func(t *testing.T) { checkPersonWait(t, source) })
			continue
		}
		for _, ending := range turnClockEndings() {
			if ending.applies(source) {
				t.Run(source.name+"/"+ending.name, func(t *testing.T) { checkHostOwedWait(t, source, ending) })
			}
		}
	}
}

func checkHostOwedWait(t *testing.T, source waitSource, ending turnClockEnding) {
	t.Helper()
	s := newClockedSession(t)
	finish := s.clocks.Begin(t.Context(), s.id, true)
	source.arm(t, s)
	finish()
	if continuation := s.loop.Waits.OnTurnComplete(t.Context(), s.id, UserTurnFacts()); continuation != UserTurnContinues {
		t.Fatalf("parked turn continuation %v", continuation)
	}
	assertParkedClock(t, "run returned", s, []bool{true})

	settling := ending.end(t, s, source)
	settling.clocks.SessionIdle(t.Context(), settling.id)
	if progress.Clock(settling.id).Running() {
		t.Fatal("the clock outlived the settled turn")
	}
	if got := settling.edges.snapshot(); !slices.Equal(got, []bool{true, false}) {
		t.Fatalf("running edges %v, want one start and one stop", got)
	}
}

func checkPersonWait(t *testing.T, source waitSource) {
	t.Helper()
	s := newClockedSession(t)
	finish := s.clocks.Begin(t.Context(), s.id, true)
	source.arm(t, s)
	finish()
	if progress.Clock(s.id).Running() {
		t.Fatal("a person's wait kept the clock running")
	}
	s.loop.Waits.OnTurnComplete(t.Context(), s.id, UserTurnFacts())
	s.clocks.SessionIdle(t.Context(), s.id)
	if got := s.edges.snapshot(); !slices.Equal(got, []bool{true, false}) {
		t.Fatalf("running edges %v, want the stop when the run returned", got)
	}
}
