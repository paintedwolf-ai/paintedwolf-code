package store

import (
	"context"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/pkg/api"
)

// TurnRepository persists turn execution, model output and progress records.
type TurnRepository interface {
	AdmitModelResponse(ctx context.Context, sessionID, attemptID string) error
	// CloseAnsweredTurn and ListAnsweredTurns finish turns that a stored answer ended.
	CloseAnsweredTurn(ctx context.Context, turn AnsweredTurn, answer api.Message) error
	ListAnsweredTurns(ctx context.Context, sessionID string) ([]AnsweredTurn, error)
	BeginTurn(ctx context.Context, in TurnStart) (TurnExecution, error)
	CheckpointTurn(ctx context.Context, turnID, attemptID string, phase TurnPhase, checkpointJSON string) error
	ClearContinuationHandoff(ctx context.Context, sessionID string) error
	ConfigureModelLimit(ctx context.Context, sessionID string, limit int) error
	SettleTurnWithHandoff(ctx context.Context, turnID, attemptID string, status TurnStatus, continuationHandoff bool, finalOutputID, resultJSON, failure string, stoppedBy TurnStop) error
	FinishTurn(ctx context.Context, turnID, attemptID string, status TurnStatus, finalOutputID, resultJSON, failure string) (Turn, error)
	HasTurnDecision(ctx context.Context, sessionID string) (bool, error)
	LatestTurnClock(ctx context.Context, sessionID string) (TurnClock, bool, error)
	LatestTurnLoadReceipt(ctx context.Context, sessionID string) (TurnLoadReceipt, bool, error)
	LatestTurnProgress(ctx context.Context, sessionID string) (time.Time, error)
	LatestCompletedTurnOutcome(ctx context.Context, sessionID string) (string, time.Time, error)
	LatestTurnHeadState(ctx context.Context, sessionID string) (TurnHeadState, error)
	ListSessionsWithPendingModelOutputs(ctx context.Context, after string, limit int) ([]string, error)
	ListPendingModelOutputProjectionsForSession(ctx context.Context, sessionID string) ([]PendingModelOutputProjection, error)
	ListTurnLoadReceiptsForTurns(ctx context.Context, openingMessageIDs []string) ([]TurnLoadReceipt, error)
	ListUnsettledLiveDrafts(ctx context.Context, sessionID string) ([]string, error)
	MarkModelOutputProjected(ctx context.Context, outputID string) error
	PutTurnClock(ctx context.Context, clock TurnClock) error
	PutTurnLoadReceipt(ctx context.Context, r TurnLoadReceipt) (TurnLoadReceipt, error)
	PutTurnSourceBrief(ctx context.Context, sessionID, openingMessageID string, mint evidence.SourceChangeMint) error
	RecoverTurns(ctx context.Context) ([]Turn, error)
	RecoverTurnsForSession(ctx context.Context, sessionID string) ([]Turn, error)
	SealTurnCloseout(ctx context.Context, commit TurnCloseoutCommit) error
	SettleAbandonedTurnClocks(ctx context.Context) (int, error)
	SettleModelOutput(ctx context.Context, out ModelOutput) (ModelOutput, error)
	SettledModelOutputIteration(ctx context.Context, attemptID string) (int, error)
	TouchTurnProgress(ctx context.Context, turnID string) error
	TurnSourceBriefs(ctx context.Context, sessionID string) (map[string]string, error)
}
