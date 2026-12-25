package recovery

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/pkg/api"
)

type Sessions interface {
	Get(ctx context.Context, id string) (*api.Session, error)
	ReadExecutionState(ctx context.Context, root string) (store.ExecutionState, error)
}

type Transcript interface {
	GetMessages(ctx context.Context, id string) ([]api.Message, error)
}

type Submissions interface {
	TurnReceipts(ctx context.Context, id string) ([]store.PromptSubmission, error)
}
type Service struct {
	sessionStore    Sessions
	transcriptStore Transcript
	submissionStore Submissions
}

func New(sessionStore Sessions, transcriptStore Transcript, submissionStore Submissions) *Service {
	return &Service{sessionStore: sessionStore, transcriptStore: transcriptStore, submissionStore: submissionStore}
}

// ErrStale identifies recovery whose transcript premise no longer holds.
var ErrStale = errors.New("prompt recovery is stale")
var ErrInvalid = errors.New("invalid prompt recovery request")

type Reason string

const (
	TurnRunning       Reason = "turn_running"
	PromptPending     Reason = "prompt_pending"
	TurnCompleted     Reason = "turn_completed"
	TurnMissing       Reason = "turn_missing"
	TranscriptChanged Reason = "transcript_changed"
	RetryHasProgress  Reason = "retry_has_progress"
)

type StaleError struct {
	Reason  Reason
	Message string
}

func (e *StaleError) Error() string { return e.Message }
func (e *StaleError) Unwrap() error { return ErrStale }

func staleRecovery(reason Reason, message string) error {
	return &StaleError{Reason: reason, Message: message}
}

// Prepare binds the action to the interrupted turn and transcript.
func (m *Service) Prepare(ctx context.Context, sessionID string, in promptinput.Input) (promptinput.Input, error) {
	action := in.Recovery
	if action == nil || action.Action != "continue" && action.Action != "retry" {
		return in, fmt.Errorf("%w: action must be continue or retry", ErrInvalid)
	}
	if len(in.ArtifactIDs) != 0 || len(in.ContentParts) != 0 || in.SourceContext != nil {
		return in, fmt.Errorf("%w: recovery cannot add attachments, references, or source context", ErrInvalid)
	}
	state, err := m.sessionStore.ReadExecutionState(ctx, sessionID)
	if err != nil {
		return in, err
	}
	chat, err := m.sessionStore.Get(ctx, sessionID)
	if err != nil {
		return in, err
	}
	// The chat offers recovery for the outcome it states. A receipt speaks for
	// turns that ended before chats recorded one.
	recoverable := false
	switch chat.IdleDisposition {
	case api.SessionIdleDispositionTurnError, api.SessionIdleDispositionInterrupted, api.SessionIdleDispositionUserStopped:
		recoverable = true
	case api.SessionIdleDispositionCompleted:
	}
	for _, s := range state.Sessions {
		if s.ID == sessionID && s.Status == api.SessionStatusBusy {
			return in, staleRecovery(TurnRunning, "A turn is still running in this chat")
		}
	}
	for _, s := range state.Submissions {
		if s.SessionID != sessionID {
			continue
		}
		switch s.Status {
		case store.PromptSubmissionQueued, store.PromptSubmissionRunning:
			return in, staleRecovery(PromptPending, "Another prompt is already queued or running in this chat")
		case store.PromptSubmissionFailed, store.PromptSubmissionInterrupted, store.PromptSubmissionCanceled:
			if chat.IdleDisposition == "" {
				recoverable = true
			}
		case store.PromptSubmissionComplete:
			if chat.IdleDisposition == "" {
				return in, staleRecovery(TurnCompleted, "The last turn finished on its own; send a new message to carry on")
			}
		default:
			return in, fmt.Errorf("cannot recover prompt submission with status %q", s.Status)
		}
	}
	if !recoverable {
		return in, staleRecovery(TurnCompleted, "The last turn finished on its own; send a new message to carry on")
	}
	history, err := m.transcriptStore.GetMessages(ctx, sessionID)
	if err != nil {
		return in, err
	}
	// The client anchors on the last message it rendered. A host-written
	// internal trailer after the last visible message is the same point in
	// the conversation, so either id names the state the person saw.
	latest, latestVisible := "", ""
	for _, msg := range history {
		latest = msg.ID
		if !api.IsInternalTranscriptMessage(msg) {
			latestVisible = msg.ID
		}
	}
	boundary := api.UserIntentBoundary(history)
	if boundary == 0 {
		return in, staleRecovery(TurnMissing, "No turn has started in this chat")
	}
	if latestVisible == "" || (action.AfterMessageID != latest && action.AfterMessageID != latestVisible) {
		return in, staleRecovery(TranscriptChanged, "The chat has moved on since this notice; refresh it and choose again")
	}
	if action.Action == "retry" {
		for _, msg := range history[boundary:] {
			if msg.Role == api.MessageRoleAssistant || msg.Role == api.MessageRoleTool || len(msg.ToolCalls) != 0 {
				return in, staleRecovery(RetryHasProgress, "The interrupted turn already made progress; use Keep going instead of Retry")
			}
		}
		receipts, err := m.submissionStore.TurnReceipts(ctx, history[boundary-1].ID)
		if err != nil {
			return in, err
		}
		if in, err = askedInput(receipts); err != nil {
			return in, fmt.Errorf("decode interrupted request: %w", err)
		}
		in.TurnKind, in.Recovery = turnkind.Recovery, action
	} else {
		in.Text = "Keep going"
	}
	in.Continuation = true
	return in, nil
}

// askedInput restores what one turn asked, linked prompts as the one message
// they were sent as.
func askedInput(receipts []store.PromptSubmission) (promptinput.Input, error) {
	if len(receipts) == 1 {
		var in promptinput.Input
		err := in.ReadJournal(receipts[0].InputJSON)
		return in, err
	}
	linked := make([]promptinput.Input, len(receipts))
	for i := range receipts {
		in, err := promptinput.FromSubmission(&receipts[i])
		if err != nil {
			return promptinput.Input{}, err
		}
		linked[i] = in
	}
	return promptinput.Coalesce(linked), nil
}
