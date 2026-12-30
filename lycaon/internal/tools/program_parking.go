package tools

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/lycaon/lycaon/internal/fileedit"
	"github.com/lycaon/lycaon/pkg/api"
)

// ProgramParking ends a command call's turn while its waiting program keeps
// running under supervision. The session's wait lease follows the program,
// and the program's own end resumes the turn with its complete result.
type ProgramParking interface {
	ParkProgram(ctx context.Context, tc ToolContext, park ProgramPark) (ParkedProgram, error)
}

// ErrParkUnavailable means the session cannot hold another parked call; the
// caller keeps its program in the foreground.
var ErrParkUnavailable = errors.New("session cannot park another call")

// ErrWaitEnded means the wait that asked to park ended before the park took
// it; the program runs on in the foreground.
var ErrWaitEnded = errors.New("program wait ended before it parked")

// ProgramPark is one waiting program to park.
type ProgramPark struct {
	ProgramID string
	// Reason is the waiting statement, e.g. `sleep 30` or `wait %1`.
	Reason string
	// Claim takes the park if the program still waits where it asked to park.
	// The park arms nothing once Claim refuses.
	Claim func() bool
	// Resume is the program owner's own record, after Claim, of how to continue
	// the program if the host loses it. The lease keeps it for that owner, and
	// ParkedProgram.KeepResume replaces it as the program goes on.
	Resume func() json.RawMessage
	// Interrupt stops the program at its waiting statement and returns its
	// result, interrupted or, when it ended first, complete.
	Interrupt func(context.Context) string
}

// ParkedProgram is the lease a parked program resumes its turn through.
type ParkedProgram interface {
	LeaseID() string
	// KeepResume replaces the lease's record of how to continue the program.
	KeepResume(ctx context.Context, resume json.RawMessage) error
	// Settle delivers the program's end: its result, or the host error that
	// kept one from being produced.
	Settle(ctx context.Context, result string, err error)
	// Promote binds a job while the same lease still owns completion and interruption.
	Promote(ctx context.Context, start func() (PromotedProgram, error)) error
}

// PromotedProgram is the running result delivered when a refusal ends a park.
type PromotedProgram struct {
	Handle string
	Result string
	// Delivery lets the job release its terminal result after the lease chooses its winner.
	Delivery func(bool)
}

type ProgramEffects struct {
	FileEdits     []api.FileEditSnapshot
	Omitted       int
	OmittedEdits  fileedit.Omitted
	Observation   *api.ActionFact
	SourceContext *api.SourceContext
}

// ProgramEffectSink applies deferred facts to the original call's result.
type ProgramEffectSink interface {
	AppendProgramEffects(ctx context.Context, sessionID, toolCallID string, effects ProgramEffects)
}
