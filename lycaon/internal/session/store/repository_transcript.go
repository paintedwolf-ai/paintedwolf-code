package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/search"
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

// GuardedMessagePromoter promotes a provisional message to the transcript only
// if the observed worker parent generation and progress document version still
// match inside the same immediate SQLite write transaction.
type GuardedMessagePromoter interface {
	PromoteMessageIfCurrent(ctx context.Context, sessionID, messageID string, msg api.Message, guard PromotionVersionGuard) (api.Message, error)
}

// TranscriptRepository persists canonical messages and their durable presentation metadata.
type TranscriptRepository interface {
	AppendDraftVersion(ctx context.Context, sessionID, slotID, body, outcomeCode string) (int, error)
	AppendMessages(ctx context.Context, id string, msgs ...api.Message) error
	AppendMessagesTx(ctx context.Context, tx *sql.Tx, id string, msgs ...api.Message) error
	AppendMessagesWith(ctx context.Context, id string, mutate func(*sql.Tx) ([]api.Message, error)) error
	AppendWorkerNotice(ctx context.Context, id string, msg api.Message, notice api.WorkerResultRef) (api.Message, error)
	CountDraftVersions(ctx context.Context, sessionID, slotID string) (int, error)
	GetMessage(ctx context.Context, sessionID, messageID string) (api.Message, error)
	GetMessages(ctx context.Context, id string) ([]api.Message, error)
	GetTranscriptPage(ctx context.Context, id string, q api.TranscriptPageQuery) (api.SessionTranscriptPage, error)
	GetWorkerJobMessages(ctx context.Context, sessionID, workerJobID string) ([]api.Message, error)
	LatestWorkerSummaries(ctx context.Context, sessionID string, jobIDs []string) (map[string]messageview.WorkerSummaryProjection, error)
	UndeliveredDecisions(ctx context.Context, sessionID string) ([]WaitingDecision, error)
	LastAssistantMessageContent(ctx context.Context, sessionID string) (string, error)
	LastTurnMessageContent(ctx context.Context, sessionID string) (string, error)
	ListDraftVersions(ctx context.Context, sessionID, slotID string) ([]api.DraftVersion, error)
	MaxMessageScreenGenerationInTree(ctx context.Context, rootSessionID string) (uint64, error)
	MessageIDsBelowScreenGeneration(ctx context.Context, sessionID string, generation uint64) ([]string, error)
	MessageOrigins(ctx context.Context, sessionID string, ids []string) (map[string]api.MessageOrigin, error)
	MessageEventsOutboxed() bool
	PatchMessageNavigation(ctx context.Context, sessionID, messageID, contentHash string, expected, refs []api.NavigationReference) (api.Message, error)
	PatchMessageViewContext(ctx context.Context, sessionID, messageID string, view api.ViewContext) (api.Message, error)
	PrefixRevision(ctx context.Context, sessionID string, q PrefixRevisionQuery) (PrefixRevisionProof, error)
	ReadMessageWindow(ctx context.Context, id string, window messageview.MessageWindow) ([]api.Message, error)
	ReadTranscriptSnapshot(ctx context.Context, id string, read func(TranscriptSnapshot) error) error
	ReadSourceTurn(ctx context.Context, id string, number int) (messageview.SourceTurn, error)
	ReplaceScreenedMessage(ctx context.Context, sessionID, messageID string, msg api.Message) (api.Message, error)
	ReplaceScreenedMessageIfCurrent(ctx context.Context, sessionID, messageID string, msg api.Message) (api.Message, error)
	StampMessageScreenGeneration(ctx context.Context, sessionID, messageID string, generation uint64) error
	ToolResultMessageID(ctx context.Context, sessionID, toolCallID string) (string, error)
	HoldsToolCall(ctx context.Context, sessionID, toolCallID string) (bool, error)
	UpdateMessage(ctx context.Context, sessionID, messageID string, msg api.Message) (api.Message, error)
	UserIntentBefore(ctx context.Context, sessionID string, before time.Time) (time.Time, error)
}

// ShowFurtherDecisionTx updates the human view and its search entries in the
// decision transaction. The original result stays fixed for model requests.
func ShowFurtherDecisionTx(ctx context.Context, tx *sql.Tx, sessionID, id string, decision *api.CheckpointDecisionMeta) error {
	q := db.New(tx)
	msg, err := readMessageByIDTx(ctx, q, sessionID, id)
	if err != nil {
		return err
	}
	if msg.Role != api.MessageRoleTool || msg.ToolResult == nil {
		return fmt.Errorf("invalid tool result on message %s", id)
	}
	projectID, err := q.GetSessionProjectID(ctx, sessionID)
	if err != nil {
		return err
	}
	msg.ToolResult.AddFurtherDecision(decision)
	updated, err := json.Marshal(msg.ToolResult)
	if err != nil {
		return err
	}
	if err := q.UpdateMessageToolResult(ctx, db.UpdateMessageToolResultParams{
		ToolResultJson: db.NullString(string(updated)), ID: id, SessionID: sessionID,
	}); err != nil {
		return err
	}
	return search.SyncMessageWriteThrough(ctx, tx, projectID, sessionID, msg)
}

// A stale rewrite can already carry a later decision than the original one.
func carryCheckpointDecisions(msg *api.Message, raw string) error {
	if msg.ToolResult == nil || raw == "" {
		return nil
	}
	var stored api.ToolResult
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return fmt.Errorf("read recorded decisions: %w", err)
	}
	result := *msg.ToolResult
	result.CheckpointDecision = stored.CheckpointDecision
	result.RecordedDecision = stored.RecordedDecision
	result.FurtherDecision = stored.FurtherDecision
	msg.ToolResult = &result
	return nil
}
