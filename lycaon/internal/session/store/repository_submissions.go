package store

import (
	"context"
	"database/sql"
)

// SubmissionRepository persists admitted prompt receipts and claims.
type SubmissionRepository interface {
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
	ListUnsettledUserPromptSubmissionIDs(ctx context.Context, sessionID string) ([]string, error)
	OpenedReceipts(ctx context.Context, sessionID, submissionID string) ([]string, error)
	PutPromptSubmission(ctx context.Context, in PromptSubmission) (*PromptSubmission, bool, error)
	QueueHeld(ctx context.Context, sessionID string) (bool, error)
	ReleaseQueueForSend(ctx context.Context, sessionID string, updates []PromptSubmissionInputUpdate) (bool, error)
	ReturnStoppedPromptSubmissions(ctx context.Context, sessionID string, holds func(inputJSON string) bool) ([]string, error)
	SetQueueHold(ctx context.Context, sessionID string, hold bool) error
	SettleSentPromptsTx(ctx context.Context, tx *sql.Tx, ids []string) error
	RecoverPromptSubmissions(ctx context.Context) ([]string, error)
	UpdateQueuedPromptSubmissionInputs(
		ctx context.Context,
		updates []PromptSubmissionInputUpdate,
	) (bool, error)
}
