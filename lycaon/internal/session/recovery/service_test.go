package recovery

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestMalformedRecoveryIsNotStale(t *testing.T) {
	service := New(nil, nil, nil)
	for _, input := range []promptinput.Input{
		{},
		{Recovery: &api.PromptRecovery{Action: "unknown"}},
		{Recovery: &api.PromptRecovery{Action: "continue"}, ArtifactIDs: []string{"artifact"}},
	} {
		_, err := service.Prepare(t.Context(), "chat", input)
		if !errors.Is(err, ErrInvalid) || errors.Is(err, ErrStale) {
			t.Fatalf("invalid recovery = %v", err)
		}
	}
}

func TestStaleReasonSurvivesDiagnosticWrapping(t *testing.T) {
	for _, reason := range []Reason{TurnRunning, PromptPending, TurnCompleted, TurnMissing, TranscriptChanged, RetryHasProgress} {
		err := staleRecovery(reason, "display copy may change")
		var stale *StaleError
		if !errors.As(err, &stale) || !errors.Is(err, ErrStale) || stale.Reason != reason {
			t.Fatalf("structured reason lost: %v", err)
		}
	}
}

type recordedChat struct {
	outcome api.SessionIdleDisposition
	receipt store.PromptSubmissionStatus
}

func (c recordedChat) Get(context.Context, string) (*api.Session, error) {
	return &api.Session{ID: "chat", Status: api.SessionStatusIdle, IdleDisposition: c.outcome}, nil
}

func (c recordedChat) ReadExecutionState(context.Context, string) (store.ExecutionState, error) {
	return store.ExecutionState{Submissions: []store.ExecutionSubmission{{SessionID: "chat", Status: c.receipt}}}, nil
}

func (recordedChat) GetMessages(context.Context, string) ([]api.Message, error) {
	return []api.Message{{ID: "asked", Role: api.MessageRoleUser, Content: "Review main.go", Visibility: api.MessageVisibilityTranscript}}, nil
}

func (recordedChat) TurnReceipts(context.Context, string) ([]store.PromptSubmission, error) {
	return []store.PromptSubmission{{InputJSON: `{"turn_kind":"user","text":"Review main.go"}`}}, nil
}

// A chat offers Retry exactly when the outcome it records is not a completed
// turn, whatever its receipts say. Only a chat without a recorded outcome is
// judged by them, and a waiting prompt always comes first.
func TestTheRecordedOutcomeDecidesRecovery(t *testing.T) {
	ended := []api.SessionIdleDisposition{"", api.SessionIdleDispositionCompleted, api.SessionIdleDispositionTurnError, api.SessionIdleDispositionInterrupted, api.SessionIdleDispositionUserStopped}
	for _, outcome := range ended {
		for _, receipt := range store.AllPromptSubmissionStatusValues() {
			t.Run(fmt.Sprintf("%q/%s", outcome, receipt), func(t *testing.T) {
				var want Reason
				switch {
				case receipt == store.PromptSubmissionQueued || receipt == store.PromptSubmissionRunning:
					want = PromptPending
				case outcome == api.SessionIdleDispositionCompleted, outcome == "" && receipt == store.PromptSubmissionComplete:
					want = TurnCompleted
				}
				chat := recordedChat{outcome, receipt}
				_, err := New(chat, chat, chat).Prepare(t.Context(), "chat", promptinput.Input{Recovery: &api.PromptRecovery{Action: "retry", AfterMessageID: "asked"}})
				var got Reason
				var stale *StaleError
				if errors.As(err, &stale) {
					got = stale.Reason
				} else if err != nil {
					t.Fatal(err)
				}
				if got != want {
					t.Fatalf("refused with %q, want %q", got, want)
				}
			})
		}
	}
}
