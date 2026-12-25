package recovery

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubSessions struct {
	session *api.Session
	state   store.ExecutionState
}

func (s stubSessions) Get(context.Context, string) (*api.Session, error) { return s.session, nil }
func (s stubSessions) ReadExecutionState(context.Context, string) (store.ExecutionState, error) {
	return s.state, nil
}

type stubTranscript struct{ messages []api.Message }

func (s stubTranscript) GetMessages(context.Context, string) ([]api.Message, error) {
	return s.messages, nil
}

type stubSubmissions struct{ receipts []store.PromptSubmission }

func (s stubSubmissions) TurnReceipts(context.Context, string) ([]store.PromptSubmission, error) {
	return s.receipts, nil
}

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

func TestRecordedIdleDispositionOverridesTerminalSubmissionReceipts(t *testing.T) {
	const chatID = "chat-1"
	const msgID = "msg-1"
	history := []api.Message{{
		ID:         msgID,
		Role:       api.MessageRoleUser,
		Content:    "Review main.go",
		Visibility: api.MessageVisibilityTranscript,
	}}
	in := promptinput.Input{
		Recovery: &api.PromptRecovery{Action: "retry", AfterMessageID: msgID},
	}

	t.Run("completed chat refuses recovery despite failed submission", func(t *testing.T) {
		svc := New(
			stubSessions{
				session: &api.Session{ID: chatID, Status: api.SessionStatusIdle, IdleDisposition: api.SessionIdleDispositionCompleted},
				state: store.ExecutionState{
					Submissions: []store.ExecutionSubmission{{SessionID: chatID, Status: store.PromptSubmissionFailed}},
				},
			},
			stubTranscript{messages: history},
			stubSubmissions{receipts: []store.PromptSubmission{{InputJSON: `{"turn_kind":"user","text":"Review main.go"}`}}},
		)
		_, err := svc.Prepare(t.Context(), chatID, in)
		var stale *StaleError
		if !errors.As(err, &stale) || stale.Reason != TurnCompleted {
			t.Fatalf("completed chat with failed submission = %v, want stale %q", err, TurnCompleted)
		}
	})

	t.Run("failed chat allows recovery despite complete submission", func(t *testing.T) {
		svc := New(
			stubSessions{
				session: &api.Session{ID: chatID, Status: api.SessionStatusIdle, IdleDisposition: api.SessionIdleDispositionTurnError},
				state: store.ExecutionState{
					Submissions: []store.ExecutionSubmission{{SessionID: chatID, Status: store.PromptSubmissionComplete}},
				},
			},
			stubTranscript{messages: history},
			stubSubmissions{receipts: []store.PromptSubmission{{InputJSON: `{"turn_kind":"user","text":"Review main.go"}`}}},
		)
		prepared, err := svc.Prepare(t.Context(), chatID, in)
		if err != nil {
			t.Fatalf("failed chat with complete submission = %v, want prepared retry", err)
		}
		if prepared.Text != "Review main.go" {
			t.Fatalf("prepared retry text = %q, want original prompt", prepared.Text)
		}
	})

	t.Run("queued submission still blocks recovery when chat states turn error", func(t *testing.T) {
		svc := New(
			stubSessions{
				session: &api.Session{ID: chatID, Status: api.SessionStatusIdle, IdleDisposition: api.SessionIdleDispositionTurnError},
				state: store.ExecutionState{
					Submissions: []store.ExecutionSubmission{{SessionID: chatID, Status: store.PromptSubmissionQueued}},
				},
			},
			stubTranscript{messages: history},
			stubSubmissions{receipts: []store.PromptSubmission{{InputJSON: `{"turn_kind":"user","text":"Review main.go"}`}}},
		)
		_, err := svc.Prepare(t.Context(), chatID, in)
		var stale *StaleError
		if !errors.As(err, &stale) || stale.Reason != PromptPending {
			t.Fatalf("queued submission = %v, want stale %q", err, PromptPending)
		}
	})
}
