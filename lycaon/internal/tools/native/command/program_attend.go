package command

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/personwait"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpresentation"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command/programstages"
	"github.com/lycaon/lycaon/internal/tools/objective"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// interruptGrace bounds how long an interruption waits for the program to
// unwind before it reports the program from its receipts.
const interruptGrace = 10 * time.Second

// SourceRunRecorder records a parked program's run as verification evidence,
// as the tool loop records an inline call's.
type SourceRunRecorder interface {
	RecordSourceRunEvidence(ctx context.Context, sessionID string, sess *api.Session, tool string, run tools.SourceRunCapture)
}

// ParkedProgramResult is a command call's result when its program parked: the
// turn ends, and the program's complete result resumes it.
type ParkedProgramResult struct {
	ProgramID string `json:"program_id"`
	State     string `json:"state"`
	// Reason is the statement the program waits at.
	Reason  string `json:"reason"`
	LeaseID string `json:"lease_id"`
	WakeAt  string `json:"wake_at,omitempty"`
}

// programEvaluation is one bound program handed from its call to evaluation.
type programEvaluation struct {
	ctx              context.Context
	waits            *programWaits
	run              *programRun
	call             *programCall
	park             *programPark
	untilComplete    bool
	plan             commandsurface.ProgramSnapshot
	ports            commandprogram.EvaluationPorts
	dispatcher       *ProgramDispatcher
	stdout           *programStream
	stderr           *programStream
	outputs          *invocation.ProgramOutputRetention
	scope            captureprojection.Scope
	paths            *projectpaths.ProgramPaths
	sources          *checkSources
	objectiveBinding *invocation.ProgramObjectiveBinding
	checks           *programChecks
	failureAttempt   *commandFailureAttempt
	// stages carries the program's external stages into its job if it continues.
	stages           *programstages.Tracker
	settleInvocation func(context.Context) error
	release          func()
	// callTC is the call's own tool context; evaluation writes its effects to
	// run.tc's private outcome, which is merged into the call when it returns.
	callTC tools.ToolContext
}

type programSettlement struct {
	outcome ProgramOutcome
	// foreground is how the foreground ended; the outcome's state stays active
	// while a job of the program runs.
	foreground      api.CommandProgramState
	comparison      bool
	unstarted       bgprocess.UnstartedStatements
	releaseFeedback func()
}

// programEnding holds the terminal outcome and timing for its delivery route.
type programEnding struct {
	done       chan struct{}
	settlement programSettlement
	err        error
	// jobs hands off the jobs the program leaves, once for all its routes.
	jobs func() []ProgramBackgroundJob
	// continued holds once the program runs on as a job of its own.
	continued  atomic.Bool
	finishedAt time.Time
	personWait time.Duration
	encodeOnce sync.Once
	recordOnce sync.Once
	encoded    string
	encodeErr  error
	shownOnce  sync.Once
	shown      []api.ShownEnd
	// fires are the subscription fires that the result of a program that left its
	// call shows, still held from other waits.
	fires []tools.ShownFire
	// feedback is what the program raised and its call's result did not tell.
	feedback guidance.ToolResultFacts
	// told is the part of feedback that the result of a promotion tells.
	told []api.ToolFeedback
}

// takeFires returns the subscription fires that the program's output still shows,
// and ends the reservations of those in an output that was cut or withheld.
func (e *programEnding) takeFires(run *programRun) []tools.ShownFire {
	fires := run.tc.Effects.Out.TakeShownFires()
	if len(owedresults.StillShown(tools.FireEnds(fires), e.settlement.outcome.loss())) == 0 {
		tools.ReleaseFires(fires)
		return nil
	}
	return fires
}

// shownEnds names the finished work whose end the program's result shows, after
// what the program cut or withheld of its own output. It stays owed until a
// message with the result is stored, so a program without a result, or a result that is never stored, loses nothing.
func (e *programEnding) shownEnds(run *programRun) []api.ShownEnd {
	if _, err := e.content(); err != nil {
		return nil
	}
	e.shownOnce.Do(func() {
		shown := owedresults.StillShown(run.tc.Effects.Out.TakeShownEnds(), e.settlement.outcome.loss())
		for _, job := range e.settlement.outcome.EndedJobs {
			if end := owedresults.KindProcess.End(job.Handle); !slices.Contains(shown, end) {
				shown = append(shown, end)
			}
		}
		e.shown = append(shown, tools.FireEnds(e.fires)...)
	})
	return e.shown
}

func (e *programEnding) content() (string, error) {
	if e.err != nil {
		return "", e.err
	}
	e.encodeOnce.Do(func() {
		defer e.releaseNotices()
		outcome := e.settlement.outcome
		outcome.BackgroundJobs = e.jobs()
		out, err := literaljson.Marshal(outcome)
		if err != nil {
			e.encodeErr = fmt.Errorf("command program encode: %w", err)
			return
		}
		e.encoded = string(out)
	})
	return e.encoded, e.encodeErr
}

func (e *programEnding) contentFor(ended api.CommandProgramState, reason tools.ProgramEndReason) (string, tools.ProgramEndReason, error) {
	if reason != tools.ProgramEndPhaseAdvanced || ended != api.CommandProgramStateInterrupted {
		content, err := e.content()
		return content, "", err
	}
	if _, err := e.content(); err != nil {
		return "", "", err
	}
	outcome := e.settlement.outcome
	outcome.BackgroundJobs = e.jobs()
	endReason := applyEndReason(&outcome, ended, reason)
	out, err := literaljson.Marshal(outcome)
	if err != nil {
		return "", "", fmt.Errorf("command program encode: %w", err)
	}
	return string(out), endReason, nil
}

func (e *programEnding) releaseNotices() {
	if release := e.settlement.releaseFeedback; release != nil {
		release()
	}
}

// attend returns completion, parks an explicit wait, or exposes a running
// program once it listens on its approved ports or the foreground budget ends.
func (r *ProgramRuntime) attend(callCtx context.Context, e *programEvaluation) (string, error) {
	ending := &programEnding{done: make(chan struct{})}
	ending.jobs = sync.OnceValue(func() []ProgramBackgroundJob {
		return handoffBackgroundJobs(callCtx, r.Supervisor, r.DerivedWatches, e, !ending.continued.Load())
	})
	lifetime := &programLifetime{release: e.release}
	e.release = lifetime.settled
	defer lifetime.callerDone()
	startedAt := e.ports.Clock.Now()
	budget := personwait.NewBudget(e.ports.Clock, toolcontract.ProgramInlineWait)
	defer budget.Close()
	expired := budget.Expired()
	e.waits = &programWaits{clock: e.ports.Clock, budget: budget}
	e.stages = programstages.New()
	e.park.wentOn = e.stages.WentOn
	e.park.personWait = e.waits.personWait
	e.ctx = programstages.WithTracker(personwait.WithObserver(e.ctx, e.waits), e.stages)
	//nolint:contextcheck // A look serves the evaluation, which outlives a parked call.
	wrote := func() { e.stages.Wrote(e.ctx) }
	e.stdout.wrote, e.stderr.wrote = wrote, wrote
	//nolint:contextcheck // Detached evaluation outlives a parked call.
	go func() {
		ending.settlement, ending.err = r.finish(e)
		ending.finishedAt = e.ports.Clock.Now()
		ending.personWait = e.waits.personWait(ending.finishedAt)
		close(ending.done)
	}()
	ready := e.stages.Ready()
	if e.untilComplete {
		ready = nil // The agent asked for the end.
	}
	for waiting := true; waiting; {
		select {
		case <-ending.done:
			waiting = false
		case <-ready:
			e.stages.Look(callCtx)
			if callCtx.Err() == nil && e.stages.ListensEverywhere() {
				return r.handOver(callCtx, e, ending, startedAt)
			}
		case <-expired:
			select {
			case <-ending.done:
				waiting = false
			default:
				if callCtx.Err() != nil {
					expired = nil
					continue
				}
				if e.untilComplete {
					parked, ok, waitEnded := r.parkProgram(callCtx, e, ending, nil)
					if ok {
						return parked, nil
					}
					if waitEnded {
						expired = nil
						continue
					}
				}
				e.stages.Look(callCtx)
				return r.handOver(callCtx, e, ending, startedAt)
			}
		case blocked := <-e.park.parks:
			if parked, ok, _ := r.parkProgram(callCtx, e, ending, blocked); ok {
				return parked, nil
			}
		}
	}
	e.call.detach()
	if out := e.callTC.Effects.Out; out != nil {
		program := e.run.tc.Effects.Out
		e.run.reported.Store(true)
		for _, fire := range ending.takeFires(e.run) {
			out.AddShownFire(fire)
		}
		out.MergeChild(context.WithoutCancel(callCtx), program, tools.MergeProgram)
		out.CommandProgram, out.SourceRun = program.CommandProgram, program.SourceRun
		out.ProgramRefusal = program.ProgramRefusal
	}
	storeLateEdits(context.WithoutCancel(callCtx), r.Effects, e.run)
	r.awaitPathRefusalReview(callCtx, e.run.tc, e.callTC.Effects.Out, e.run.tool, e.run.source)
	stateObservation(e.callTC, e.run.window.fact())
	stateProgramFeedback(e)
	e.run.tc.Effects.LeftOut.State(e.callTC.Effects.Out)
	for _, end := range ending.shownEnds(e.run) {
		e.callTC.Effects.Out.AddShownEnd(end)
	}
	return ending.content()
}

// handOver ends the call with the running program's job.
func (r *ProgramRuntime) handOver(ctx context.Context, e *programEvaluation, ending *programEnding, startedAt time.Time) (string, error) {
	result, err := r.continueProgram(ctx, e, ending, startedAt)
	if err == nil {
		stateProgramFeedback(e)
	}
	return result, err
}

// stateProgramFeedback puts what the program's children observed for the
// whole call on the call's result: a write-leg Git miss, stopped grep inputs
// and files database statements left out at the resource limit.
func stateProgramFeedback(e *programEvaluation) {
	stateGitNoRepository(e)
	stateGrepStops(e)
	stateDatabaseLimits(e)
}

// stateGitNoRepository puts the program's write-leg Git miss on the call's
// result, for its post-invoke warning.
func stateGitNoRepository(e *programEvaluation) {
	out, missed := e.callTC.Effects.Out, e.run.tc.Effects.GitNoRepository
	if out == nil || missed == nil || !missed.Load() {
		return
	}
	out.Facts = out.Facts.WithFeedback(policycode.GitNoRepositoryOnWriteLeg, map[string]any{"root_id": e.callTC.Source.ActiveRootID}, nil)
}

// stateTurnDecided names the statements that did not run because the program had
// written the row that ends or parks the turn. When the host refused that row at
// the end of the call, the refusal it returns names them.
func stateTurnDecided(out *tools.ToolInvocationOut, evaluated commandprogram.ProgramOutcome, unstarted bgprocess.UnstartedStatements, settleErr error) error {
	if out == nil || !evaluated.TurnDecided || unstarted.Count == 0 {
		return settleErr
	}
	data := map[string]any{"program_unstarted": unstarted.Count, "program_unstarted_first": unstarted.First}
	if refusal, named := toolrejection.Amend(settleErr); refusal != nil {
		maps.Copy(refusal.Data, data)
		return named
	}
	out.WithLock(func(out *tools.ToolInvocationOut) {
		out.Facts = out.Facts.WithFeedback(policycode.CommandEndedWithTurn, data, nil)
	})
	return settleErr
}

// stateDatabaseLimits puts the files the program's database statements left
// out at the resource limit on the call's result, keeping narrowing guidance
// conditional on every omission being prefix-addressable.
func stateDatabaseLimits(e *programEvaluation) {
	out, limited := e.callTC.Effects.Out, e.run.tc.Effects.DatabaseLimits
	files, prefix := limited.Summary()
	if out == nil || files == 0 {
		return
	}
	out.Facts = out.Facts.WithFeedback(policycode.CommandDatabaseLimitedFiles, map[string]any{
		"database_limited_files":  files,
		"database_limited_prefix": prefix,
	}, nil)
}

// waitedFor states what a wait is on. A clock relation counts as the time.
func waitedFor(state commandprogram.WaitState) toolpresentation.ProgramWait {
	subjects := recordrelations.Subjects(state.Relations)
	changes := slices.DeleteFunc(slices.Clone(subjects), func(subject string) bool { return subject == recordrelations.TimeSubject })
	return toolpresentation.ProgramWait{
		Jobs: len(state.Jobs) > 0, Timed: !state.Until.IsZero() || len(changes) < len(subjects), Subjects: changes,
	}
}

// parkProgram ends the call's turn on the session's wait lease. The program
// keeps running under supervision; its end settles the lease. A wait that
// ended before the park claimed it returns waitEnded=true so the caller can
// collect the inline result; a session that cannot park keeps existing behavior.
func (r *ProgramRuntime) parkProgram(callCtx context.Context, e *programEvaluation, ending *programEnding, blocked *blockedWait) (string, bool, bool) {
	if r.Parking == nil || callCtx.Err() != nil {
		return "", false, false
	}
	select {
	case <-ending.done:
		// The program ended before the park; the result belongs to the call.
		return "", false, true
	default:
	}
	run := e.run
	programID := run.root.Identity.ProgramID
	statement := run.source
	waitsFor := toolpresentation.ProgramWait{Jobs: true}
	var wakeUntil time.Time
	claim := e.park.claimProgram
	if blocked != nil {
		statement = blocked.state.Statement
		wakeUntil = blocked.state.Until
		waitsFor = waitedFor(blocked.state)
		claim = func() bool { return e.park.claim(blocked) }
	}
	planCtx := context.WithoutCancel(callCtx)
	e.park.planWith(func(state commandprogram.WaitState) json.RawMessage {
		return recordStoredResume(planCtx, r, run, state)
	})
	settleCtx := context.WithoutCancel(callCtx)
	var stored json.RawMessage
	parked, err := r.Parking.ParkProgram(callCtx, e.callTC, tools.ProgramPark{
		ProgramID: programID, Reason: waitsFor.Label(),
		Claim: claim, OnWorkers: e.park.onWorkers,
		Resume: func() json.RawMessage {
			stored = e.park.currentResume()
			return stored
		},
		Detach: func(context.Context) (tools.PromotedProgram, error) {
			return r.continueParkedAsJob(settleCtx, e, ending)
		},
		Interrupt: func(ctx context.Context) tools.ProgramReceipt { return r.interruptProgram(ctx, run, ending) },
	})
	if err != nil {
		e.park.release()
		if errors.Is(err, tools.ErrWaitEnded) {
			return "", false, true
		}
		if !errors.Is(err, tools.ErrParkUnavailable) {
			slog.WarnContext(callCtx, "command program stays in the foreground", "program_id", programID, "error", err)
		}
		return "", false, false
	}
	e.call.detach()
	e.park.keepWith(stored, func(resume json.RawMessage) {
		if err := parked.KeepResume(settleCtx, resume); err != nil {
			slog.WarnContext(settleCtx, "parked program's lease keeps an older resume command", "program_id", programID, "error", err)
		}
	})
	go func() {
		<-ending.done
		settleParked(r, settleCtx, run, ending, parked)
	}()
	e.stages.OnWentOn(func() { r.promoteParked(settleCtx, e, ending, parked) })
	if out := e.callTC.Effects.Out; out != nil {
		out.MergeChild(settleCtx, run.tc.Effects.Out.TakeCommitted(), tools.MergeProgram)
		if receipt, err := r.Recorder.ActivitySummary(callCtx, run.tc.Identity.SessionID, programID); err == nil {
			out.CommandProgram = &receipt
		}
	}
	storeLateEdits(settleCtx, r.Effects, run)
	e.observeRunningConfinement("")
	stateProgramFeedback(e)
	e.run.tc.Effects.LeftOut.State(e.callTC.Effects.Out)
	result := ParkedProgramResult{ProgramID: programID, State: "parked", Reason: statement, LeaseID: parked.LeaseID()}
	if !wakeUntil.IsZero() {
		result.WakeAt = wakeUntil.UTC().Format(time.RFC3339)
	}
	content, err := literaljson.Marshal(result)
	if err != nil {
		return "", false, false
	}
	return string(content), true, false
}

// interruptProgram stops a parked program at its waiting statement and
// returns how it ended. A program that does not unwind within the grace is
// reported from its receipts.
func (r *ProgramRuntime) interruptProgram(ctx context.Context, run *programRun, ending *programEnding) tools.ProgramReceipt {
	reason := tools.ProgramEndReasonFromContext(ctx)
	if interruptForeground(ctx, r.Supervisor, r.clock(), run.root.Identity.ProgramID, ending) {
		r.recordDetachedSettlement(context.WithoutCancel(ctx), run, ending)
		state := foregroundEnd(ending.settlement.outcome.State, ending.settlement.foreground)
		if content, endReason, err := ending.contentFor(state, reason); err == nil {
			return tools.ProgramReceipt{
				State:     state,
				EndReason: endReason,
				Result:    r.renderParkedResult(context.WithoutCancel(ctx), run, content, raisedFacts(run), ending.feedback),
				Shown:     ending.shownEnds(run),
			}
		}
	}
	outcome, published, err := recordedOutcome(context.WithoutCancel(ctx), r.Recorder, run.tc.Identity.SessionID, run.root.Identity.ProgramID)
	if err != nil {
		slog.WarnContext(ctx, "how an interrupted program ended cannot be read", "program_id", run.root.Identity.ProgramID, "error", err)
		return tools.ProgramReceipt{}
	}
	outcome.BackgroundJobs = ending.jobs()
	receipt, err := recordedReceiptFor(outcome, published, api.CommandProgramStateInterrupted, reason)
	if err != nil {
		slog.WarnContext(ctx, "an interrupted program's result cannot be written", "program_id", run.root.Identity.ProgramID, "error", err)
	}
	return receipt
}

// interruptForeground interrupts a program's foreground and reports whether it
// ended within the grace.
func interruptForeground(ctx context.Context, supervisor *ProgramSupervisor, clock commandprogram.Clock, programID string, ending *programEnding) bool {
	supervisor.Interrupt(programID)
	expired := make(chan struct{})
	stop := clock.AfterFunc(interruptGrace, func() { close(expired) })
	defer stop()
	select {
	case <-ending.done:
		return true
	case <-ctx.Done():
	case <-expired:
	}
	return false
}

// foregroundEnd is how a program's foreground ended. The stored state stays
// active until its last job ends, so seen, which is how the host saw the
// foreground end, answers for it until then. An active answer means that no one
// saw it end.
func foregroundEnd(stored, seen api.CommandProgramState) api.CommandProgramState {
	if stored.IsActive() && seen != "" {
		return seen
	}
	return stored
}

func (r *ProgramRuntime) recordDetachedSettlement(ctx context.Context, run *programRun, ending *programEnding) {
	ending.recordOnce.Do(func() {
		r.recordParkedRun(ctx, run)
		run.reported.Store(true)
		ending.feedback = recordDetachedEffects(ctx, r.Effects, run, observationFact(run.window.fact()))
		ending.fires = ending.takeFires(run)
		r.reviewDetachedPathRefusals(ctx, run)
	})
}

// recordParkedRun records the run evidence an inline call would have stamped.
func (r *ProgramRuntime) recordParkedRun(ctx context.Context, run *programRun) {
	recordDetachedRun(ctx, r.SourceRuns, r.Sessions, run.tc.Identity.SessionID, run.tool, run.tc.Effects.Out.SourceRun)
}

// recordDetachedRun records source-run evidence for a program whose settlement
// no longer reaches its call's result.
func recordDetachedRun(ctx context.Context, sourceRuns SourceRunRecorder, sessions SessionOwners, sessionID, tool string, capture *tools.SourceRunCapture) {
	if sourceRuns == nil || sessions == nil || capture == nil {
		return
	}
	sess, err := sessions.Get(ctx, sessionID)
	if err != nil || sess == nil {
		return
	}
	sourceRuns.RecordSourceRunEvidence(ctx, sess.ID, sess, tool, *capture)
}

// recordDetachedEffects commits the effects recorded after the program's tool
// result was published, and returns what the program raised meanwhile.
func recordDetachedEffects(ctx context.Context, effects tools.ProgramEffectSink, run *programRun, observed *api.ActionFact) guidance.ToolResultFacts {
	run.tc.StateSyntaxFindings(ctx)
	raised := run.tc.Effects.Out.TakeFeedback()
	committed := run.tc.Effects.Out.TakeCommitted()
	late := tools.ProgramEffects{
		FilesChanged: committed.FilesChanged(), RecordsChanged: committed.RecordsWritten(), WorkerStarts: committed.WorkerStarts(), Notes: committed.Notes(), FileEdits: committed.FileEdits, OmittedEdits: committed.OmittedEdits,
		SourceContext: committed.SourceContext, Observation: observed, WorkerReport: committed.WorkerReport,
		TurnEffect: committed.TurnEffect, OverlayPromotion: committed.OverlayPromotion,
	}
	if effects != nil && !late.Empty() {
		effects.AppendProgramEffects(ctx, run.tc.Identity.SessionID, run.tc.Identity.ToolCallID, late)
	}
	return raised.Merge(committed.Facts)
}

// storeLateEdits stores the edits of a program whose call has returned as soon as
// each of its stages ends.
func storeLateEdits(ctx context.Context, effects tools.ProgramEffectSink, run *programRun) {
	if effects == nil {
		return
	}
	run.tc.Effects.Out.StoreEditsWith(ctx, func(ctx context.Context, edits *tools.ToolInvocationOut) {
		effects.AppendProgramEffects(ctx, run.tc.Identity.SessionID, run.tc.Identity.ToolCallID, tools.ProgramEffects{
			FilesChanged: edits.FilesChanged(), FileEdits: edits.FileEdits, OmittedEdits: edits.OmittedEdits, SourceContext: edits.SourceContext,
		})
	})
}

// lateJobFeedback commits what a program's job did after the program's own
// result was taken, and returns what it raised. Before that, the program's
// result tells it.
func lateJobFeedback(ctx context.Context, effects tools.ProgramEffectSink, run *programRun) []api.ToolFeedback {
	if !run.reported.Load() {
		return nil
	}
	return recordDetachedEffects(ctx, effects, run, nil).Feedback
}

// recordLateObservation commits an observation gap when a detached job launches
// an external process after foreground evaluation settled the window.
func recordLateObservation(ctx context.Context, effects tools.ProgramEffectSink, run *programRun) {
	if obs := observationFact(run.window.lateFact()); obs != nil && effects != nil {
		effects.AppendProgramEffects(context.WithoutCancel(ctx), run.tc.Identity.SessionID, run.tc.Identity.ToolCallID, tools.ProgramEffects{
			Observation: obs,
		})
	}
}

// ReceiptResult is how a program ended as its durable receipts record it, for
// a program whose live result the host no longer holds, such as one a restart
// interrupted. A program without receipts returns tools.ErrProgramUnreported.
func (r *ProgramRuntime) ReceiptResult(ctx context.Context, sessionID, programID string) (tools.ProgramReceipt, error) {
	return r.LostResult(ctx, sessionID, programID, nil)
}

// LostResult is ReceiptResult for a parked program a restart ended. stored is
// what storedResume returned when it parked.
func (r *ProgramRuntime) LostResult(ctx context.Context, sessionID, programID string, stored json.RawMessage) (tools.ProgramReceipt, error) {
	if r == nil || r.Recorder == nil {
		return tools.ProgramReceipt{}, fmt.Errorf("%w: command program runtime is not configured", tools.ErrProgramUnreported)
	}
	outcome, published, err := recordedOutcome(ctx, r.Recorder, sessionID, programID)
	if err != nil {
		return tools.ProgramReceipt{}, err
	}
	if outcome.State == api.CommandProgramStateInterrupted {
		if outcome.Resume, err = lostResume(ctx, r, programID, stored); err != nil {
			return tools.ProgramReceipt{}, err
		}
	}
	return recordedReceipt(outcome, published, "")
}

// recordedReceipt is the answer of a program's stored outcome. It has a result
// if the foreground ended, as stored or as seen by the host, and its output is
// published.
func recordedReceipt(outcome ProgramOutcome, published bool, seen api.CommandProgramState) (tools.ProgramReceipt, error) {
	return recordedReceiptFor(outcome, published, seen, "")
}

func recordedReceiptFor(outcome ProgramOutcome, published bool, seen api.CommandProgramState, reason tools.ProgramEndReason) (tools.ProgramReceipt, error) {
	ended := foregroundEnd(outcome.State, seen)
	if ended.IsActive() || !published {
		return tools.ProgramReceipt{State: ended}, nil
	}
	endReason := applyEndReason(&outcome, ended, reason)
	content, err := literaljson.Marshal(outcome)
	return tools.ProgramReceipt{State: ended, EndReason: endReason, Result: string(content)}, err
}

func applyEndReason(outcome *ProgramOutcome, ended api.CommandProgramState, reason tools.ProgramEndReason) tools.ProgramEndReason {
	if ended != api.CommandProgramStateInterrupted {
		return ""
	}
	if reason == tools.ProgramEndPhaseAdvanced {
		outcome.Outcome = string(tools.ProgramEndPhaseAdvanced)
		outcome.StopCode = ""
		outcome.Refusal = nil
		return reason
	}
	if outcome.StopCode == "" {
		outcome.StopCode = policycode.ToolOwnerInterrupted.String()
	}
	return ""
}

// recordedOutcome reads a program's outcome from its receipts, and whether the
// output of a completed program is published.
func recordedOutcome(ctx context.Context, recorder *invocation.SQLRecorder, sessionID, programID string) (ProgramOutcome, bool, error) {
	projection, err := recorder.ProjectProgram(ctx, sessionID, programID, receiptNonzeroExecutions)
	if errors.Is(err, invocation.ErrProgramNotFound) {
		return ProgramOutcome{}, false, fmt.Errorf("%w: %w", tools.ErrProgramUnreported, err)
	}
	if err != nil {
		return ProgramOutcome{}, false, err
	}
	published := true
	if projection.Program.State == api.CommandProgramStateCompleted {
		pending, err := recorder.ProgramPublicationPending(ctx, sessionID, programID)
		if err != nil {
			return ProgramOutcome{}, false, err
		}
		published = !pending
	}
	outcome, err := projectProgramOutcome(programID, projection)
	if err != nil {
		return ProgramOutcome{}, false, err
	}
	outcome.Status, outcome.StopCode = 130, projection.Program.StopCode
	outcome.Outputs = projection.Program.Outputs
	for _, window := range outcome.Outputs {
		if window.Stream == "stdout" {
			outcome.StdoutRef = window.Ref
		} else {
			outcome.StderrRef = window.Ref
		}
		outcome.Truncated = outcome.Truncated || window.Truncated
	}
	if status := projection.Program.StatusCode; status != nil {
		outcome.Status = *status
	}
	return outcome, published, nil
}

// finish evaluates, settles and projects the program's terminal facts.
func (r *ProgramRuntime) finish(e *programEvaluation) (programSettlement, error) {
	run, ctx := e.run, e.ctx
	defer e.call.end()
	var evaluated commandprogram.ProgramOutcome
	checkCtx, checked := e.checks.readProgram(ctx, e.sources)
	result, evalErr := r.Supervisor.RunProgram(checkCtx, run.root, func(ctx context.Context) (toolcontract.ProducerResult, error) {
		var err error
		evaluated, err = r.Evaluate(ctx, e.plan, e.ports)
		err = nameOwnerStop(run.tool, &evaluated, err)
		return evaluatedResult(evaluated), err
	})
	e.park.settle()
	// Attribution ends with evaluation: a detached job must not hold other
	// sessions' attribution or claim a person's edits for its whole life.
	run.window.reportSavesDuring(ctx, run.tc, r.SavesDuring)
	run.window.settle(ctx)
	run.window.window.stateChanges(ctx, run.tc, r.Effects)
	invocationErr := e.invokeSettlement(ctx)
	settled := make(chan error, 1)
	lifetime := &programLifetime{release: e.release}
	defer lifetime.callerDone()
	settler := objective.Settler{Recorder: r.Recorder, ProgressStore: r.ProgressStore}
	delayed := newDelayedVerificationHook(run, e, settler, r.SourceRuns, r.Sessions, evaluated.HasUnrecordedLostFailure)
	r.Supervisor.AfterJobs(run.root.Identity.ProgramID, func(stopped bool) {
		checked(context.WithoutCancel(ctx))
		recordLateObservation(ctx, r.Effects, run)
		settlement, err := settleProgram(ctx, r.Recorder, run, result, evaluated, stopped)
		err = errors.Join(invocationErr, err)
		settled <- err
		delayed.onAfterJobs(ctx, settlement, err)
		lifetime.settled()
	})
	var settleErr error
	settledNow := false
	select {
	case settleErr = <-settled:
		settledNow = true
	default:
		// & jobs still run under supervision; the program settles when they end.
		settleErr = invocationErr
	}
	feedbackCtx := ctx
	if errors.Is(evalErr, ErrProgramInterrupted) {
		// The interruption canceled the program; its refusal still renders.
		feedbackCtx = context.WithoutCancel(ctx)
		ran, err := r.Recorder.InterruptedCallRan(feedbackCtx, run.tc.Invocation.ID)
		if err != nil {
			return programSettlement{}, errors.Join(evalErr, settleErr, err)
		}
		if reject := toolrejection.AsToolReject(evalErr); reject != nil && reject.Code == policycode.ToolOwnerInterrupted {
			maps.Copy(reject.Data, invocation.InterruptedCallFacts(run.tool, ran))
		}
	}
	var missing *commandprogram.ResultNotRecorded
	if errors.As(evalErr, &missing) {
		if ctx.Err() != nil || result.Terminal == toolcontract.ProducerInterrupted {
			return programSettlement{}, errors.Join(ctx.Err(), evalErr, settleErr)
		}
		if reject := toolrejection.AsToolReject(evalErr); result.Terminal == toolcontract.ProducerRefused && reject != nil {
			return programSettlement{}, e.unrecordedRefusal(feedbackCtx, reject, errors.Join(evalErr, settleErr))
		}
		failure := toolrejection.OwnerFailure(run.tool, run.tool, missing)
		if missing.Redirect != "" {
			failure.Data["command_redirect_outcome"] = missing.Redirect
		} else if missing.Result.Terminal == toolcontract.ProducerCompleted {
			failure.Data["command_exit_recorded"] = true
			failure.Data["command_exit_status"] = missing.Result.Status
		}
		return programSettlement{}, errors.Join(failure, evalErr, settleErr)
	}
	jobs := r.Supervisor.Jobs(run.root.SessionID, run.tc.Identity.ProjectID)
	unstarted := run.unstartedStatements(evaluated.Starts.Unstarted(jobs.startedJobs(ctx)...))
	settleErr = stateTurnDecided(run.tc.Effects.Out, evaluated, unstarted, settleErr)
	refusal, releaseFeedback, feedbackErr := r.feedback(feedbackCtx, run, e.dispatcher, e.stderr, unstarted, evalErr)
	if feedbackErr != nil || settleErr != nil {
		abandonErr := abandonProgramPublication(context.WithoutCancel(ctx), r, run)
		releaseFeedback()
		return programSettlement{}, errors.Join(settleEvalErr(evalErr, settleErr), feedbackErr, settleErr, abandonErr)
	}
	facts := receiptFacts{
		refusal:        refusal,
		cpuUnmeasured:  evaluated.CPUTimeUnmeasured,
		resume:         screenResume(context.WithoutCancel(ctx), r.Projector, run, evaluated.Resume),
		sourceWindow:   run.window.fact(),
		drafts:         run.drafts.Unsaved(),
		verified:       run.tc.Execution.VerificationCheck,
		checks:         e.checks,
		backgroundJobs: reserveBackgroundJobs(ctx, r.Supervisor, r.DerivedWatches, e),
	}
	if out := run.tc.Effects.Out; out != nil {
		var ended []string
		out.WithLock(func(out *tools.ToolInvocationOut) {
			facts.signaled, facts.notStarted = slices.Clone(out.Command.Signaled), slices.Clone(out.Command.NotStarted)
			ended = slices.Clone(out.Command.EndedJobs)
		})
		screenSignaled(context.WithoutCancel(ctx), r.Projector, run, facts.signaled)
		screenUnstarted(context.WithoutCancel(ctx), r.Projector, run, facts.notStarted)
		facts.endedJobs = fitEndedJobs(endedJobs(context.WithoutCancel(ctx), r.Supervisor, run, ended), CommandOutputBudget(run.tc.Host.ModelContextWindow)/2)
		facts.omittedEnded = len(ended) - len(facts.endedJobs)
	}
	if run.window.launchedExternal() {
		facts.unlisted = []string{UnlistedExternalProcessWrites}
	}
	// Settlement and bounded result projection survive cancellation; they cannot
	// start another program operation.
	outcome, outcomeFacts, err := r.outcome(context.WithoutCancel(ctx), run, e.outputs, result, e.stdout, e.stderr, e.scope, facts)
	if err != nil {
		abandonErr := abandonProgramPublication(context.WithoutCancel(ctx), r, run)
		releaseFeedback()
		return programSettlement{}, errors.Join(err, abandonErr)
	}
	outcomeFacts.hasLostFailure = outcomeFacts.hasLostFailure || evaluated.HasUnrecordedLostFailure()
	if refusal != nil && outcome.State == api.CommandProgramStateRejected {
		run.tc.Effects.Out.ProgramRefusal = &tools.ProgramRefusalVisibility{
			Code:            refusal.Code,
			BeforeAdmission: !outcomeFacts.hasAdmittedActivity && outcome.CompletedEffects == 0 && outcome.UncertainEffects == 0,
		}
	}
	comparison := completedComparison(result)
	if settledNow {
		recordProgramAttempt(r.FailureTracker, e.failureAttempt, ctx, outcome, comparison)
		stampProgramRun(ctx, run.tc, run.source, e.paths, outcome, outcomeFacts, e.sources, e.checks)
		decision, err := settler.SettleProgram(context.WithoutCancel(ctx), e.objectiveBinding, run.tc, e.checks.objectiveOutcome(outcome, outcomeFacts.hasAdmittedActivity))
		if err != nil {
			releaseFeedback()
			return programSettlement{}, err
		}
		if run.tc.Execution.VerificationCheck && run.tc.Effects.Out.SourceRun != nil {
			outcome.Outcome = run.tc.Effects.Out.SourceRun.Verdict
			if e.checks.stated.OnlyBookkeeping() {
				outcome.Outcome = api.SourceVerdictUnverifiable
			}
			outcome.Verification = e.checks.verification(outcome.ProgramID, outcome.Outcome, decision)
			_, _, outcome.Verification.SourceChanged = e.sources.version()
			e.checks.stateRelated(run.tc.Effects.Out)
		}
	} else {
		delayed.onOutcome(ctx, outcome, outcomeFacts)
	}
	settlement := programSettlement{
		outcome: outcome, unstarted: unstarted, comparison: comparison,
		foreground: foregroundSettlement(run, result, evaluated, false).State,
	}
	if refusal != nil {
		settlement.releaseFeedback = sync.OnceFunc(releaseFeedback)
	} else {
		releaseFeedback()
	}
	return settlement, nil
}

// nameOwnerStop gives a host failure that carries no code of its own one.
func nameOwnerStop(tool string, evaluated *commandprogram.ProgramOutcome, err error) error {
	if err == nil || evaluated.Stop == nil || evaluated.Stop.Kind != commandprogram.StopOwner || !evaluated.Stop.Result.StopCode.IsZero() {
		return err
	}
	evaluated.Stop.Result.StopCode = policycode.ToolOwnerFailed
	return toolrejection.OwnerFailure(tool, tool, errors.New("the host could not complete command evaluation"))
}

// invokeSettlement does the work left for the end of the call. When the call has
// already answered, the log is the only report.
func (e *programEvaluation) invokeSettlement(ctx context.Context) error {
	if e.settleInvocation == nil {
		return nil
	}
	err := e.settleInvocation(context.WithoutCancel(ctx))
	if err != nil {
		slog.WarnContext(ctx, "work left for the end of the command failed", "error", err)
	}
	return err
}

func settleEvalErr(evalErr, settleErr error) error {
	if settleErr == nil {
		return nil
	}
	return evalErr
}

// programLifetime releases a program's plan and frame once both the tool call
// has finished with them and the program (with its & jobs) has settled.
type programLifetime struct {
	mu                     sync.Mutex
	callerFinished, isDone bool
	release                func()
}

func (l *programLifetime) callerDone() {
	l.mu.Lock()
	l.callerFinished = true
	done := l.isDone
	l.mu.Unlock()
	if done {
		l.release()
	}
}

func (l *programLifetime) settled() {
	l.mu.Lock()
	l.isDone = true
	finished := l.callerFinished
	l.mu.Unlock()
	if finished {
		l.release()
	}
}

// programOutcomeVerdict settles a program's verdict from its structured exit
// facts. A program whose final status is zero still failed when an unhandled
// execution inside it failed and its status was lost (excluding handled
// failures, catalog comparison/nothing-found exits, and consumer-closed pipes).
// When the settled failure facts could not be read, the verdict is unverifiable.
func programOutcomeVerdict(outcome ProgramOutcome, facts programOutcomeFacts) string {
	if outcome.Status != 0 || facts.hasLostFailure {
		return api.SourceVerdictFailed
	}
	if facts.verdictUnreadable {
		return api.SourceVerdictUnverifiable
	}
	return api.SourceVerdictPassed
}

// stampProgramRun states the settled program's run for verification evidence.
// The run is what the program's verify commands judged, or the whole program
// when it has none. A verdict of checks that did not all run on one source
// version, and a pass of a program the host stopped, are unverifiable. A check
// that started in another state, or checks that ran in different folders, are
// recorded as the whole program: one text and one folder would not say what ran.
// Checks that judged only changes of the session's own records checked nothing,
// so the run is no check.
// A program whose & jobs outlive its call is stamped once they settle.
func stampProgramRun(ctx context.Context, tc tools.ToolContext, source string, paths *projectpaths.ProgramPaths, outcome ProgramOutcome, facts programOutcomeFacts, sources *checkSources, checks *programChecks) {
	if tc.Effects.Out == nil {
		return
	}
	command, status, verdict, cwd := source, outcome.Status, programOutcomeVerdict(outcome, facts), paths.Cwd().DisplayPath
	stopped := outcome.State == api.CommandProgramStateInterrupted || (outcome.Refusal != nil && verdict != api.SourceVerdictFailed)
	if checked := checks.verdict(); checked != nil {
		command, status, verdict = checked.Text, checked.Status, checked.Verdict
		if checked.Whole {
			command = source
		}
		if checked.Directory != "" {
			cwd = checkDirectory(ctx, paths, checked.Directory)
		}
		stopped = outcome.State == api.CommandProgramStateInterrupted || (outcome.Refusal != nil && verdict != api.SourceVerdictFailed)
	}
	isCheck := tc.Execution.VerificationCheck && !checks.stated.OnlyBookkeeping()
	identity, start, changed := sources.version()
	if changed || stopped {
		verdict = api.SourceVerdictUnverifiable
	}
	capture := &tools.SourceRunCapture{
		CheckID: tc.Identity.ToolCallID, ProgramID: outcome.ProgramID, IsCheck: isCheck,
		Command: command, ExitCode: status, Verdict: verdict, Cwd: cwd,
		UserIntentID: tc.Turn.UserIntentID, WorkflowRunID: tc.Turn.WorkflowRunID,
		VerificationStart: start,
	}
	capture.SourceRevision, capture.SourceRootDigest = identity.Revision, identity.Root
	tc.Effects.Out.SourceRun = capture
	if isCheck && verdict == api.SourceVerdictUnverifiable {
		tc.Effects.Out.Facts = guidance.ToolResultFacts{}.WithCode(policycode.VerifyUnverifiable).Merge(tc.Effects.Out.Facts)
	}
}

func toObjectiveOutcome(outcome ProgramOutcome, hasAdmittedActivity bool) objective.TerminalOutcome {
	refusalCode := ""
	if outcome.Refusal != nil {
		refusalCode = outcome.Refusal.Code
	}
	return objective.TerminalOutcome{
		ProgramID:           outcome.ProgramID,
		State:               string(outcome.State),
		Status:              outcome.Status,
		StdoutRef:           outcome.StdoutRef,
		StderrRef:           outcome.StderrRef,
		DetailRef:           outcome.DetailRef,
		HasAdmittedActivity: hasAdmittedActivity,
		CompletedEffects:    outcome.CompletedEffects,
		UncertainEffects:    outcome.UncertainEffects,
		NonzeroCount:        len(outcome.NonzeroExecutions),
		RefusalCode:         refusalCode,
	}
}

// delayedVerificationHook settles verification and objectives for a program
// whose & jobs outlive its call, from the state settleProgram recorded.
type delayedVerificationHook struct {
	mu                    sync.Mutex
	run                   *programRun
	paths                 *projectpaths.ProgramPaths
	sources               *checkSources
	checks                *programChecks
	binding               *invocation.ProgramObjectiveBinding
	settler               objective.Settler
	sourceRuns            SourceRunRecorder
	sessions              SessionOwners
	unrecordedLostFailure func() bool
	// facts belongs to outcome.
	facts   programOutcomeFacts
	outcome *ProgramOutcome
	settled *toolcontract.ProgramSettlement
}

func newDelayedVerificationHook(
	run *programRun,
	eval *programEvaluation,
	settler objective.Settler,
	sourceRuns SourceRunRecorder,
	sessions SessionOwners,
	unrecordedLostFailure func() bool,
) *delayedVerificationHook {
	return &delayedVerificationHook{
		run:                   run,
		paths:                 eval.paths,
		sources:               eval.sources,
		checks:                eval.checks,
		binding:               eval.objectiveBinding,
		settler:               settler,
		sourceRuns:            sourceRuns,
		sessions:              sessions,
		unrecordedLostFailure: unrecordedLostFailure,
	}
}

// onAfterJobs receives the program's recorded settlement. A program whose
// settlement failed to record has no settled state to evidence.
func (h *delayedVerificationHook) onAfterJobs(ctx context.Context, settlement toolcontract.ProgramSettlement, err error) {
	if err != nil {
		slog.WarnContext(ctx, "delayed verification has no settled program state", "error", err)
		return
	}
	h.mu.Lock()
	h.settled = &settlement
	out := h.outcome
	h.outcome = nil
	h.mu.Unlock()
	if out != nil {
		h.settle(ctx, *out, settlement)
	}
}

func (h *delayedVerificationHook) onOutcome(ctx context.Context, outcome ProgramOutcome, facts programOutcomeFacts) {
	h.mu.Lock()
	h.facts = facts
	if settled := h.settled; settled != nil {
		h.mu.Unlock()
		h.settle(ctx, outcome, *settled)
		return
	}
	outCopy := outcome
	h.outcome = &outCopy
	h.mu.Unlock()
}

func (h *delayedVerificationHook) settle(ctx context.Context, out ProgramOutcome, settlement toolcontract.ProgramSettlement) {
	out.State = settlement.State
	if settlement.Status != nil {
		out.Status = *settlement.Status
	}
	settleCtx := context.WithoutCancel(ctx)
	tc := h.run.tc
	facts := h.facts
	if out.Status == 0 && !facts.hasLostFailure {
		if h.unrecordedLostFailure != nil && h.unrecordedLostFailure() {
			facts.hasLostFailure = true
		} else if h.settler.Recorder == nil {
			facts.verdictUnreadable = true
		} else if lost, err := invocation.CountProgramLostFailures(settleCtx, h.settler.Recorder, out.ProgramID); err != nil {
			slog.WarnContext(settleCtx, "delayed verification lost-failure read failed", "program_id", out.ProgramID, "error", err)
			facts.verdictUnreadable = true
		} else if lost > 0 {
			facts.hasLostFailure = true
		}
	}
	tc.Effects.Out = &tools.ToolInvocationOut{}
	stampProgramRun(settleCtx, tc, h.run.source, h.paths, out, facts, h.sources, h.checks)
	if _, err := h.settler.SettleProgram(settleCtx, h.binding, tc, h.checks.objectiveOutcome(out, facts.hasAdmittedActivity)); err != nil {
		slog.WarnContext(settleCtx, "delayed verification objective settlement failed", "program_id", out.ProgramID, "error", err)
	}
	recordDetachedRun(settleCtx, h.sourceRuns, h.sessions, tc.Identity.SessionID, h.run.tool, tc.Effects.Out.SourceRun)
}
