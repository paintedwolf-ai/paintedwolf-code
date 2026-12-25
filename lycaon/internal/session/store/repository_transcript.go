package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/pkg/api"
)

// ErrStalePromotionVersion is returned when durable transcript promotion
// observes a newer worker parent generation or progress document version inside
// the immediate SQLite writer transaction.
var ErrStalePromotionVersion = errors.New("stale worker generation or progress version at promotion")

// PromotionVersionGuard binds the expected durable worker parent generation and
// progress document version checked atomically inside the transcript promotion
// write transaction.
type PromotionVersionGuard struct {
	WorkerGeneration int64
	ProgressVersion  int64
	ProgressRootID   string
}

// MessageChange edits the stored message and reports whether to write it back.
// It runs inside the write transaction, so it must not use the database.
type MessageChange = func(msg *api.Message) (bool, error)

// TranscriptRepository persists canonical messages and their durable presentation metadata.
type TranscriptRepository interface {
	AppendDraftVersion(ctx context.Context, sessionID, slotID, body, outcomeCode string) (int, error)
	AppendMessages(ctx context.Context, id string, msgs ...api.Message) error
	AppendMessagesTx(ctx context.Context, tx *sql.Tx, id string, msgs ...api.Message) error
	AppendMessagesWith(ctx context.Context, id string, mutate func(*sql.Tx) ([]api.Message, error)) error
	AppendWorkerNotice(ctx context.Context, id string, msg api.Message, notice api.WorkerResultRef) (api.Message, error)
	ChangeMessage(ctx context.Context, sessionID, messageID string, change MessageChange) (api.Message, bool, error)
	CountDraftVersions(ctx context.Context, sessionID, slotID string) (int, error)
	GetMessage(ctx context.Context, sessionID, messageID string) (api.Message, error)
	GetMessages(ctx context.Context, id string) ([]api.Message, error)
	GetTranscriptPage(ctx context.Context, id string, q api.TranscriptPageQuery) (api.SessionTranscriptPage, error)
	GetWorkerJobMessages(ctx context.Context, sessionID, workerJobID string) ([]api.Message, error)
	LatestWorkerSummaries(ctx context.Context, sessionID string, jobIDs []string) (map[string]messageview.WorkerSummaryProjection, error)
	LastAssistantMessageContent(ctx context.Context, sessionID string) (string, error)
	LastTurnMessageContent(ctx context.Context, sessionID string) (string, error)
	ListDraftVersions(ctx context.Context, sessionID, slotID string) ([]api.DraftVersion, error)
	MaxMessageScreenGenerationInTree(ctx context.Context, rootSessionID string) (uint64, error)
	MessageIDsBelowScreenGeneration(ctx context.Context, sessionID string, generation uint64) ([]string, error)
	MessageOrigins(ctx context.Context, sessionID string, ids []string) (map[string]api.MessageOrigin, error)
	MessageEventsOutboxed() bool
	PatchLiveProjection(ctx context.Context, sessionID, messageID, content string, toolCalls []api.ToolCall) error
	PatchMessageNavigation(ctx context.Context, sessionID, messageID, contentHash string, expected, refs []api.NavigationReference) (api.Message, error)
	PatchMessageViewContext(ctx context.Context, sessionID, messageID string, view api.ViewContext) (api.Message, error)
	PrefixRevision(ctx context.Context, sessionID string, q PrefixRevisionQuery) (PrefixRevisionProof, error)
	PromoteMessageIfCurrent(ctx context.Context, sessionID, messageID string, change MessageChange, guard PromotionVersionGuard) (api.Message, bool, error)
	ReadMessageWindow(ctx context.Context, id string, window messageview.MessageWindow) ([]api.Message, error)
	ReadTranscriptSnapshot(ctx context.Context, id string, read func(TranscriptSnapshot) error) error
	ReadSourceTurn(ctx context.Context, id string, number int) (messageview.SourceTurn, error)
	RelocateBlueprintCardsTx(ctx context.Context, tx *sql.Tx, sessionID, from, to string) ([]api.Message, error)
	RescreenMessage(ctx context.Context, sessionID, messageID string, change MessageChange) (api.Message, bool, error)
	StampMessageScreenGeneration(ctx context.Context, sessionID, messageID string, generation uint64) error
	ToolResultMessageID(ctx context.Context, sessionID, toolCallID string) (string, error)
	UserIntentBefore(ctx context.Context, sessionID string, before time.Time) (time.Time, error)
}
