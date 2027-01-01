package coordinatorcontrol

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/session/guidancedelivery"
	"github.com/lycaon/lycaon/internal/session/processcontrol"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/timelayout"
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
	// CompareScan compares a complete scan with the previous one of its kind. It
	// is nil when there is none to compare with.
	CompareScan func(ctx context.Context, scanID string) (*ScanComparison, error)
	// RunningScans lists the unfinished scans the session asked for.
	RunningScans func(ctx context.Context, sessionID string) ([]string, error)
	// Command describes one ended attempt of a command.
	Command func(ctx context.Context, sessionID, handle string, attempt int) (processcontrol.EndedCommand, error)
}

// Bind installs the presenters of the kinds this service describes.
func (o *Owed) Bind() {
	o.Guidance.PresentOwed(owedresults.KindWorkerResult, o.presentWorker)
	o.Guidance.PresentOwed(owedresults.KindWorkerQuestion, o.presentWorker)
	o.Guidance.PresentOwed(owedresults.KindScan, o.presentScan)
	o.Guidance.PresentOwed(owedresults.KindWatchFire, o.presentWatchFires)
	o.Guidance.PresentOwed(owedresults.KindProcess, o.presentCommands)
}

// Ask starts a turn for a session that is owed one.
func (o *Owed) Ask(ctx context.Context, sessionID string) {
	if o == nil || o.Runtime == nil {
		return
	}
	o.Runtime.CoordinatorLoop().Owed.Ask(ctx, sessionID)
}

// List says what each open row of the session does now. A row whose source is
// gone closes; one that could not be read stays owed and is reported beside the
// others. Only an error of the whole read stops the list.
func (o *Owed) List(ctx context.Context, sessionID string) ([]loopwake.OwedResult, error) {
	if o == nil {
		return nil, nil
	}
	rows, err := o.Guidance.OwedStandings(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	owed := make([]loopwake.OwedResult, 0, len(rows))
	var unread error
	for _, row := range rows {
		var result loopwake.OwedResult
		switch row.Kind {
		case owedresults.KindWorkerQuestion:
			result, err = o.questionStands(ctx, sessionID, row.Row)
		case owedresults.KindWorkerResult:
			switch row.StandingState.Kind {
			case workeroutcomes.StandingGone:
				err = owedresults.ErrSourceGone
			case workeroutcomes.StandingUnreadable:
				err = row.StandingState.Err
			default:
				result, err = o.workerStands(ctx, sessionID, row.Row, row.StandingState.Standing)
			}
		case owedresults.KindScan:
			result, err = o.scanStands(ctx, row.Row)
		case owedresults.KindWatchFire:
			// The session's watches start its turn, within their wake budget.
			result, err = loopwake.OwedResult{Wake: anchor.WatchFired, Subject: row.Handle}, nil
		case owedresults.KindProcess:
			// Its end wakes only a wait that names it, and starts no turn.
			continue
		}
		switch {
		case err == nil:
			owed = append(owed, result)
		case errors.Is(err, owedresults.ErrSourceGone):
			unread = errors.Join(unread, o.Guidance.CloseGone(ctx, sessionID, row.Occurrence))
		default:
			unread = errors.Join(unread, err)
		}
	}
	return owed, unread
}

// openToAct reports whether the row may end a wait or start a turn. Until the
// host finished its own steps for a job, their end asks again.
func openToAct(row owedresults.Row) bool { return row.StartsTurn && row.OutcomeHandled }

func (o *Owed) questionStands(ctx context.Context, sessionID string, row owedresults.Row) (loopwake.OwedResult, error) {
	result := loopwake.OwedResult{Wake: anchor.WorkerTaskFinished, Subject: row.SourceID}
	if !openToAct(row) {
		return result, nil
	}
	if _, err := o.task(ctx, row.SourceID); err != nil {
		return result, err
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

func (o *Owed) presentWatchFires(ctx context.Context, sessionID string, entry guidancedelivery.OwedEntry) (guidancedelivery.OwedNotice, error) {
	if o.Unread == nil {
		return guidancedelivery.OwedNotice{}, fmt.Errorf("owed subscription %s: query subscriptions unavailable", entry.Handle)
	}
	unread, err := o.Unread(ctx, sessionID, entry.Handle)
	if err != nil || unread == 0 {
		return guidancedelivery.OwedNotice{}, err
	}
	return guidancedelivery.OwedNotice{Anchor: anchor.WatchFired, Envelope: anchor.Envelope{
		Subject: entry.Handle, Vars: map[string]any{"watch_handle": entry.Handle, "watch_unread": unread},
	}}, nil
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
	var finished map[string]any
	switch {
	case seen.Notice != nil:
		finished = seen.Notice.Vars()
	case leg:
		finished = legWithoutRound(task)
	}
	notice := guidancedelivery.OwedNotice{Anchor: anchor.WorkerTaskFinished}
	if finished != nil {
		standing := entry.Standing
		if entry.Kind == owedresults.KindWorkerQuestion {
			standing = workerstate.StandingNeedsCoordinator
		}
		if standing != "" {
			finished["standing"] = string(standing)
		}
		if len(entry.EarlierRounds) > 0 {
			finished["earlier_rounds"] = entry.EarlierRounds
		}
		notice.Result = finished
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

func (o *Owed) presentScan(ctx context.Context, sessionID string, entry guidancedelivery.OwedEntry) (guidancedelivery.OwedNotice, error) {
	scan, err := o.scan(ctx, entry.SourceID)
	if err != nil {
		return guidancedelivery.OwedNotice{}, err
	}
	return guidancedelivery.OwedNotice{Anchor: anchor.ScanFinished, Envelope: o.ScanFinishedEnvelope(ctx, sessionID, *scan)}, nil
}

// presentCommands describes the ended commands the entry covers, oldest first.
// One that is gone or cannot be read keeps nothing from the others.
func (o *Owed) presentCommands(ctx context.Context, sessionID string, entry guidancedelivery.OwedEntry) (guidancedelivery.OwedNotice, error) {
	if o.Command == nil {
		return guidancedelivery.OwedNotice{}, fmt.Errorf("owed command %s: commands unavailable", entry.SourceID)
	}
	notice := guidancedelivery.OwedNotice{Anchor: anchor.ProcessFinished}
	commands := make([]processcontrol.EndedCommand, 0, len(entry.Covers))
	covers := make([]owedresults.Occurrence, 0, len(entry.Covers))
	for _, ended := range entry.Covers {
		command, err := o.Command(ctx, sessionID, ended.SourceID, int(ended.Attempt))
		switch {
		case errors.Is(err, owedresults.ErrSourceGone):
			notice.Gone = append(notice.Gone, ended)
		case err != nil:
			notice.Unread = errors.Join(notice.Unread, fmt.Errorf("owed command %s: %w", ended.SourceID, err))
		default:
			commands, covers = append(commands, command), append(covers, ended)
		}
	}
	if notice.Covers = covers; len(covers) == 0 {
		return notice, nil
	}
	shortened := func(cut int) (anchor.Envelope, []owedresults.Occurrence) {
		reports := commandReports(commands, cut)
		shown, omitted := commands[:len(reports)], commands[len(reports):]
		interrupted := 0
		for _, command := range shown {
			if command.Interrupted {
				interrupted++
			}
		}
		vars := map[string]any{"commands_interrupted": interrupted > 0, "commands_finished": interrupted < len(shown)}
		if len(omitted) > 0 {
			vars["commands_omitted"] = len(omitted)
			vars["commands_omitted_since"] = timelayout.Format(omitted[0].EndedAt)
		}
		return anchor.Envelope{Subject: covers[0].SourceID, CommandCompletionDigest: strings.Join(reports, "\n\n"), Vars: vars}, covers[:len(shown)]
	}
	notice.Envelope, _ = shortened(0)
	notice.Shortened = shortened
	return notice, nil
}

// commandReports gives each command its report, with cut bytes less than all
// have together: first the longest reports become a line, then the newest
// commands are left out. One command always stays.
func commandReports(commands []processcontrol.EndedCommand, cut int) []string {
	saved := func(i int) int { return len(commands[i].Report) - len(commands[i].Line) }
	reports, longest := make([]string, len(commands)), make([]int, len(commands))
	for i := range commands {
		reports[i], longest[i] = commands[i].Report, i
	}
	slices.SortStableFunc(longest, func(a, b int) int { return cmp.Compare(saved(b), saved(a)) })
	for _, i := range longest {
		if cut <= 0 || saved(i) <= 0 {
			break
		}
		reports[i] = commands[i].Line
		cut -= saved(i)
	}
	for cut > 0 && len(reports) > 1 {
		cut -= len(reports[len(reports)-1])
		reports = reports[:len(reports)-1]
	}
	return reports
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
		return nil, fmt.Errorf("owed worker result %s: %w", jobID, owedresults.ErrSourceGone)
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
		return nil, fmt.Errorf("owed scan %s: %w", scanID, owedresults.ErrSourceGone)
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
func legWithoutRound(task *api.WorkerTask) map[string]any {
	out := map[string]any{
		"round":         task.Round,
		"leg_id":        strings.TrimSpace(task.LegID),
		"leg_status":    api.WorkerTaskLegStatus(*task),
		"result_handle": strings.TrimSpace(task.ResultHandle),
	}
	if task.CompletedAt != nil {
		out["completed_at"] = task.CompletedAt.UTC().Format(time.RFC3339Nano)
	}
	return out
}
