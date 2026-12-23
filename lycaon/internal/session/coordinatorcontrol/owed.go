package coordinatorcontrol

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/session/guidancedelivery"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

// Owed describes the results a session has not been shown: for the opening
// that shows them, and for the decision to start a turn.
type Owed struct {
	Guidance *guidancedelivery.Service
	Runtime  *coordinator.Runtime
	Results  *workeroutcomes.Results
	State    *workeroutcomes.State
	Digests  *workeroutcomes.Digests
	// Task reads the settled job.
	Task func(jobID string) (*api.WorkerTask, bool)
	Scan func(ctx context.Context, scanID string) (*api.CodeScan, error)
}

// Bind installs the presenters of the kinds this service describes.
func (o *Owed) Bind() {
	o.Guidance.PresentOwed(owedresults.KindWorkerResult, o.presentWorker)
	o.Guidance.PresentOwed(owedresults.KindWorkerQuestion, o.presentWorker)
	o.Guidance.PresentOwed(owedresults.KindScan, o.presentScan)
}

// Ask starts a turn for a session that is owed one.
func (o *Owed) Ask(ctx context.Context, sessionID string) {
	if o == nil || o.Runtime == nil {
		return
	}
	if err := o.Runtime.CoordinatorLoop().Owed.Ask(ctx, sessionID); err != nil {
		slog.ErrorContext(ctx, "read owed results", "session_id", sessionID, "error", err)
	}
}

// List says what each open row of the session does now.
func (o *Owed) List(ctx context.Context, sessionID string) ([]loopwake.OwedResult, error) {
	if o == nil {
		return nil, nil
	}
	rows, err := o.Guidance.OwedRows(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	owed := make([]loopwake.OwedResult, 0, len(rows))
	for _, row := range rows {
		var result loopwake.OwedResult
		switch row.Kind {
		case owedresults.KindWorkerResult, owedresults.KindWorkerQuestion:
			result, err = o.workerStands(ctx, sessionID, row)
		case owedresults.KindScan:
			result, err = o.scanStands(ctx, row)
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

func (o *Owed) workerStands(ctx context.Context, sessionID string, row owedresults.Row) (loopwake.OwedResult, error) {
	task, err := o.task(row.SourceID)
	if err != nil {
		return loopwake.OwedResult{}, err
	}
	leg := workerLeg(task)
	result := loopwake.OwedResult{Wake: anchor.WorkerTaskFinished, Subject: row.SourceID}
	if leg {
		result.Wake = anchor.LegFinished
	}
	// Until the host finished its own steps, their end asks again. A worker at
	// work on its next round finishes the assignment by itself.
	if !row.StartsTurn || !row.OutcomeHandled || row.WorkerCarriesOn {
		return result, nil
	}
	result.EndsWait = true
	if row.Kind == owedresults.KindWorkerQuestion {
		result.Env = o.Results.EnvelopeForTerminal(ctx, sessionID, row.SourceID)
		result.StartsTurn = true
		return result, nil
	}
	if task.Status == api.WorkerStatusCanceled || !api.WorkerResultStatusReactable(resultStatus(task)) {
		return result, nil
	}
	accountable, _, err := o.Results.CompletionOwed(ctx, sessionID, row.SourceID)
	if err != nil {
		return loopwake.OwedResult{}, err
	}
	if !accountable {
		result.EndsWait = false
		return result, nil
	}
	if leg {
		result.StartsTurn = o.Runtime.CoordinatorLoop().Cycles.WorkerCycleIsIdle(ctx, sessionID)
	} else {
		result.StartsTurn = o.State.ShouldNudge(ctx, sessionID, task.ProjectID, row.SourceID)
	}
	return result, nil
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

func (o *Owed) presentWorker(ctx context.Context, sessionID string, row owedresults.Row) (guidancedelivery.OwedNotice, error) {
	task, err := o.task(row.SourceID)
	if err != nil {
		return guidancedelivery.OwedNotice{}, err
	}
	if row.Kind == owedresults.KindWorkerResult && workerLeg(task) {
		return guidancedelivery.OwedNotice{Anchor: anchor.LegFinished, Envelope: legFinishedEnvelope(task.LegID, task.CompletedAt)}, nil
	}
	seen, err := o.Results.ObserveCompletion(ctx, sessionID, row.SourceID)
	if err != nil {
		return guidancedelivery.OwedNotice{}, err
	}
	notice := guidancedelivery.OwedNotice{
		Anchor: anchor.WorkerTaskFinished, Envelope: o.Results.EnvelopeForTerminal(ctx, sessionID, row.SourceID),
		DecisionPending: seen.Facts.DecisionPending,
		Shown:           func() { o.Digests.Forget(row.SourceID) },
	}
	if seen.HasNotice {
		notice.Result = seen.Notice
	}
	return notice, nil
}

func (o *Owed) presentScan(ctx context.Context, _ string, row owedresults.Row) (guidancedelivery.OwedNotice, error) {
	scan, err := o.scan(ctx, row.SourceID)
	if err != nil {
		return guidancedelivery.OwedNotice{}, err
	}
	return guidancedelivery.OwedNotice{Anchor: anchor.ScanFinished, Envelope: scanFinishedEnvelope(*scan)}, nil
}

func (o *Owed) task(jobID string) (*api.WorkerTask, error) {
	if o.Task == nil {
		return nil, fmt.Errorf("owed worker result %s: worker jobs unavailable", jobID)
	}
	task, ok := o.Task(jobID)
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

func resultStatus(task *api.WorkerTask) string {
	if task.Status == api.WorkerStatusFailed || task.Result == nil {
		return string(task.Status)
	}
	return task.Result.Status
}

// legFinishedEnvelope names the leg so a recall for omitted detail can address it.
func legFinishedEnvelope(legID string, completedAt *time.Time) anchor.Envelope {
	id := strings.TrimSpace(legID)
	env := anchor.Envelope{Subject: id, CompletedAt: completedAt}
	if id != "" {
		env.Vars = map[string]any{"leg_id": id}
	}
	return env
}
