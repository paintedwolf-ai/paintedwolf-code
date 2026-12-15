package command

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// RunningProgramResult identifies the original program; no statements are replayed.
type RunningProgramResult struct {
	ProgramID     string                     `json:"program_id"`
	State         string                     `json:"state"`
	Handle        string                     `json:"handle"`
	OutputPath    string                     `json:"output_path,omitempty"`
	NextRequest   *recall.RecordContinuation `json:"next_request,omitempty"`
	WatchHandle   string                     `json:"watch_handle,omitempty"`
	WaitCondition *awaitstore.Condition      `json:"wait_condition,omitempty"`
	OutputCursor  int64                      `json:"output_cursor"`
}

func (r *ProgramRuntime) continueProgram(ctx context.Context, e *programEvaluation, ending *programEnding, startedAt time.Time) (string, error) {
	run := e.run
	pendingDest := strings.TrimSpace(run.tc.Execution.PendingSaveAs)
	var pendingPersistErr error
	if pendingDest != "" {
		if persistErr := persistPendingVerify(ctx, r, run); persistErr != nil {
			pendingPersistErr = persistErr
			run.tc.Execution.PendingSaveAs = ""
		}
	}
	handle, stamped, err := r.startProgramJob(ctx, e, ending, startedAt, nil)
	if err != nil {
		if !errors.Is(err, errProgramOutputDetached) {
			r.interruptProgram(ctx, run, ending)
			go func() {
				<-ending.done
				ending.releaseNotices()
			}()
		}
		return "", err
	}
	e.call.detach()
	if out := e.callTC.Effects.Out; out != nil {
		out.MergeChild(run.tc.Effects.Out.TakeCommitted(), tools.MergeProgram)
		if projection, err := r.Recorder.ProjectProgram(ctx, run.tc.Identity.SessionID, run.root.Identity.ProgramID, 1); err == nil {
			out.CommandProgram = &projection.Program
		}
	}
	e.observeRunningConfinement()
	if out := e.callTC.Effects.Out; out != nil {
		if stamped.Observation.Applied {
			out.Facts.Confine.Refusals = confine.SandboxRefusals{}
		}
		out.Facts = tools.ApplyRefusalFacts(out.Facts, stamped)
	}
	running, err := r.runningProgramResult(ctx, e, handle)
	if err != nil {
		return "", err
	}
	if pendingPersistErr != nil {
		running = scratchexport.AttachPendingExportFailure(running, pendingDest, pendingPersistErr)
	}
	return running, nil
}

// errProgramOutputDetached reports a job that started but could not take over
// the program's output; the job has already interrupted the program.
var errProgramOutputDetached = errors.New("program output could not follow its job")

// startProgramJob continues a running program as a background job that
// carries its stages and output, and returns the job's handle.
func (r *ProgramRuntime) startProgramJob(ctx context.Context, e *programEvaluation, ending *programEnding, startedAt time.Time, delivery <-chan bool) (string, confine.StampedRefusal, error) {
	run := e.run
	supervisor := r.Supervisor
	programID := run.root.Identity.ProgramID
	attached := make(chan error, 1)
	registry, session := r.Supervisor.Background, run.tc.Identity.SessionID
	var stamped confine.StampedRefusal
	handle, err := e.stages.bind(func(history bgprocess.ProgramHistory, observed confine.SandboxRefusals) (string, error) {
		stamped = confine.StampRefusal(run.tool, session, history.Boundary, confine.RefusalContext{
			MediatedNetwork:        history.Network,
			RemotePackageExecution: history.Report.RemotePackageExecution,
			Running:                true,
			Refusals:               observed,
			GitTransports:          history.GitTransports,
		})
		cwdDisplay := e.paths.Cwd().DisplayPath
		if abs := e.paths.Cwd().Abs; abs != "" {
			cwdDisplay = commandDirDisplay(run.tc, abs)
		}
		return registry.StartProgram(ctx, bgprocess.ProgramJobSpec{
			SessionID: session, RootSessionID: run.tc.ChatSessionID(),
			ProjectID: run.tc.Identity.ProjectID, Cwd: cwdDisplay,
			CommandLine: run.source, OriginTool: run.tool, ToolCallID: run.tc.Identity.ToolCallID,
			ProgramID: programID, ParentReceiptID: run.parentReceipt, StartedAt: startedAt,
			History: history, Continued: true,
			OnStop: func(reason bgprocess.TerminationReason) {
				supervisor.StopProgram(programID, reason)
			},
			Run: func(_ context.Context, stdout, stderr io.Writer) (bgprocess.ProgramJobResult, error) {
				attachErr := errors.Join(e.stdout.follow(stdout), e.stderr.follow(stderr))
				attached <- attachErr
				if attachErr != nil {
					r.Supervisor.Interrupt(run.root.Identity.ProgramID)
				}
				<-ending.done
				r.recordDetachedSettlement(context.WithoutCancel(ctx), run, ending)
				var settledSaveAs string
				if content, contentErr := ending.content(); contentErr == nil && strings.TrimSpace(run.tc.Execution.PendingSaveAs) != "" {
					settledSaveAs = settlePendingVerify(context.WithoutCancel(ctx), r, run, content)
				}
				settled := ending.jobResult(run)
				if settledSaveAs != "" && settled.ProgramReceipt != nil {
					settled.ProgramReceipt.SaveAsResponse = settledSaveAs
				}
				if delivery != nil {
					settled.ExitAlreadyObserved = !<-delivery
				}
				return settled, errors.Join(ending.err, attachErr)
			},
		})
	}, func(handle string) func(bgprocess.ProgramStage) stageSettler {
		return func(stage bgprocess.ProgramStage) stageSettler {
			return registry.AttachProgramStage(context.WithoutCancel(ctx), session, handle, stage)
		}
	})
	if err != nil {
		return "", confine.StampedRefusal{}, err
	}
	if err := <-attached; err != nil {
		return "", confine.StampedRefusal{}, errors.Join(errProgramOutputDetached, err)
	}
	e.waits.promoted(func() func() { return registry.BeginPersonWait(context.WithoutCancel(ctx), session, handle) })
	return handle, stamped, nil
}

func (r *ProgramRuntime) runningProgramResult(ctx context.Context, e *programEvaluation, handle string) (string, error) {
	run := e.run
	outputPath := ""
	if r.Supervisor != nil && r.Supervisor.Background != nil {
		outputPath, _ = r.Supervisor.Background.OutputPathForHandle(run.tc.Identity.SessionID, handle)
	}
	runningResult := RunningProgramResult{
		ProgramID:    run.root.Identity.ProgramID,
		State:        "running",
		Handle:       handle,
		OutputPath:   outputPath,
		OutputCursor: 0,
	}
	if r.DerivedWatches != nil {
		if handoff, ok, hErr := r.DerivedWatches.HandoffCommand(context.WithoutCancel(ctx), e.callTC, handle, 0); hErr == nil && ok {
			wc := handoff.WaitCondition
			runningResult.WatchHandle = handoff.WatchHandle
			runningResult.WaitCondition = &wc
			runningResult.OutputCursor = handoff.OutputCursor
		}
	}
	runningResult.NextRequest = &recall.RecordContinuation{
		Record: recall.RecordRequest{
			View:   "job.output",
			Params: map[string]any{"handle": handle, "cursor": runningResult.OutputCursor},
		},
	}
	result, err := literaljson.Marshal(runningResult)
	return string(result), err
}

func programReceiptCertainty(outcome ProgramOutcome) toolcontract.EffectCertainty {
	if outcome.UncertainEffects > 0 {
		return toolcontract.EffectUnknown
	}
	var certainty toolcontract.EffectCertainty
	if outcome.CompletedEffects > 0 {
		certainty = toolcontract.EffectCompleted
	}
	for _, child := range outcome.NonzeroExecutions {
		switch toolcontract.EffectCertainty(child.EffectCertainty) {
		case toolcontract.EffectUnknown:
			return toolcontract.EffectUnknown
		case toolcontract.EffectAttempted:
			certainty = toolcontract.EffectAttempted
		case toolcontract.EffectCompleted:
			if certainty != toolcontract.EffectAttempted {
				certainty = toolcontract.EffectCompleted
			}
		case toolcontract.NoEffect:
			if certainty == "" {
				certainty = toolcontract.NoEffect
			}
		}
	}
	return certainty
}

func (e *programEnding) jobResult(run *programRun) bgprocess.ProgramJobResult {
	outcome := e.settlement.outcome
	status := outcome.Status
	if e.err != nil && status == 0 {
		status = 1
	}
	state := outcome.State
	if state == "rejected" {
		state = "refused"
	} else if state == "completed" && (e.err != nil || (status != 0 && !e.settlement.comparison)) {
		state = "failed"
	}
	settled := bgprocess.ProgramJobResult{
		ExitCode: status, ActivityState: state, FinishedAt: e.finishedAt, PersonWait: &e.personWait,
	}
	if outcome.ProgramID != "" {
		settled.ProgramReceipt = &bgprocess.ProgramReceipt{
			ProgramID:       outcome.ProgramID,
			StdoutRef:       outcome.StdoutRef,
			StderrRef:       outcome.StderrRef,
			EffectCertainty: string(programReceiptCertainty(outcome)),
		}
	}
	if run != nil && run.tc.Effects.Out != nil {
		run.tc.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) {
			if out.Facts.Confine.Applied {
				obs := out.Facts.Confine
				obs.Running = false
				settled.Observation = &obs
			}
		})
	}
	if e.settlement.releaseFeedback != nil {
		settled.ReleaseNotices = e.releaseNotices
	}
	settled.ProgramStop.Code = outcome.StopCode
	if refusal := outcome.Refusal; refusal != nil {
		settled.ProgramStop.Code, settled.ProgramStop.Feedback = refusal.Code, refusal.Feedback
	}
	return settled
}

// follow replays retained bytes and subscribes under the write lock, so output
// written during promotion is neither lost nor duplicated.
func (s *programStream) follow(writer io.Writer) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.spool != nil {
		reader, err := s.spool.Reader()
		if err != nil {
			return err
		}
		hw, hasHW := writer.(hostOriginWriter)
		if !hasHW || len(s.hostSpans) == 0 {
			if _, err := io.Copy(writer, io.LimitReader(reader, s.size)); err != nil {
				return err
			}
		} else {
			cur := int64(0)
			for _, span := range s.hostSpans {
				if span.start > cur {
					if _, err := io.Copy(writer, io.LimitReader(reader, span.start-cur)); err != nil {
						return err
					}
					cur = span.start
				}
				if span.end > cur {
					buf, err := io.ReadAll(io.LimitReader(reader, span.end-cur))
					if err != nil {
						return err
					}
					if _, err := hw.WriteHost(buf); err != nil {
						return err
					}
					cur = span.end
				}
			}
			if s.size > cur {
				if _, err := io.Copy(writer, io.LimitReader(reader, s.size-cur)); err != nil {
					return err
				}
			}
		}
	}
	s.follower = writer
	return nil
}

func pendingVerifyCoordinator(r *ProgramRuntime) scratchexport.PendingVerifyCoordinator {
	if r == nil {
		return scratchexport.PendingVerifyCoordinator{}
	}
	return scratchexport.PendingVerifyCoordinator{
		Service:        r.ScratchExport,
		OriginLookup:   r.VerifyOrigin,
		SessionDirs:    r.ScratchExportDirs,
		AuthorizeWrite: r.AuthorizeScratchWrite,
		WithSurface:    toolpolicy.ReplaceCoordinatorSurface,
	}
}

func persistPendingVerify(ctx context.Context, r *ProgramRuntime, run *programRun) error {
	if r == nil || run == nil || run.tool != "verify" {
		return nil
	}
	invID := strings.TrimSpace(run.tc.Invocation.ID)
	if invID == "" {
		invID = strings.TrimSpace(run.parentReceipt)
	}
	return pendingVerifyCoordinator(r).PersistPending(context.WithoutCancel(ctx), scratchexport.PersistPendingRequest{
		SessionID:    run.tc.Identity.SessionID,
		InvocationID: invID,
		ProgramID:    run.root.Identity.ProgramID,
		DestRel:      run.tc.Execution.PendingSaveAs,
		ScratchDir:   run.tc.Host.SessionScratchDir,
		MetaDir:      run.tc.Host.SessionScratchExportMetaDir,
		SpillCeiling: int64(run.tc.Host.MaxToolSpillBytes),
		SurfaceID:    run.tc.Turn.TurnSurfaceID,
	})
}

func settlePendingVerify(ctx context.Context, r *ProgramRuntime, run *programRun, settledRaw string) string {
	if r == nil || run == nil || run.tool != "verify" {
		return settledRaw
	}
	invID := strings.TrimSpace(run.tc.Invocation.ID)
	if invID == "" {
		invID = strings.TrimSpace(run.parentReceipt)
	}
	coord := pendingVerifyCoordinator(r)
	if coord.Service == nil {
		coord.Service = run.tc.Host.ScratchExport
	}
	meta := map[string]any{"tool": "verify"}
	if run.tc.Effects.Out != nil && run.tc.Effects.Out.SourceRun != nil {
		meta["verdict"] = run.tc.Effects.Out.SourceRun.Verdict
		meta["exit_code"] = run.tc.Effects.Out.SourceRun.ExitCode
	}
	return coord.SettlePending(ctx, scratchexport.SettleVerifyRequest{
		SessionID:      run.tc.Identity.SessionID,
		InvocationID:   invID,
		ProgramID:      run.root.Identity.ProgramID,
		DestRel:        run.tc.Execution.PendingSaveAs,
		ScratchDir:     run.tc.Host.SessionScratchDir,
		MetaDir:        run.tc.Host.SessionScratchExportMetaDir,
		SpillCeiling:   int64(run.tc.Host.MaxToolSpillBytes),
		SurfaceID:      run.tc.Turn.TurnSurfaceID,
		SettledRaw:     settledRaw,
		Meta:           meta,
		CallAuthorizer: run.tc.Host.AuthorizeScratchWrite,
	})
}
