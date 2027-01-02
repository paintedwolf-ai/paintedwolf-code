package store

import (
	"time"

	"github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/pkg/api"
)

// TurnPhase is the last durable restart boundary reached by an attempt.
type TurnPhase string

const (
	TurnPhasePreparing  TurnPhase = "preparing"
	TurnPhaseModel      TurnPhase = "model"
	TurnPhaseTools      TurnPhase = "tools"
	TurnPhaseDecision   TurnPhase = "decision"
	TurnPhaseFinalizing TurnPhase = "finalizing"
	TurnPhaseComplete   TurnPhase = "complete"
)

// TurnStart is the complete input needed to restart a turn after process loss.
type TurnStart struct {
	ID            string
	SessionID     string
	ProjectID     string
	Origin        TurnOrigin
	InputJSON     string
	SubmissionIDs []string
	WorkerJobID   string
}

// TurnHeadState is the durable head state checked before automatic host turns.
type TurnHeadState struct {
	Status              TurnStatus
	ContinuationHandoff bool
}

// Turn is the small mutable head for append-only attempts and outputs.
type Turn struct {
	ID                  string
	SessionID           string
	ProjectID           string
	Origin              TurnOrigin
	InputJSON           string
	Status              TurnStatus
	ContinuationHandoff bool
	Revision            int64
	ActiveAttemptID     string
	FinalOutputID       string
	ResultJSON          string
	Error               string
	CreatedAt           time.Time
	UpdatedAt           time.Time
	CompletedAt         *time.Time
	// ProgressedAt is when the turn last did durable work: its start, a
	// checkpoint, or its finish. Recovery and resume never move it.
	ProgressedAt time.Time
}

// TurnAttempt is one fenced execution of a turn.
type TurnAttempt struct {
	ID             string
	TurnID         string
	Attempt        int
	Status         TurnStatus
	Phase          TurnPhase
	CheckpointJSON string
	Error          string
	StartedAt      time.Time
	UpdatedAt      time.Time
	CompletedAt    *time.Time
}

// TurnExecution is a committed turn and its active attempt.
type TurnExecution struct {
	Turn    Turn
	Attempt TurnAttempt
}

// ModelOutput is immutable provider output after settlement.
type ModelOutput struct {
	WorkerClaims    await.BatchClaims
	WorkerNotices   []string
	WorkerSummaries []string
	ResumeLease     string
	WorkerResults   []api.WorkerResultRef
	Scripted        bool
	ID              string
	TurnAttemptID   string
	SessionID       string
	Iteration       int
	MessageID       string
	ProviderID      string
	Model           string
	Content         string
	ToolCallsJSON   string
	ReasoningJSON   string
	FinishReason    string
	CreatedAt       time.Time
	SettledAt       time.Time
}

// PendingModelOutputProjection awaits read-model projection.
type PendingModelOutputProjection struct {
	Output      ModelOutput
	WorkerJobID string
}
