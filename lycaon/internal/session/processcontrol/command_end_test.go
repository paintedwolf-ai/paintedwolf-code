package processcontrol

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

// beforeRead runs an operation once, just before a read whose text contains text.
type beforeRead struct {
	db.Handle
	text      string
	operation func()
}

func (b *beforeRead) reads(query string) {
	if operation := b.operation; operation != nil && strings.Contains(query, b.text) {
		b.operation = nil
		operation()
	}
}

func (b *beforeRead) DataDir() string { return db.DataDir(b.Handle) }

func (b *beforeRead) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	b.reads(query)
	return b.Handle.QueryContext(ctx, query, args...)
}

func (b *beforeRead) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	b.reads(query)
	return b.Handle.QueryRowContext(ctx, query, args...)
}

// commandEndFixture is a chat with the engine's own waits and watches.
type commandEndFixture struct {
	*completionFixture
	t       *testing.T
	service *Service
	reads   *beforeRead
	faults  *testdbfixture.FailOnce
	waits   *awaitstore.Store
	watches *watch.Store
	loop    *loopwake.LoopEngine
	resumed []loopwake.WaitDelivery
	// shown is what the next turn opened with.
	shown []string
}

func newCommandEndFixture(t *testing.T) *commandEndFixture {
	t.Helper()
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	database := testdbfixture.Open(t, "command-ends.db")
	testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)
	f := &commandEndFixture{completionFixture: &completionFixture{}, t: t, reads: &beforeRead{Handle: database}}
	f.faults = &testdbfixture.FailOnce{Handle: f.reads}
	f.waits = &awaitstore.Store{DB: f.faults}
	f.watches = watch.NewStore(f.faults, nil, func(context.Context, watch.Registration) (bool, watch.AuthorityReason, error) { return true, "", nil })
	f.service = New(f.faults, f, f, f, f)
	f.service.SetWatches(f.watches)
	f.loop = loopwake.NewLoopEngine()
	f.loop.Subscriptions.SetWaitStore(f.waits)
	f.loop.Subscriptions.SetWatchStore(f.watches)
	f.loop.SetDeps(loopwake.LoopDeps{
		IsCoordinatorSession: func(context.Context, *api.Session) bool { return true },
		GetSession:           f.Get,
		Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
			return settings.DefaultSessionLimits(), nil
		},
		ParentWorkerReading: func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
			return workeroutcomes.ParentReading{Known: true}, nil
		},
		QueueInform: f.Emit,
		RunPrompt: func(context.Context, loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			return &promptresult.Result{}, nil
		},
		RunWaitResume: func(_ context.Context, _ string, delivery loopwake.WaitDelivery) (*promptresult.Result, error) {
			if err := delivery.Admitted(); err != nil {
				return nil, err
			}
			f.resumed = append(f.resumed, delivery)
			return &promptresult.Result{}, nil
		},
	})
	f.service.SetLoop(f.loop.Waits, f.loop.Nudges)
	t.Cleanup(func() { f.loop.ForgetSession(context.Background(), "session") })
	return f
}

// waitOnCommand waits for one of the handles to end, or for any command without them.
func (f *commandEndFixture) waitOnCommand(handles ...string) {
	f.t.Helper()
	condition := awaitstore.Condition{Kind: string(loopwake.WaitTriggerProcessDone), Handles: handles}
	_, err := f.waits.Arm(f.t.Context(), awaitstore.Lease{
		SessionID: "session", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "wait", Conditions: []awaitstore.Condition{condition},
	})
	testutil.FailErr(f.t, "arm the wait", err)
	f.loop.Waits.EnterSleep(f.t.Context(), "session", time.Now().Add(time.Hour), "wait", []loopwake.WaitTrigger{loopwake.WaitTriggerProcessDone},
		handles, loopwake.SleepMoverHost, loopwake.SleepHoldExplicitWait)
}

func (f *commandEndFixture) watchCommand() {
	f.t.Helper()
	_, err := f.watches.Register(f.t.Context(), watch.RegisterRequest{
		Owner: watch.ScopeOwner(testdbseed.DefaultProjectID, "session", ""), InvocationID: "watch",
		Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"command-1"}}},
	})
	testutil.FailErr(f.t, "watch the command", err)
}

func (f *commandEndFixture) commandEnds() {
	f.service.HandleCommandCompletion(f.t.Context(), bgprocess.Completion{
		SessionID: "session", Handle: "command-1", RunID: "run-1", OriginTool: "command",
		TerminationReason: bgprocess.TerminationExited, FinishedAt: time.Now(), Tail: "all done",
	})
	f.settle()
}

// settle joins what started and lets the engine's passes ask for the rest.
func (f *commandEndFixture) settle() {
	for range 4 {
		f.loop.Turns.WaitForAsyncTurns(f.t.Context())
		f.loop.Subscriptions.AskAgain(f.t.Context())
	}
	f.loop.Turns.WaitForAsyncTurns(f.t.Context())
}

// told is how often the chat gets the command's report.
func (f *commandEndFixture) told() int {
	told := 0
	for _, delivery := range f.resumed {
		if strings.Contains(delivery.Condition.Report, "all done") {
			told++
		}
	}
	for i, id := range f.emitted {
		if id == anchor.ProcessFinished && strings.Contains(f.envelopes[i].CommandCompletionDigest, "all done") {
			told++
		}
	}
	for _, report := range f.shown {
		if strings.Contains(report, "all done") {
			told++
		}
	}
	return told
}

// The chat has a command's end once, whichever access to the store fails while
// it is told and whether or not a watch hears of it as well.
func TestAChatHasACommandsEndOnceWhicheverStepFails(t *testing.T) {
	for _, waiting := range []bool{true, false} {
		for _, watched := range []bool{false, true} {
			if watched && !waiting {
				// Only the watch tells it then.
				continue
			}
			t.Run(fmt.Sprintf("waiting=%t/watched=%t", waiting, watched), func(t *testing.T) {
				for nth := 0; ; nth++ {
					f := newCommandEndFixture(t)
					if watched {
						f.watchCommand()
					}
					if waiting {
						f.waitOnCommand("command-1")
					}
					f.faults.ArmAny(nth)
					f.commandEnds()
					failed := f.faults.Fired()
					f.faults.Disarm()
					f.settle()
					if told := f.told(); told != 1 {
						t.Errorf("with step %d failing the chat was told %d times: resumed %+v, notices %v", nth, told, f.resumed, f.emitted)
					}
					if nth > 0 && !failed {
						return
					}
				}
			})
		}
	}
}

// A command's end that a wait has taken ends no later wait, also when the
// watches could not take it at first.
func TestATakenCommandsEndEndsNoLaterWait(t *testing.T) {
	f := newCommandEndFixture(t)
	f.watchCommand()
	f.waitOnCommand("command-1")
	_, err := f.faults.ExecContext(t.Context(), `CREATE TRIGGER refuse BEFORE INSERT ON watch_matches BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	testutil.FailErr(t, "refuse the watch's match", err)
	f.commandEnds()
	_, err = f.faults.ExecContext(t.Context(), `DROP TRIGGER refuse`)
	testutil.FailErr(t, "take the watch's match", err)
	f.waitOnCommand()
	f.settle()
	if _, waits, err := f.waits.ForSession(t.Context(), "session"); err != nil || !waits || f.told() != 1 {
		t.Fatalf("the chat was told %d times and waits %t (%v): resumed %+v, notices %v", f.told(), waits, err, f.resumed, f.emitted)
	}
}

// A wait that ends before it took the command's end leaves it to the chat's next turn.
func TestACommandsEndOutlivesTheWaitThatWasToTakeIt(t *testing.T) {
	for _, read := range []string{"FROM watch_registrations", "FROM wait_leases"} {
		t.Run(read, func(t *testing.T) {
			f := newCommandEndFixture(t)
			f.waitOnCommand("command-1")
			f.reads.text = read
			f.reads.operation = func() { f.loop.Waits.StopSleep(t.Context(), "session") }
			f.commandEnds()
			if f.reads.operation != nil {
				t.Fatal("the chat was not stopped while the command's end was told")
			}
			err := f.loop.Deliveries.DeliverEndedWaits(t.Context(), "session", func(ended loopwake.EndedWait) error {
				f.shown = append(f.shown, ended.Condition.Report)
				return nil
			})
			testutil.FailErr(t, "open the next turn", err)
			if told := f.told(); told != 1 {
				t.Fatalf("the chat was told %d times: resumed %+v, notices %v, next turn %v", told, f.resumed, f.emitted, f.shown)
			}
		})
	}
}

// Exit code 0 alone does not make a command that was stopped or timed out a success.
func TestACommandsOutcomeIsItsRecordedEnd(t *testing.T) {
	for reason, want := range map[bgprocess.TerminationReason]awaitstore.Outcome{
		bgprocess.TerminationExited:         awaitstore.OutcomeSatisfied,
		bgprocess.TerminationStoppedByUser:  awaitstore.OutcomeFailed,
		bgprocess.TerminationStoppedByAgent: awaitstore.OutcomeFailed,
		bgprocess.TerminationTimedOut:       awaitstore.OutcomeFailed,
	} {
		t.Run(string(reason), func(t *testing.T) {
			f := newCommandEndFixture(t)
			f.service.HandleCommandCompletion(t.Context(), bgprocess.Completion{
				SessionID: "session", Handle: "command-1", RunID: "run-1", OriginTool: "command", TerminationReason: reason, FinishedAt: time.Now(),
			})
			fact, found, err := f.service.ProcessCompletion(t.Context(), "session", "command-1")
			testutil.FailErr(t, "read the command's end", err)
			if !found || fact.Outcome != want {
				t.Fatalf("the end is recorded as %+v, found %t", fact, found)
			}
		})
	}
}

func TestTheFirstCommandEndedSinceATimeIsRead(t *testing.T) {
	f := newCommandEndFixture(t)
	armed := time.Now()
	for i, handle := range []string{"before", "first", "second"} {
		f.service.HandleCommandCompletion(t.Context(), bgprocess.Completion{
			SessionID: "session", Handle: handle, RunID: handle, OriginTool: "command",
			TerminationReason: bgprocess.TerminationExited, FinishedAt: armed.Add(time.Duration(i-1) * time.Second),
		})
	}
	handle, report, ended, err := f.service.EndedSince(t.Context(), "session", armed)
	testutil.FailErr(t, "read what ended", err)
	if !ended || handle != "first" || !strings.Contains(report, "first") {
		t.Fatalf("read %q with %q, ended %t", handle, report, ended)
	}
	if _, _, ended, err := f.service.EndedSince(t.Context(), "session", armed.Add(time.Hour)); ended || err != nil {
		t.Fatalf("a command ended in the future: %t, %v", ended, err)
	}
}
