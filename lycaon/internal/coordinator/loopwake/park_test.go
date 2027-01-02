package loopwake

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/llm/cacherefresh"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"

	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

const parkSession = "parked-session"

// parkFixture is one coordinator session over a real wait store.
type parkFixture struct {
	loop      *LoopEngine
	store     *awaitstore.Store
	database  *db.Store
	resumed   chan WaitDelivery
	mu        sync.Mutex
	published []WaitLease
	// workers are the session's workers, and onWorkers holds while a parked
	// program waits for them.
	workers   workeroutcomes.ParentReading
	onWorkers bool
}

func newParkFixture(t *testing.T) *parkFixture {
	t.Helper()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, parkSession, testdbseed.DefaultProjectID)
	return newParkFixtureOn(t, database)
}

// newParkFixtureOn builds a fresh loop engine over an existing store, as a
// restarted host does.
func newParkFixtureOn(t *testing.T, database *db.Store) *parkFixture {
	t.Helper()
	f := &parkFixture{loop: NewLoopEngine(), store: &awaitstore.Store{DB: database}, database: database, resumed: make(chan WaitDelivery, 4)}
	f.loop.Subscriptions.SetWaitStore(f.store)
	t.Cleanup(func() { f.loop.ForgetSession(context.Background(), parkSession) })
	deps := loopDepsForTest()
	deps.GetSession = func(context.Context, string) (*api.Session, error) {
		return &api.Session{ID: parkSession, Status: api.SessionStatusIdle}, nil
	}
	deps.ParentWorkerReading = func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) { return f.workers, nil }
	deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) (api.WakeReason, error) { return "", nil }
	deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
		if err := delivery.Admitted(); err != nil {
			return nil, err
		}
		f.resumed <- delivery
		return &promptresult.Result{}, nil
	}
	deps.PublishWaitLease = func(_ context.Context, _ string, lease WaitLease) {
		f.mu.Lock()
		f.published = append(f.published, lease)
		f.mu.Unlock()
	}
	f.loop.SetDeps(deps)
	return f
}

// parkedCall is one command call parked through the shared primitive.
type parkedCall struct {
	parked      tools.ParkedProgram
	out         *tools.ToolInvocationOut
	interrupted chan struct{}
}

func (f *parkFixture) park(t *testing.T, programID, result string) *parkedCall {
	t.Helper()
	call := &parkedCall{out: &tools.ToolInvocationOut{}, interrupted: make(chan struct{}, 1)}
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: parkSession, ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call-" + programID, Agent: orchestration.ProfileCoordinator},
		Effects:  tools.InvocationEffects{Out: call.out},
	}
	parked, err := ProgramParking{Subscriptions: f.loop.Subscriptions}.ParkProgram(t.Context(), tctx, tools.ProgramPark{
		ProgramID: programID, Reason: "sleep 600", Claim: func() bool { return true }, OnWorkers: func() bool { return f.onWorkers },
		Interrupt: func(context.Context) tools.ProgramReceipt {
			call.interrupted <- struct{}{}
			return tools.ProgramReceipt{State: api.CommandProgramStateInterrupted, Result: result}
		},
	})
	testutil.FailErr(t, "park program", err)
	call.parked = parked
	return call
}

func (f *parkFixture) lease(t *testing.T, leaseID string) (string, awaitstore.Condition) {
	t.Helper()
	var status string
	var winner sql.NullString
	testutil.FailErr(t, "read lease", f.database.QueryRowContext(t.Context(), `SELECT status, winner_json FROM wait_leases WHERE id = ?`, leaseID).Scan(&status, &winner))
	var condition awaitstore.Condition
	if winner.Valid && winner.String != "" {
		testutil.FailErr(t, "decode winner", json.Unmarshal([]byte(winner.String), &condition))
	}
	return status, condition
}

func TestProgramParkingArmsTheSessionLeaseAndEndsTheTurn(t *testing.T) {
	f := newParkFixture(t)
	call := f.park(t, "program-1", "")
	leaseID := call.parked.LeaseID()
	completion := call.out.Completion
	if !ParkedCompletionEndsCycle(completion) || completion.Operation != "command" || completion.ResourceID != leaseID || completion.Reason != "sleep 600" || call.out.OwnerRef != leaseID {
		t.Fatalf("parked completion %+v owner %q", completion, call.out.OwnerRef)
	}
	lease, armed, err := f.store.ForSession(t.Context(), parkSession)
	testutil.FailErr(t, "read armed lease", err)
	if !armed || lease.ID != leaseID || !lease.UntilComplete || lease.Reason != "sleep 600" || lease.ToolCallID != "call-program-1" ||
		len(lease.Conditions) != 1 || lease.Conditions[0].Kind != "program_done" || lease.Conditions[0].ProgramID != "program-1" {
		t.Fatalf("armed lease %+v", lease)
	}
	if !lease.Deadline.IsZero() {
		t.Fatalf("a parked program's lease has deadline %s; only the program's end settles it", lease.Deadline)
	}
	triggers := waitTriggerSet(f.loop.Waits.Triggers(parkSession))
	if _, ok := triggers[WaitTriggerProgramDone]; !ok || !f.loop.Waits.IsSleeping(parkSession) {
		t.Fatalf("sleep projection %v", f.loop.Waits.Triggers(parkSession))
	}
	if continuation := f.loop.Waits.OnTurnComplete(t.Context(), parkSession, UserTurnFacts()); continuation != UserTurnContinues {
		t.Fatalf("parked turn continuation %v", continuation)
	}
	f.mu.Lock()
	published := append([]WaitLease(nil), f.published...)
	f.mu.Unlock()
	if len(published) == 0 || !published[len(published)-1].Active || published[len(published)-1].Tool != "command" || published[len(published)-1].ToolCallID != "call-program-1" {
		t.Fatalf("awaiting_wake activity %+v", published)
	}
	if _, err := (ProgramParking{Subscriptions: f.loop.Subscriptions}).ParkProgram(t.Context(), tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: parkSession}},
		tools.ProgramPark{ProgramID: "program-2", Claim: func() bool { return true }, Interrupt: func(context.Context) tools.ProgramReceipt {
			return tools.ProgramReceipt{State: api.CommandProgramStateInterrupted, Result: ""}
		}}); !errors.Is(err, tools.ErrParkUnavailable) {
		t.Fatalf("second park in one session: %v", err)
	}
	if _, err := (ProgramParking{}).ParkProgram(t.Context(), tools.ToolContext{}, tools.ProgramPark{}); !errors.Is(err, tools.ErrParkUnavailable) {
		t.Fatalf("park without a wait store: %v", err)
	}
}

// The program's end resolves the lease and resumes the turn with its result.
func TestParkedProgramEndResumesTheTurnWithItsResult(t *testing.T) {
	f := newParkFixture(t)
	call := f.park(t, "program-1", "")
	const result = `{"program_id":"program-1","state":"completed","status":0,"stdout":"done\n"}`
	job := owedresults.KindProcess.End("job-1")
	call.parked.Settle(t.Context(), result, []api.ShownEnd{job}, nil)
	status, winner := f.lease(t, call.parked.LeaseID())
	if status != "resolved" || winner.Kind != "program_done" || winner.Outcome != "completed" || winner.ProgramID != "program-1" || winner.Report != result {
		t.Fatalf("lease %s winner %+v", status, winner)
	}
	delivery := <-f.resumed
	if delivery.LeaseID != call.parked.LeaseID() || WaitEndedText(delivery.Condition) != "Wait ended: program_done (completed)\n\n"+result {
		t.Fatalf("resume delivery %+v", delivery)
	}
	for how, winner := range map[string]awaitstore.Condition{"delivered": delivery.Condition, "stored": winner} {
		if shown := WaitShows(winner)[owedresults.KindProcess]; !slices.Equal(shown, []string{job.SourceID}) {
			t.Fatalf("the %s result shows the ends of %v, want %s", how, shown, job.SourceID)
		}
	}
	if f.loop.Waits.IsSleeping(parkSession) {
		t.Fatal("a resolved program lease left the session asleep")
	}
	call.parked.Settle(t.Context(), "again", nil, nil)
	if status, winner := f.lease(t, call.parked.LeaseID()); status != "resolved" || winner.Report != result {
		t.Fatalf("a second settlement rewrote the lease: %s %+v", status, winner)
	}
}

func TestParkedProgramHostErrorResolvesAsFailed(t *testing.T) {
	f := newParkFixture(t)
	call := f.park(t, "program-1", "")
	call.parked.Settle(t.Context(), "", nil, errors.New("program receipt transition refused"))
	if status, winner := f.lease(t, call.parked.LeaseID()); status != "resolved" || winner.Outcome != "failed" || winner.Report != "program receipt transition refused" {
		t.Fatalf("lease %s winner %+v", status, winner)
	}
	<-f.resumed
}

// Anything else that ends the wait interrupts the program at its waiting
// statement; the turn that follows opens with the interrupted result.
func TestParkedProgramInterruptions(t *testing.T) {
	const partial = `{"program_id":"program-1","state":"interrupted","status":130,"stdout":"start\n"}`
	for _, tc := range []struct {
		name string
		end  func(*testing.T, *parkFixture)
	}{
		{name: "user input", end: func(t *testing.T, f *parkFixture) { f.loop.Waits.InterruptSleep(t.Context(), parkSession) }},
		{name: "preempting wake", end: func(t *testing.T, f *parkFixture) {
			if handled, _ := f.loop.Subscriptions.settleDurableWaitWake(t.Context(), parkSession, pendingLoopWake{wake: anchor.GateBlocked, inform: anchor.GateBlocked}); handled {
				t.Fatal("the preempting wake was consumed by the interrupted lease")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newParkFixture(t)
			call := f.park(t, "program-1", partial)
			tc.end(t, f)
			<-call.interrupted
			status, winner := f.lease(t, call.parked.LeaseID())
			if status != "interrupted" || winner.Kind != "program_done" || winner.Outcome != "interrupted" || winner.Code != policycode.ToolOwnerInterrupted.String() || winner.Report != partial {
				t.Fatalf("lease %s winner %+v", status, winner)
			}
			ended := takeEndedWaits(t, f.loop, parkSession)
			if len(ended) != 1 || WaitEndedText(ended[0]) != "Wait ended: program_done (interrupted). Code: TOOL_OWNER_INTERRUPTED\n\n"+partial {
				t.Fatalf("ended waits %+v", ended)
			}
			if again := takeEndedWaits(t, f.loop, parkSession); len(again) != 0 {
				t.Fatalf("ended waits delivered twice: %+v", again)
			}
			call.parked.Settle(t.Context(), "late result", nil, nil)
			if status, winner := f.lease(t, call.parked.LeaseID()); status != "interrupted" || winner.Report != partial {
				t.Fatalf("the program's late end rewrote its interruption: %s %+v", status, winner)
			}
		})
	}
}

// Deleting a session stops its parked program without delivering anything.
func TestForgottenSessionStopsItsParkedProgram(t *testing.T) {
	f := newParkFixture(t)
	call := f.park(t, "program-1", "partial")
	f.loop.ForgetSession(t.Context(), parkSession)
	<-call.interrupted
	if status, _ := f.lease(t, call.parked.LeaseID()); status != "interrupted" {
		t.Fatalf("forgotten session lease %s", status)
	}
	if ended := takeEndedWaits(t, f.loop, parkSession); len(ended) != 0 {
		t.Fatalf("a forgotten session kept ended waits %+v", ended)
	}
}

// A restart cannot resume a program: recovery resolves its lease with the
// program's receipts, interrupted, and the turn resumes with them.
func TestRestartResolvesAParkedProgramFromItsReceipts(t *testing.T) {
	before := newParkFixture(t)
	call := before.park(t, "program-1", "")
	leaseID := call.parked.LeaseID()
	const resume = `{"plan":{"parts":[{"text":"true"}]},"executions":2}`
	testutil.FailErr(t, "replace the first wait's record", call.parked.KeepResume(t.Context(), json.RawMessage(resume)))

	after := newParkFixtureOn(t, before.database)
	const receipts = `{"program_id":"program-1","state":"interrupted","status":130,"stop_code":"TOOL_OWNER_INTERRUPTED"}`
	after.loop.Subscriptions.SetLostProgramResult(func(_ context.Context, sessionID, programID string, stored json.RawMessage) (tools.ProgramReceipt, error) {
		if sessionID != parkSession || programID != "program-1" || string(stored) != resume {
			t.Errorf("lost program %s/%s with %s", sessionID, programID, stored)
		}
		return tools.ProgramReceipt{State: api.CommandProgramStateInterrupted, Result: receipts}, nil
	})
	testutil.FailErr(t, "recover wait leases", RecoverWaitLeases(t.Context(), after.loop.Subscriptions, after.store))
	status, winner := after.lease(t, leaseID)
	if status != "resolved" || winner.Outcome != "interrupted" || winner.Code != policycode.ToolOwnerInterrupted.String() || winner.Report != receipts {
		t.Fatalf("recovered lease %s winner %+v", status, winner)
	}
	if delivery := <-after.resumed; delivery.LeaseID != leaseID || delivery.Condition.Report != receipts {
		t.Fatalf("recovered resume %+v", delivery)
	}
	if after.loop.Waits.IsSleeping(parkSession) {
		t.Fatal("recovery re-armed a program that cannot resume")
	}
	if pending, err := after.store.PendingAgentResumes(t.Context()); err != nil || len(pending) != 0 {
		t.Fatalf("delivered recovery still pending: %+v %v", pending, err)
	}
}

func TestRestartWithoutAProgramOwnerStillResolvesTheLease(t *testing.T) {
	before := newParkFixture(t)
	leaseID := before.park(t, "program-1", "").parked.LeaseID()
	after := newParkFixtureOn(t, before.database)
	testutil.FailErr(t, "recover wait leases", RecoverWaitLeases(t.Context(), after.loop.Subscriptions, after.store))
	if status, winner := after.lease(t, leaseID); status != "resolved" || winner.Outcome != awaitstore.OutcomeUnavailable || winner.Code != "" {
		t.Fatalf("recovered lease %s winner %+v", status, winner)
	}
	<-after.resumed
}

// Asking again cannot give receipts that do not exist or are damaged.
func TestRestartResolvesAParkedProgramWithoutUsableReceipts(t *testing.T) {
	for name, answer := range map[string]error{"no receipts": tools.ErrProgramUnreported, "damaged": db.ErrDamaged} {
		t.Run(name, func(t *testing.T) {
			before := newParkFixture(t)
			leaseID := before.park(t, "program-1", "").parked.LeaseID()
			after := newParkFixtureOn(t, before.database)
			after.loop.Subscriptions.SetLostProgramResult(func(context.Context, string, string, json.RawMessage) (tools.ProgramReceipt, error) {
				return tools.ProgramReceipt{}, fmt.Errorf("read the receipts: %w", answer)
			})
			testutil.FailErr(t, "recover wait leases", RecoverWaitLeases(t.Context(), after.loop.Subscriptions, after.store))
			if status, winner := after.lease(t, leaseID); status != "resolved" || winner.Outcome != awaitstore.OutcomeUnavailable || winner.Code != "" {
				t.Fatalf("recovered lease %s winner %+v", status, winner)
			}
			<-after.resumed
		})
	}
}

// A wait that ended before the park claimed it arms nothing, and the session
// can still park a later wait.
func TestProgramParkingArmsNothingForAnEndedWait(t *testing.T) {
	f := newParkFixture(t)
	tctx := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: parkSession, ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call-1"}}
	_, err := ProgramParking{Subscriptions: f.loop.Subscriptions}.ParkProgram(t.Context(), tctx, tools.ProgramPark{
		ProgramID: "program-1", Reason: "sleep 600", Claim: func() bool { return false },
		Interrupt: func(context.Context) tools.ProgramReceipt {
			return tools.ProgramReceipt{State: api.CommandProgramStateInterrupted, Result: ""}
		},
	})
	if !errors.Is(err, tools.ErrWaitEnded) {
		t.Fatalf("park of an ended wait: %v", err)
	}
	if _, armed, err := f.store.ForSession(t.Context(), parkSession); err != nil || armed || f.loop.Waits.IsSleeping(parkSession) {
		t.Fatalf("an ended wait armed the session: armed=%v err=%v", armed, err)
	}
	if call := f.park(t, "program-2", ""); call.parked.LeaseID() == "" {
		t.Fatal("a later wait could not park")
	}
}

func TestParkedRefusalPromotionResolvesTheOriginalLease(t *testing.T) {
	f := newParkFixture(t)
	call := f.park(t, "program", "")
	delivered := false
	err := call.parked.Promote(t.Context(), func() (tools.PromotedProgram, error) {
		return tools.PromotedProgram{
			Handle: "job", Result: "refused command result",
			Delivery: func(won bool) { delivered = won },
		}, nil
	})
	testutil.FailErr(t, "promote", err)
	status, winner := f.lease(t, call.parked.LeaseID())
	if status != "resolved" || winner.Kind != "program_done" || winner.Outcome != awaitstore.OutcomeRunning ||
		winner.Handle != "job" || winner.ProgramID != "program" || winner.Report != "refused command result" || !delivered {
		t.Fatalf("promotion status %q winner %+v, delivered %v", status, winner, delivered)
	}
	call.parked.Settle(t.Context(), "later end", nil, nil)
	if _, retained := f.loop.Subscriptions.parkedPrograms.Load(parkSession); retained {
		t.Fatal("resolved park still owns its slot")
	}
}

func TestParkedPromotionSerializesAnInterruptionOrProgramEnd(t *testing.T) {
	for _, event := range []string{"interrupt", "end", "none"} {
		for _, job := range []string{"starts", "fails"} {
			if event == "none" && job == "starts" {
				continue
			}
			t.Run(event+"/"+job, func(t *testing.T) {
				f := newParkFixture(t)
				call := f.park(t, "first", "interrupted result")
				entered, release := make(chan struct{}), make(chan struct{})
				finished := make(chan error, 1)
				delivered := make(chan bool, 1)
				go func() {
					finished <- call.parked.Promote(t.Context(), func() (tools.PromotedProgram, error) {
						close(entered)
						<-release
						if job == "fails" {
							return tools.PromotedProgram{}, errors.New("start failed")
						}
						return tools.PromotedProgram{Handle: "job", Result: "promotion", Delivery: func(won bool) { delivered <- won }}, nil
					})
				}()
				<-entered
				switch event {
				case "interrupt":
					if answer := f.loop.Subscriptions.interruptParkedProgram(t.Context(), parkSession, true); answer != parkDeferred {
						t.Fatalf("interruption during a promotion = %v, want deferred", answer)
					}
				case "end":
					call.parked.Settle(t.Context(), "complete result", nil, nil)
				}
				f.loop.Subscriptions.retireWaits(t.Context(), parkSession, "canceled", "session closed")
				status, winner := f.lease(t, call.parked.LeaseID())
				close(release)
				err := <-finished
				if (err != nil) != (job == "fails") {
					t.Fatalf("promotion error = %v", err)
				}
				if status != "armed" || winner.Kind != "" {
					t.Fatalf("promotion prematurely released its lease: %q %+v", status, winner)
				}
				if job == "starts" && <-delivered {
					t.Fatal("job reported the promotion result after a competing event won")
				}
				status, winner = f.lease(t, call.parked.LeaseID())
				switch event {
				case "interrupt":
					if status != "interrupted" || winner.Outcome != "interrupted" || winner.Report != "interrupted result" ||
						len(call.interrupted) != 1 || len(takeEndedWaits(t, f.loop, parkSession)) != 1 {
						t.Fatalf("interruption status %q winner %+v, calls %d", status, winner, len(call.interrupted))
					}
				case "end":
					if status != "resolved" || winner.Outcome != "completed" || winner.Report != "complete result" || len(call.interrupted) != 0 {
						t.Fatalf("end status %q winner %+v, interrupts %d", status, winner, len(call.interrupted))
					}
				case "none":
					if status != "armed" || winner.Kind != "" {
						t.Fatalf("failed job lost its armed park: %q %+v", status, winner)
					}
					return
				}
				if _, retained := f.loop.Subscriptions.parkedPrograms.Load(parkSession); retained {
					t.Fatal("finished park still owns its slot")
				}
				f.park(t, "second", "")
			})
		}
	}
}

func TestRecoveryKeepsUnacknowledgedProgramDelivery(t *testing.T) {
	f := newParkFixture(t)
	const other = "other-session"
	testdbseed.InsertSession(t, f.database, other, testdbseed.DefaultProjectID)
	for _, id := range []string{parkSession, other} {
		_, err := f.store.Arm(t.Context(), awaitstore.Lease{
			SessionID: id, ProjectID: testdbseed.DefaultProjectID,
			Conditions: []awaitstore.Condition{{Kind: string(WaitTriggerProgramDone), ProgramID: id}},
		})
		testutil.FailErr(t, "arm parked program", err)
	}
	after := newParkFixtureOn(t, f.database)
	t.Cleanup(func() { after.loop.ForgetSession(context.Background(), other) })
	started := make(chan WaitDelivery, 2)
	release := make(chan struct{})
	acknowledge := sync.OnceFunc(func() { close(release) })
	defer acknowledge()
	deps := loopDepsForTest()
	deps.RunWaitResume = func(ctx context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
		started <- delivery
		select {
		case <-release:
			return &promptresult.Result{}, delivery.Admitted()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	after.loop.SetDeps(deps)
	// Hold the first admission open as recovery proceeds to the second program.
	var programs int
	var first WaitDelivery
	after.loop.Subscriptions.SetLostProgramResult(func(context.Context, string, string, json.RawMessage) (tools.ProgramReceipt, error) {
		programs++
		if programs == 2 {
			first = testutil.Receive(t, "first parked program's admission", started)
		}
		return tools.ProgramReceipt{}, nil
	})
	testutil.FailErr(t, "recover programs", RecoverWaitLeases(t.Context(), after.loop.Subscriptions, after.store))
	if first.Pending == nil || !first.Pending() {
		t.Fatalf("recovery replaced the first unacknowledged admission: %q", first.LeaseID)
	}
	second := testutil.Receive(t, "second parked program's admission", started)
	if !second.Pending() || first.LeaseID == second.LeaseID {
		t.Fatalf("recovery replaced a pending admission: %q, %q", first.LeaseID, second.LeaseID)
	}
	acknowledge()
	after.loop.Turns.WaitForAsyncTurns(t.Context())
	if len(started) != 0 {
		t.Fatal("recovery started an extra admission")
	}
	pending, err := after.store.PendingAgentResumes(t.Context())
	testutil.FailErr(t, "read pending admissions", err)
	if len(pending) != 0 {
		t.Fatalf("acknowledged admissions remain pending: %+v", pending)
	}
}

func testRefreshCandidate(sessionID, agentID string, now time.Time) cacherefresh.CandidatePrefix {
	return cacherefresh.CandidatePrefix{
		SessionID:                sessionID,
		AgentID:                  agentID,
		OriginStartedAt:          now,
		HistoryTTL:               5 * time.Minute,
		StandingCheckpointTokens: 4000,
		HistoryDeltaTokens:       6000,
		Scope:                    cacherefresh.ScopeFingerprint{ProviderID: "anthropic", Model: "claude-sonnet-4-6"},
		OriginUsage: modelcall.TokenUsage{
			Present: true, PromptTokens: 10000,
			CacheCreationInputTokens: 10000, CacheCreation1HInputTokens: 4000,
		},
		Rates: cacherefresh.RateSpec{
			Known: true, BaseInputNanoPerToken: 3000, CacheReadNanoPerToken: 300,
			CacheWrite5MNanoPerToken: 3750, CacheWrite1HNanoPerToken: 6000,
		},
		Request: modelcall.CompletionRequest{
			Model: "claude-sonnet-4-6",
			Messages: []api.Message{
				{Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
				{Role: api.MessageRoleUser, Content: "history", PromptCacheBreakpoint: api.PromptCacheTierHistory},
			},
		},
	}
}

func TestParkCacheRefreshTransferAndCancel(t *testing.T) {
	f := newParkFixture(t)
	mgr := cacherefresh.NewManager(nil, cacherefresh.Hooks{})
	t.Cleanup(mgr.Stop)
	f.loop.SetCacheRefresh(mgr)

	now := time.Now().UTC()
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID: parkSession, ProjectID: testdbseed.DefaultProjectID,
			ToolCallID: "call-1", Agent: "coordinator",
		},
	}

	// 1. Eligible process_done durable park transfers handoff into an active park.
	if !mgr.RecordForegroundSuccess(testRefreshCandidate(parkSession, "coordinator", now)) {
		t.Fatal("expected foreground candidate recorded")
	}
	_, err := f.loop.Subscriptions.park(t.Context(), tctx, parkRequest{
		operation: "wait", reason: "waiting on build", until: now.Add(10 * time.Minute),
		conditions: []awaitstore.Condition{{Kind: string(WaitTriggerProcessDone), Handles: []string{"proc-1"}}},
		triggers:   []WaitTrigger{WaitTriggerTimer, WaitTriggerProcessDone},
	})
	testutil.FailErr(t, "park eligible process_done", err)
	if !mgr.HasActivePark(parkSession, "coordinator") {
		t.Fatal("expected eligible process_done park to transfer handoff into active park")
	}

	// 2. InterruptSleep (user input) immediately cancels the active park.
	f.loop.Waits.InterruptSleep(t.Context(), parkSession)
	if mgr.HasActivePark(parkSession, "coordinator") {
		t.Fatal("expected InterruptSleep to cancel active park")
	}

	// 3. Ineligible watch_match park declines and drops handoff.
	if !mgr.RecordForegroundSuccess(testRefreshCandidate(parkSession, "coordinator", now)) {
		t.Fatal("expected foreground candidate recorded before watch park")
	}
	_, err = f.loop.Subscriptions.park(t.Context(), tctx, parkRequest{
		operation: "wait", reason: "watching output", until: now.Add(10 * time.Minute),
		conditions: []awaitstore.Condition{{Kind: string(WaitTriggerWatchMatch), Handles: []string{"w-1"}}},
		triggers:   []WaitTrigger{WaitTriggerTimer},
	})
	testutil.FailErr(t, "park ineligible watch_match", err)
	if mgr.HasActivePark(parkSession, "coordinator") || mgr.HasHandoff(parkSession, "coordinator") {
		t.Fatal("expected ineligible watch_match park to decline and drop handoff")
	}

	// 4. Eligible parked program transfers handoff, and StopSession cancels it on session close.
	if !mgr.RecordForegroundSuccess(testRefreshCandidate(parkSession, "coordinator", now)) {
		t.Fatal("expected foreground candidate recorded before program park")
	}
	parking := ProgramParking{Subscriptions: f.loop.Subscriptions}
	_, err = parking.ParkProgram(t.Context(), tctx, tools.ProgramPark{
		ProgramID: "prog-1", Reason: "running tests",
		Claim: func() bool { return true },
		Interrupt: func(context.Context) tools.ProgramReceipt {
			return tools.ProgramReceipt{State: api.CommandProgramStateInterrupted, Result: "interrupted"}
		},
	})
	testutil.FailErr(t, "park eligible program", err)
	if !mgr.HasActivePark(parkSession, "coordinator") {
		t.Fatal("expected eligible parked program to transfer handoff into active park")
	}
	f.loop.StopSession(t.Context(), parkSession)
	if mgr.HasActivePark(parkSession, "coordinator") {
		t.Fatal("expected StopSession to cancel active park on session close")
	}
}

func TestParkedInterruptDoesNotClaimWinWhenAlreadySettled(t *testing.T) {
	f := newParkFixture(t)
	call := f.park(t, "race", "interrupted result")
	// Settle the durable lease from another end before interruptParkedProgram runs.
	won, err := f.store.SettleLease(t.Context(), call.parked.LeaseID(), "resolved", awaitstore.Condition{
		Kind: string(WaitTriggerProgramDone), ProgramID: "race", Outcome: awaitstore.OutcomeCompleted, Report: "other end won",
	})
	testutil.FailErr(t, "settle lease externally", err)
	if !won {
		t.Fatal("external settle did not win")
	}
	if answer := f.loop.Subscriptions.interruptParkedProgram(t.Context(), parkSession, true); answer != parkIgnored {
		t.Fatalf("interruptParkedProgram = %v although another end already settled the lease", answer)
	}
	if ended := takeEndedWaits(t, f.loop, parkSession); len(ended) != 0 {
		t.Fatalf("ended waits = %+v, want empty when another end won", ended)
	}
}

func TestParkedPhaseAdvancedLookupFailureRetriesAndOutdatedSkips(t *testing.T) {
	f := newParkFixture(t)
	_ = f.park(t, "phase-park", "interrupted")

	lookupErr := true
	outdated := false
	f.loop.Subscriptions.Policy.setDeps(HostWakePolicyDeps{
		HostWakeActionable: func(_ context.Context, _ HostWakeActionableInput) (api.WakeReason, error) {
			if lookupErr {
				return api.WakeReasonLookupFailed, errors.New("transient read failure")
			}
			if outdated {
				return api.WakeReasonWorkflowTerminal, nil
			}
			return "", nil
		},
	})

	// 1. Lookup failure: must defer for retry, NOT drop and NOT interrupt the parked program.
	handled, preserve := f.loop.Subscriptions.settleDurableWaitWake(t.Context(), parkSession, pendingLoopWake{
		wake:   anchor.PhaseAdvanced,
		inform: anchor.PhaseAdvanced,
	})
	if !handled || !preserve {
		t.Fatalf("lookup failure settleDurableWaitWake = (%v, %v), want (true, true)", handled, preserve)
	}
	if _, stillParked := f.loop.Subscriptions.parkedPrograms.Load(parkSession); !stillParked {
		t.Fatal("lookup failure unexpectedly interrupted parked program")
	}

	// 2. Outdated PhaseAdvanced: must skip without interrupting the parked program.
	lookupErr, outdated = false, true
	handled, preserve = f.loop.Subscriptions.settleDurableWaitWake(t.Context(), parkSession, pendingLoopWake{
		wake:   anchor.PhaseAdvanced,
		inform: anchor.PhaseAdvanced,
	})
	if !handled || !preserve {
		t.Fatalf("outdated PhaseAdvanced settleDurableWaitWake = (%v, %v), want (true, true)", handled, preserve)
	}
	if _, stillParked := f.loop.Subscriptions.parkedPrograms.Load(parkSession); !stillParked {
		t.Fatal("outdated PhaseAdvanced unexpectedly interrupted parked program")
	}

	// 3. Current PhaseAdvanced: ends parked program whose condition was not met
	// as phase_advanced (not satisfied and not TOOL_OWNER_INTERRUPTED) and allows
	// the wake to proceed.
	outdated = false
	handled, preserve = f.loop.Subscriptions.settleDurableWaitWake(t.Context(), parkSession, pendingLoopWake{
		wake:   anchor.PhaseAdvanced,
		inform: anchor.PhaseAdvanced,
	})
	if handled || preserve {
		t.Fatalf("current PhaseAdvanced settleDurableWaitWake = (%v, %v), want (false, false)", handled, preserve)
	}
	if _, stillParked := f.loop.Subscriptions.parkedPrograms.Load(parkSession); stillParked {
		t.Fatal("current PhaseAdvanced did not end parked program")
	}
	ended := takeEndedWaits(t, f.loop, parkSession)
	if len(ended) != 1 || ended[0].Outcome != awaitstore.OutcomePhaseAdvanced || ended[0].Code != "" {
		t.Fatalf("PhaseAdvanced ended waits = %+v, want single phase_advanced wait with empty code", ended)
	}
	header, _, _ := strings.Cut(WaitEndedText(ended[0]), "\n")
	if header != "Wait ended before program_done (phase_advanced)" {
		t.Fatalf("PhaseAdvanced WaitEndedText header = %q, want %q", header, "Wait ended before program_done (phase_advanced)")
	}
	if again := takeEndedWaits(t, f.loop, parkSession); len(again) != 0 {
		t.Fatalf("PhaseAdvanced wait delivered more than once: %+v", again)
	}
}

func TestParkedPhaseAdvancedReportsConditionMetAndNewStepAsThemselves(t *testing.T) {
	for _, tc := range []struct {
		name        string
		state       api.CommandProgramState
		result      string
		wantOutcome awaitstore.Outcome
		wantHeader  string
	}{
		{
			name:        "condition met before advance",
			state:       api.CommandProgramStateCompleted,
			result:      `{"program_id":"phase-cond","state":"completed","status":0}`,
			wantOutcome: awaitstore.OutcomeCompleted,
			wantHeader:  "Wait ended: program_done (completed)",
		},
		{
			name:        "new step ended unmet wait",
			state:       api.CommandProgramStateInterrupted,
			result:      `{"program_id":"phase-step","state":"interrupted","status":130}`,
			wantOutcome: awaitstore.OutcomePhaseAdvanced,
			wantHeader:  "Wait ended before program_done (phase_advanced)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newParkFixture(t)
			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: parkSession, ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call-" + tc.name, Agent: orchestration.ProfileCoordinator},
				Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
			}
			_, err := ProgramParking{Subscriptions: f.loop.Subscriptions}.ParkProgram(t.Context(), tctx, tools.ProgramPark{
				ProgramID: "prog-" + tc.name, Reason: "wait on records", Claim: func() bool { return true },
				Interrupt: func(context.Context) tools.ProgramReceipt {
					return tools.ProgramReceipt{State: tc.state, Result: tc.result}
				},
			})
			testutil.FailErr(t, "park program", err)

			handled, preserve := f.loop.Subscriptions.settleDurableWaitWake(t.Context(), parkSession, pendingLoopWake{
				wake:   anchor.PhaseAdvanced,
				inform: anchor.PhaseAdvanced,
			})
			if handled || preserve {
				t.Fatalf("settleDurableWaitWake = (%v, %v), want (false, false)", handled, preserve)
			}
			ended := takeEndedWaits(t, f.loop, parkSession)
			if len(ended) != 1 || ended[0].Outcome != tc.wantOutcome || ended[0].Code != "" {
				t.Fatalf("ended waits = %+v, want single %q with empty code", ended, tc.wantOutcome)
			}
			header, _, _ := strings.Cut(WaitEndedText(ended[0]), "\n")
			if header != tc.wantHeader {
				t.Fatalf("WaitEndedText header = %q, want %q", header, tc.wantHeader)
			}
			if again := takeEndedWaits(t, f.loop, parkSession); len(again) != 0 {
				t.Fatalf("wait delivered more than once: %+v", again)
			}
		})
	}
}

// What a running worker asks ends a parked program that waits for workers, and
// no other. The turn goes on with what the program did, also if the workers'
// batch has closed or the turn that parked was told of the wake.
func TestAWorkersQuestionEndsOnlyAProgramThatWaitsForWorkers(t *testing.T) {
	const partial = `{"program_id":"program-1","state":"interrupted","status":130}`
	late := map[string]func(*parkFixture){
		"new": func(*parkFixture) {},
		"closed batch": func(f *parkFixture) {
			deps := loopDepsSnapshotForTest(f.loop)
			deps.WorkflowSource = workflowFixturePorts(closedBatchLoopWF(3))
			f.loop.SetDeps(deps)
		},
		"told": func(f *parkFixture) {
			f.loop.Observations.promptWorkflow.Store(parkSession, observedWorkflow{sequence: 2})
		},
	}
	for _, wake := range []anchor.ID{anchor.WorkerMessageReceived, anchor.WorkerRoundNotice, anchor.WorkerPrerequisiteBlocked} {
		for _, onWorkers := range []bool{true, false} {
			for _, running := range []string{"job-1", "job-2"} {
				for state, arrange := range late {
					f := newParkFixture(t)
					f.workers, f.onWorkers = runningStandalone(running), onWorkers
					call := f.park(t, "program-1", partial)
					arrange(f)
					f.loop.Nudges.deliverNudge(t.Context(), parkSession, pendingLoopWake{
						wake: wake, legID: "job-1", seq: 1, env: anchor.Envelope{BatchSeq: 1, BatchSeqSet: true},
					})
					f.loop.Turns.WaitForAsyncTurns(t.Context())
					status, winner := f.lease(t, call.parked.LeaseID())
					if !onWorkers || running != "job-1" {
						if status != "armed" || len(f.resumed) != 0 {
							t.Errorf("%s, %s, on workers %t, running %s: lease %s, %d resumed", wake, state, onWorkers, running, status, len(f.resumed))
						}
						continue
					}
					if status != "resolved" || winner.Outcome != awaitstore.OutcomeInterrupted || winner.Report != partial || len(f.resumed) != 1 {
						t.Errorf("%s, %s: lease %s winner %+v, %d resumed", wake, state, status, winner, len(f.resumed))
					}
				}
			}
		}
	}
}
