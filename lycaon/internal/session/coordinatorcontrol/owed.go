package coordinatorcontrol

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/session/guidancedelivery"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// Owed describes the results a session has not been shown: for the opening
// that shows them, and for the decision to start a turn.
type Owed struct {
	Guidance *guidancedelivery.Service
	Runtime  *coordinator.Runtime
	Results  *workeroutcomes.Results
	Digests  *workeroutcomes.Digests
	// Task reads the settled job.
	Task func(ctx context.Context, jobID string) (*api.WorkerTask, bool, error)
	Scan func(ctx context.Context, scanID string) (*api.CodeScan, error)
	// Unread counts the results of a subscription that a wait would print now.
	Unread func(ctx context.Context, sessionID, handle string) (int, error)
}

// Bind installs the presenters of the kinds this service describes.
func (o *Owed) Bind() {
	o.Guidance.PresentOwed(owedresults.KindWorkerResult, o.presentWorker)
	o.Guidance.PresentOwed(owedresults.KindWorkerQuestion, o.presentWorker)
	o.Guidance.PresentOwed(owedresults.KindScan, o.presentScan)
	o.Guidance.PresentOwed(owedresults.KindWatchFire, o.presentWatchFires)
}

// Ask starts a turn for a session that is owed one.
func (o *Owed) Ask(ctx context.Context, sessionID string) {
	if o == nil || o.Runtime == nil {
		return
	}
	o.Runtime.CoordinatorLoop().Owed.Ask(ctx, sessionID)
}

// List says what each open row of the session does now.
func (o *Owed) List(ctx context.Context, sessionID string) ([]loopwake.OwedResult, error) {
	if o == nil {
		return nil, nil
	}
	rows, standings, err := o.Guidance.OwedStandings(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	owed := make([]loopwake.OwedResult, 0, len(rows))
	for _, row := range rows {
		var result loopwake.OwedResult
		switch row.Kind {
		case owedresults.KindWorkerQuestion:
			result, err = o.questionStands(ctx, sessionID, row)
		case owedresults.KindWorkerResult:
			result, err = o.workerStands(ctx, sessionID, row, standings[row.SourceID])
		case owedresults.KindScan:
			result, err = o.scanStands(ctx, row)
		case owedresults.KindWatchFire:
			result, err = o.watchStands(ctx, sessionID, row)
		case owedresults.KindProcess:
			continue
		}
		if err != nil {
			return nil, err
		}
		owed = append(owed, result)
	}
	return owed, nil
}

// openToAct reports whether the row may end a wait or start a turn. Until the
// host finished its own steps for a job, their end asks again.
func openToAct(row owedresults.Row) bool { return row.StartsTurn && row.OutcomeHandled }

func (o *Owed) questionStands(ctx context.Context, sessionID string, row owedresults.Row) (loopwake.OwedResult, error) {
	result := loopwake.OwedResult{Wake: anchor.WorkerTaskFinished, Subject: row.SourceID}
	if !openToAct(row) {
		return result, nil
	}
	env, err := o.Results.EnvelopeForTerminal(ctx, sessionID, row.SourceID)
	result.EndsWait, result.StartsTurn, result.Env = true, true, env
	return result, err
}

// workerStands reads what a finished result does from its standing. A job that
// runs again has none yet; its next finish asks.
func (o *Owed) workerStands(ctx context.Context, sessionID string, row owedresults.Row, standing workerstate.ResultStanding) (loopwake.OwedResult, error) {
	task, err := o.task(ctx, row.SourceID)
	if err != nil {
		return loopwake.OwedResult{}, err
	}
	leg := workerLeg(task)
	result := loopwake.OwedResult{Wake: anchor.WorkerTaskFinished, Subject: row.SourceID}
	if leg {
		result.Wake = anchor.LegFinished
	}
	if !openToAct(row) || standing == "" || standing.CarriesOn() {
		return result, nil
	}
	if !standing.StartsCoordinatorTurn() {
		result.EndsWait = true
		return result, nil
	}
	// A result the coordinator already acted on does neither.
	owed, _, err := o.Results.CompletionOwed(ctx, sessionID, row.SourceID)
	if err != nil || !owed {
		return result, err
	}
	result.EndsWait, result.StartsTurn = true, true
	if leg {
		// The coordinator chains the next leg once its other workers are done.
		result.StartsTurn, err = o.Runtime.CoordinatorLoop().Cycles.WakeAdmissible(ctx, sessionID)
	}
	return result, err
}

func (o *Owed) scanStands(ctx context.Context, row owedresults.Row) (loopwake.OwedResult, error) {
	scan, err := o.scan(ctx, row.SourceID)
	if err != nil {
		return loopwake.OwedResult{}, err
	}
	asked, err := owedresults.ScanStartsTurn(scan.Trigger)
	if err != nil {
		return loopwake.OwedResult{}, err
	}
	return loopwake.OwedResult{
		Wake: anchor.ScanFinished, Subject: scan.ID,
		EndsWait: row.StartsTurn, StartsTurn: row.StartsTurn && asked,
	}, nil
}

// watchStands lets a fire start a turn unless a wait holds it; the end of that
// wait asks again.
func (o *Owed) watchStands(ctx context.Context, sessionID string, row owedresults.Row) (loopwake.OwedResult, error) {
	result := loopwake.OwedResult{Wake: anchor.WatchFired, Subject: row.Handle}
	if !row.StartsTurn {
		return result, nil
	}
	unread, err := o.unread(ctx, sessionID, row.Handle)
	result.StartsTurn = unread > 0
	return result, err
}

func (o *Owed) presentWatchFires(ctx context.Context, sessionID string, entry guidancedelivery.OwedEntry) (guidancedelivery.OwedNotice, error) {
	unread, err := o.unread(ctx, sessionID, entry.Handle)
	if err != nil || unread == 0 {
		return guidancedelivery.OwedNotice{}, err
	}
	return guidancedelivery.OwedNotice{Anchor: anchor.WatchFired, Envelope: anchor.Envelope{
		Subject: entry.Handle, Vars: map[string]any{"watch_handle": entry.Handle, "watch_unread": unread},
	}}, nil
}

func (o *Owed) unread(ctx context.Context, sessionID, handle string) (int, error) {
	if o.Unread == nil {
		return 0, fmt.Errorf("owed subscription %s: query subscriptions unavailable", handle)
	}
	return o.Unread(ctx, sessionID, handle)
}

func (o *Owed) presentWorker(ctx context.Context, sessionID string, entry guidancedelivery.OwedEntry) (guidancedelivery.OwedNotice, error) {
	task, err := o.task(ctx, entry.SourceID)
	if err != nil {
		return guidancedelivery.OwedNotice{}, err
	}
	seen, err := o.Results.ObserveCompletion(ctx, sessionID, entry.SourceID)
	if err != nil {
		return guidancedelivery.OwedNotice{}, err
	}
	leg := workerLeg(task)
	finished := seen.Notice
	if finished == nil && leg {
		finished = legWithoutRound(task)
	}
	notice := guidancedelivery.OwedNotice{Anchor: anchor.WorkerTaskFinished}
	if finished != nil {
		finished.Standing, finished.EarlierRounds = entry.Standing, entry.EarlierRounds
		if entry.Kind == owedresults.KindWorkerQuestion {
			finished.Standing = workerstate.StandingNeedsCoordinator
		}
		notice.Result = finished.Vars()
	}
	if entry.Kind == owedresults.KindWorkerResult && leg {
		notice.Anchor = anchor.LegFinished
		notice.Envelope = anchor.Envelope{Subject: strings.TrimSpace(task.LegID), CompletedAt: task.CompletedAt}
		return notice, nil
	}
	if notice.Envelope, err = o.Results.EnvelopeForTerminal(ctx, sessionID, entry.SourceID); err != nil {
		return guidancedelivery.OwedNotice{}, err
	}
	notice.Envelope.WorkerAttempt = int(entry.Attempt)
	notice.WorkerJob, notice.DecisionPending = entry.SourceID, seen.Facts.DecisionPending
	notice.Worker = &kick.WorkerObservation{Attempt: seen.Attempt, Decision: seen.Decision}
	notice.ActionGroup = workerActionGroup(seen)
	notice.Shown = func() { o.Digests.Forget(entry.SourceID) }
	return notice, nil
}

func (o *Owed) presentScan(ctx context.Context, _ string, entry guidancedelivery.OwedEntry) (guidancedelivery.OwedNotice, error) {
	scan, err := o.scan(ctx, entry.SourceID)
	if err != nil {
		return guidancedelivery.OwedNotice{}, err
	}
	return guidancedelivery.OwedNotice{Anchor: anchor.ScanFinished, Envelope: scanFinishedEnvelope(*scan)}, nil
}

func (o *Owed) task(ctx context.Context, jobID string) (*api.WorkerTask, error) {
	if o.Task == nil {
		return nil, fmt.Errorf("owed worker result %s: worker jobs unavailable", jobID)
	}
	task, ok, err := o.Task(ctx, jobID)
	if err != nil {
		return nil, fmt.Errorf("owed worker result %s: %w", jobID, err)
	}
	if !ok || task == nil {
		return nil, fmt.Errorf("owed worker result %s: job not found", jobID)
	}
	return task, nil
}

func (o *Owed) scan(ctx context.Context, scanID string) (*api.CodeScan, error) {
	if o.Scan == nil {
		return nil, fmt.Errorf("owed scan %s: scans unavailable", scanID)
	}
	scan, err := o.Scan(ctx, scanID)
	if err != nil {
		return nil, fmt.Errorf("owed scan %s: %w", scanID, err)
	}
	if scan == nil {
		return nil, fmt.Errorf("owed scan %s: scan not found", scanID)
	}
	return scan, nil
}

func workerLeg(task *api.WorkerTask) bool {
	return strings.TrimSpace(task.LegID) != "" || strings.TrimSpace(task.DelegationID) != ""
}

// workerActionGroup names what a worker's notice asks for, so one opening asks
// for each distinct action and repeats none. An open question always asks.
func workerActionGroup(seen workeroutcomes.CompletionObservation) string {
	if seen.Facts.DecisionPending {
		return ""
	}
	if !seen.Facts.OverlayPending() {
		return "ordinary"
	}
	if seen.Notice == nil {
		return "overlay:"
	}
	return "overlay:" + seen.Notice.ResultHandle
}

// legWithoutRound describes the leg of a job that runs no worker round.
func legWithoutRound(task *api.WorkerTask) *anchor.FinishedWorker {
	return &anchor.FinishedWorker{
		Round: task.Round, LegID: strings.TrimSpace(task.LegID), LegStatus: api.WorkerTaskLegStatus(*task),
		ResultHandle: strings.TrimSpace(task.ResultHandle), CompletedAt: task.CompletedAt,
	}
}
