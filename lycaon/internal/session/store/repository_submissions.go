package store

import (
	"context"
	"database/sql"

	"github.com/lycaon/lycaon/pkg/api"
)

// QueueHoldState is the stored pause and per-window arranging holds for a session's queue.
type QueueHoldState struct {
	Paused           bool
	ArrangingClients []string
}

// Held reports whether either the pause or any window's arranging hold suppresses draining.
func (h QueueHoldState) Held() bool { return h.Paused || len(h.ArrangingClients) > 0 }

// SubmissionRepository persists admitted prompt receipts and claims.
type SubmissionRepository interface {
	ApplyModeAndQueuedPromptSubmissionInputs(
		ctx context.Context,
		sessionID string,
		mode *api.SessionMode,
		updates []PromptSubmissionInputUpdate,
	) (bool, error)
	CancelQueuedPromptSubmissions(ctx context.Context, ids []string) error
	CancelQueuedPromptSubmissionsInSession(ctx context.Context, sessionID string, ids []string) (bool, error)
	ClaimPromptSubmission(ctx context.Context, id string) (*PromptSubmission, bool, error)
	ClaimPromptSubmissions(ctx context.Context, ids []string) ([]PromptSubmission, bool, error)
	FailRefusedPromptsTx(ctx context.Context, tx *sql.Tx, ids []string, failure PromptSubmissionFailure) error
	FinishPromptSubmission(ctx context.Context, id, claimToken string, status PromptSubmissionStatus, resultJSON string, failure PromptSubmissionFailure) error
	GetPromptSubmission(ctx context.Context, id string) (*PromptSubmission, error)
	InterruptPromptSubmissionsBySession(ctx context.Context, sessionID string) error
	InterruptRunningPromptSubmissionsBySession(ctx context.Context, sessionID string) error
	ListQueuedUserPromptSubmissions(ctx context.Context, sessionID string) ([]PromptSubmission, error)
	ListRunnablePromptSubmissions(ctx context.Context, sessionID string) ([]PromptSubmission, error)
	ListUnsettledUserPromptSubmissionIDs(ctx context.Context, sessionID string) ([]string, error)
	OpenedReceipts(ctx context.Context, sessionID, submissionID string) ([]string, error)
	PutPromptSubmission(ctx context.Context, in PromptSubmission) (*PromptSubmission, bool, error)
	QueueHold(ctx context.Context, sessionID string) (QueueHoldState, error)
	ReleaseQueueForSend(ctx context.Context, sessionID string, mode *api.SessionMode, updates []PromptSubmissionInputUpdate) (bool, error)
	ReturnStoppedPromptSubmissions(ctx context.Context, sessionID string, holds func(inputJSON string) bool) ([]string, error)
	SetQueueArranging(ctx context.Context, sessionID, clientID string, arranging bool) error
	SetQueueHold(ctx context.Context, sessionID string, hold bool) error
	TurnReceipts(ctx context.Context, id string) ([]PromptSubmission, error)
	SettleSentPromptsTx(ctx context.Context, tx *sql.Tx, ids []string) error
	RecoverPromptSubmissions(ctx context.Context) ([]QueuedPrompt, error)
	UpdateQueuedPromptSubmissionInputs(
		ctx context.Context,
		updates []PromptSubmissionInputUpdate,
	) (bool, error)
}
