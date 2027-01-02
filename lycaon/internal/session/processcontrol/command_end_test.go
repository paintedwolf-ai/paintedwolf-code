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
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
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
	run     processruns.Run
	// shown are the stored messages that carry the command's report, by their ID.
	shown map[string]bool
}

func newCommandEndFixture(t *testing.T) *commandEndFixture {
	t.Helper()
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	database := testdbfixture.Open(t, "command-ends.db")
	testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)
	f := &commandEndFixture{completionFixture: &completionFixture{}, t: t, shown: map[string]bool{}, reads: &beforeRead{Handle: database}}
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
			if err := f.show(delivery.LeaseID, delivery.Condition); err != nil {
				return nil, err
			}
			return &promptresult.Result{}, nil
		},
	})
	f.service.SetLoop(f.loop.Waits, f.loop.Nudges)
	run, err := f.service.Runs.Start(t.Context(), processruns.Start{
		Handle: "command-1", SessionID: "session", ProjectID: testdbseed.DefaultProjectID, Mode: "background", Backgrounded: true,
		Command: "make", StartedAt: time.Now(),
	})
	testutil.FailErr(t, "record the command's start", err)
	f.run = run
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

// commandExits records that the command ended, before anything tells of it.
func (f *commandEndFixture) commandExits() {
	f.t.Helper()
	end := processruns.Exited(true)
	end.At = time.Now()
	_, err := f.service.Runs.End(f.t.Context(), f.run, end)
	testutil.FailErr(f.t, "record the command's end", err)
}

func (f *commandEndFixture) watchCommand() {
	f.t.Helper()
	_, err := f.watches.Register(f.t.Context(), watch.RegisterRequest{
		Owner: watch.ScopeOwner(testdbseed.DefaultProjectID, "session", ""), InvocationID: "watch",
		Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"command-1"}}},
	})
	testutil.FailErr(f.t, "watch the command", err)
}

// commandEnds reports the end of the command, which the host has recorded.
func (f *commandEndFixture) commandEnds() {
	f.t.Helper()
	f.service.HandleCommandCompletion(f.t.Context(), bgprocess.Completion{
		SessionID: "session", Handle: "command-1", Attempt: f.run.Attempt, RunID: "run-1", OriginTool: "command",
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

// show stores a message with a wait's end, as the turn that opens with it does: once
// for its ID, whoever brings it.
func (f *commandEndFixture) show(messageID string, ended awaitstore.Condition) error {
	tx, err := f.faults.BeginTx(f.t.Context(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // does nothing after the commit
	if _, err = owedresults.CloseSourcesTx(f.t.Context(), tx, "session", messageID, loopwake.WaitShows(ended)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if strings.Contains(ended.Report, "all done") {
		f.shown[messageID] = true
	}
	return nil
}

// told is how often the chat gets the command's report: in the messages it has,
// and in the next turn for as long as it is owed.
func (f *commandEndFixture) told() int {
	f.t.Helper()
	owed, err := owedresults.Open(f.t.Context(), f.faults, "session")
	testutil.FailErr(f.t, "read what the chat is owed", err)
	return len(f.shown) + len(owed)
}

// The chat has a command's end once, whichever access to the store fails while
// it is told and whether or not a watch hears of it as well.
func TestAChatHasACommandsEndOnceWhicheverStepFails(t *testing.T) {
	for _, waiting := range []bool{true, false} {
		for _, watched := range []bool{false, true} {
			t.Run(fmt.Sprintf("waiting=%t/watched=%t", waiting, watched), func(t *testing.T) {
				for nth := 0; ; nth++ {
					f := newCommandEndFixture(t)
					if watched {
						f.watchCommand()
					}
					if waiting {
						f.waitOnCommand("command-1")
					}
					f.commandExits()
					f.faults.ArmAny(nth)
					f.commandEnds()
					failed := f.faults.Fired()
					f.faults.Disarm()
					f.settle()
					if told := f.told(); told != 1 {
						t.Errorf("with step %d failing the chat was told %d times", nth, told)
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
	f.commandExits()
	f.commandEnds()
	_, err = f.faults.ExecContext(t.Context(), `DROP TRIGGER refuse`)
	testutil.FailErr(t, "take the watch's match", err)
	f.waitOnCommand()
	f.settle()
	if _, waits, err := f.waits.ForSession(t.Context(), "session"); err != nil || !waits || f.told() != 1 {
		t.Fatalf("the chat was told %d times and waits %t (%v)", f.told(), waits, err)
	}
}

// A wait that ends before it took the command's end leaves it to the chat's next turn.
func TestACommandsEndOutlivesTheWaitThatWasToTakeIt(t *testing.T) {
	for _, read := range []string{"FROM watch_registrations", "FROM wait_leases"} {
		t.Run(read, func(t *testing.T) {
			f := newCommandEndFixture(t)
			f.waitOnCommand("command-1")
			f.commandExits()
			f.reads.text = read
			f.reads.operation = func() { f.loop.Waits.StopSleep(t.Context(), "session") }
			f.commandEnds()
			if f.reads.operation != nil {
				t.Fatal("the chat was not stopped while the command's end was told")
			}
			err := f.loop.Deliveries.DeliverEndedWaits(t.Context(), "session", func(ended loopwake.EndedWait) error {
				testutil.FailErr(t, "store the turn's message", f.show(ended.MessageID, ended.Condition))
				return nil
			})
			testutil.FailErr(t, "open the next turn", err)
			if told := f.told(); told != 1 {
				t.Fatalf("the chat was told %d times", told)
			}
		})
	}
}

// Exit code 0 alone does not make a command that was stopped or timed out a success.
func TestACommandsOutcomeIsItsRecordedEnd(t *testing.T) {
	outcomes := map[bgprocess.TerminationReason]awaitstore.Outcome{
		bgprocess.TerminationExited:          awaitstore.OutcomeSatisfied,
		bgprocess.TerminationTimedOut:        awaitstore.OutcomeFailed,
		bgprocess.TerminationStopped:         awaitstore.OutcomeStopped,
		bgprocess.TerminationStoppedByUser:   awaitstore.OutcomeStopped,
		bgprocess.TerminationStoppedByAgent:  awaitstore.OutcomeStopped,
		bgprocess.TerminationRootDetached:    awaitstore.OutcomeStopped,
		bgprocess.TerminationAppQuit:         awaitstore.OutcomeStopped,
		bgprocess.TerminationChatDeleted:     awaitstore.OutcomeStopped,
		bgprocess.TerminationProjectDeleted:  awaitstore.OutcomeStopped,
		bgprocess.TerminationWorkerCompleted: awaitstore.OutcomeStopped,
		bgprocess.TerminationWorkerCancelled: awaitstore.OutcomeStopped,
	}
	reasons, err := enumvalues.Of[bgprocess.TerminationReason]()
	testutil.FailErr(t, "list the reasons a command ends", err)
	for _, reason := range reasons {
		t.Run(string(reason), func(t *testing.T) {
			want, decided := outcomes[reason]
			if !decided {
				t.Fatalf("nobody decided what %s says about the command", reason)
			}
			if !reason.DeliversToSession() {
				if got := endOutcome(bgprocess.Completion{TerminationReason: reason}); got != want {
					t.Fatalf("outcome = %s, want %s", got, want)
				}
				return
			}
			f := newCommandEndFixture(t)
			f.service.HandleCommandCompletion(t.Context(), bgprocess.Completion{
				SessionID: "session", Handle: "command-1", Attempt: f.run.Attempt, RunID: "run-1", OriginTool: "command", TerminationReason: reason, FinishedAt: time.Now(),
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

// A wait inside a command reads the report of the newest run of a handle. It
// learns that the host holds no output when nothing stored a report.
func TestTheLastEndOfAHandleCarriesItsReport(t *testing.T) {
	f := newCommandEndFixture(t)
	f.commandExits()
	bare, err := f.service.LastEnd(t.Context(), "session", "command-1")
	testutil.FailErr(t, "read an end without a report", err)
	if bare.WithOutput || bare.Report != bare.Line || bare.Line == "" {
		t.Fatalf("end without a report = %+v, want its line alone", bare)
	}
	f.commandEnds()
	told, err := f.service.LastEnd(t.Context(), "session", "command-1")
	testutil.FailErr(t, "read the reported end", err)
	if !told.WithOutput || !strings.Contains(told.Report, "all done") || told.Line != bare.Line {
		t.Fatalf("reported end = %+v, want the command's output", told)
	}
}
