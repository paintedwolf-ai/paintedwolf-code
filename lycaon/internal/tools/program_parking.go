package tools

import (
	"context"
	"encoding/json"
	"errors"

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

// ErrProgramUnreported means a program has no receipts. Reading them again
// gives the same answer.
var ErrProgramUnreported = errors.New("program has no receipts")

// ProgramReceipt is how a program's foreground ended; Result names the jobs it
// did not wait for. An active state or none says that its end is not known.
type ProgramReceipt struct {
	State api.CommandProgramState
	// Result is empty while a completed program's output is not published, and when no end is recorded.
	Result string
	// Shown names the finished work whose end Result shows.
	Shown []api.ShownEnd
}

// ProgramPark is one waiting program to park.
type ProgramPark struct {
	ProgramID string
	// Reason says for the person what the program waits for.
	Reason string
	// Claim takes the park if the program still waits where it asked to park.
	// The park arms nothing once Claim refuses.
	Claim func() bool
	// OnWorkers reports whether the program waits now for records about the
	// session's workers, whose questions then end the wait.
	OnWorkers func() bool
	// Resume is the program owner's own record, after Claim, of how to continue
	// the program if the host loses it. The lease keeps it for that owner, and
	// ParkedProgram.KeepResume replaces it as the program goes on.
	Resume func() json.RawMessage
	// Detach continues the program as a background job and returns its handle
	// and output so far, letting the chat go on while the program keeps running.
	Detach func(context.Context) (PromotedProgram, error)
	// Interrupt stops the program at its waiting statement and returns how it
	// ended: interrupted or, when it ended first, complete.
	Interrupt func(context.Context) ProgramReceipt
}

// ParkedProgram is the lease a parked program resumes its turn through.
type ParkedProgram interface {
	LeaseID() string
	// KeepResume replaces the lease's record of how to continue the program.
	KeepResume(ctx context.Context, resume json.RawMessage) error
	// HoldUntilTold runs release once the session has the message with the
	// program's result, or never will.
	HoldUntilTold(release func())
	// Settle delivers the program's end: its result and the finished work whose
	// end that shows, or the host error that kept one from being produced.
	Settle(ctx context.Context, result string, shown []api.ShownEnd, err error)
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

// ProgramEffects is what a program did after its call returned.
type ProgramEffects struct {
	FilesChanged bool
	// RecordsChanged names the relations in which the program changed a record.
	RecordsChanged []string
	// WorkerStarts are the workers that those records gave a round.
	WorkerStarts []api.WorkerDispatch
	// Notes are what those records told the coordinator.
	Notes         []api.CoordinatorNote
	FileEdits     []api.FileEditSnapshot
	OmittedEdits  OmittedFileEdits
	Observation   *api.ActionFact
	SourceContext *api.SourceContext
	// WorkerReport is the result that the program delivered when it ended.
	WorkerReport *api.WorkerReportAcceptance
	// TurnEffect is the row that decided how the turn goes on.
	TurnEffect *TurnEffect
	// OverlayPromotion is what the results that the program landed changed.
	OverlayPromotion *api.OverlayPromotion
}

// Empty reports whether nothing happened.
func (e ProgramEffects) Empty() bool {
	return !e.FilesChanged && len(e.RecordsChanged) == 0 && len(e.FileEdits) == 0 && e.OmittedEdits.Count == 0 && e.OmittedEdits.Files.Len() == 0 &&
		e.Observation == nil && e.SourceContext == nil && e.WorkerReport == nil && e.TurnEffect == nil && e.OverlayPromotion == nil
}

// ProgramEffectSink applies deferred facts to the original call's result.
type ProgramEffectSink interface {
	AppendProgramEffects(ctx context.Context, sessionID, toolCallID string, effects ProgramEffects)
}
