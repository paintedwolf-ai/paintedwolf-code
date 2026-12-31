package turnadmission

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// chatsByID holds a chat for every id.
type chatsByID struct{}

func (chatsByID) Get(_ context.Context, id string) (*api.Session, error) {
	return &api.Session{ID: id}, nil
}

func TestRunLockedClassifiesCancellationBeforeReporting(t *testing.T) {
	cleanup := errors.New("cleanup failed")
	for _, tc := range []struct {
		name     string
		stop     string
		runErr   error
		wantStop bool
	}{
		{name: "active stop", stop: "active", runErr: context.Canceled, wantStop: true},
		{name: "finished stop", stop: "finished", runErr: context.Canceled, wantStop: true},
		{name: "wrapped cancellation", stop: "finished", runErr: fmt.Errorf("provider: %w", context.Canceled), wantStop: true},
		{name: "joined cancellations", stop: "active", runErr: errors.Join(context.Canceled, context.Canceled), wantStop: true},
		{name: "unexpected cancellation", runErr: context.Canceled},
		{name: "another session stopped", stop: "other", runErr: context.Canceled},
		{name: "joined cleanup failure", stop: "active", runErr: errors.Join(context.Canceled, cleanup)},
		{name: "wrapped joined cleanup", stop: "finished", runErr: fmt.Errorf("provider: %w", errors.Join(context.Canceled, cleanup))},
		{name: "deadline", stop: "active", runErr: context.DeadlineExceeded},
		{name: "provider failure", stop: "active", runErr: cleanup},
		{name: "completed result", stop: "finished"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate := lifecycle.New(chatsByID{})
			turns := &recordingTurns{}
			settlement := &recordingSettlement{}
			service := &Service{Gate: gate, Workspace: readyWorkspace{}, Turns: turns, Settlement: settlement}
			service.Runner = promptRunner(func() (*promptresult.Result, error) {
				if tc.stop != "" {
					id := "session"
					if tc.stop == "other" {
						id = "other"
					}
					flight, _ := gate.Begin(id)
					if tc.stop == "finished" {
						gate.Finish(id, flight, nil)
					}
				}
				return nil, tc.runErr
			})
			var locks promptstate.MutexRegistry
			lock := locks.Acquire("session")
			lock.Lock()
			turn, err := gate.Capture(t.Context(), "session")
			testutil.FailErr(t, "capture the turn", err)
			_, got := service.RunLocked(t.Context(), turn, "session", promptinput.Input{TurnKind: turnkind.User}, lock)
			if tc.wantStop {
				if !errors.Is(got, lifecycle.ErrStopping) || !errors.Is(turns.reported, lifecycle.ErrStopping) {
					t.Fatalf("stop classification: returned %v, reported %v", got, turns.reported)
				}
			} else if !errors.Is(got, tc.runErr) || !errors.Is(turns.reported, tc.runErr) {
				t.Fatalf("failure changed: returned %v, reported %v, want %v", got, turns.reported, tc.runErr)
			}
			wantDrain := tc.stop == "" || tc.stop == "other"
			if settlement.drained != wantDrain {
				t.Fatalf("drained = %v, want %v", settlement.drained, wantDrain)
			}
			probe := locks.Acquire("session")
			if !probe.TryLock() {
				t.Fatal("prompt lock was not released")
			}
			probe.Unlock()
		})
	}
}

// The settling of the chat may be left to the drain, so what waits for the chat
// is told after it.
func TestEndOfATurnIsReportedOnceTheChatIsSettled(t *testing.T) {
	settlement := &recordingSettlement{}
	gate := lifecycle.New(oneSession{})
	service := &Service{Gate: gate, Workspace: readyWorkspace{}, Turns: &recordingTurns{}, Settlement: settlement}
	service.Runner = promptRunner(func() (*promptresult.Result, error) { return nil, nil })
	var settled []bool
	service.sessionStore, service.submissionStore = oneSession{}, oneSession{}
	service.SetPromotion(func(context.Context, string) { settled = append(settled, settlement.drained) })
	var locks promptstate.MutexRegistry
	lock := locks.Acquire("session")
	lock.Lock()
	turn, err := gate.Capture(t.Context(), "session")
	testutil.FailErr(t, "capture the turn", err)
	_, err = service.RunLocked(t.Context(), turn, "session", promptinput.Input{TurnKind: turnkind.User}, lock)
	testutil.FailErr(t, "run the turn", err)
	if len(settled) == 0 || !settled[len(settled)-1] {
		t.Fatalf("reports with the chat settled = %v, want one after it", settled)
	}
}

type oneSession struct{}

func (oneSession) Get(_ context.Context, id string) (*api.Session, error) {
	return &api.Session{ID: id, ProjectID: "project"}, nil
}

func (oneSession) ListQueuedUserPromptSubmissions(context.Context, string) ([]store.PromptSubmission, error) {
	return nil, nil
}

type promptRunner func() (*promptresult.Result, error)

func (f promptRunner) Run(context.Context, string, promptinput.Input) (*promptresult.Result, error) {
	return f()
}

type readyWorkspace struct{}

func (readyWorkspace) CheckReady(context.Context, string) error { return nil }

type recordingTurns struct{ reported error }

func (r *recordingTurns) ReportFailure(_ context.Context, _ string, err error) error {
	r.reported = err
	return err
}
func (*recordingTurns) HostTurnBlocked(context.Context, string) bool { return false }

type recordingSettlement struct{ drained bool }

func (r *recordingSettlement) Drain(context.Context, string) error {
	r.drained = true
	return nil
}
