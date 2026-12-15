package command

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/toolcontract"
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
		if persistErr := (verifySaveAsSettler{rt: r}).persistPending(run); persistErr != nil {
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
					settledSaveAs = (verifySaveAsSettler{rt: r}).settlePending(context.WithoutCancel(ctx), run, content)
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

type refCountLock struct {
	mu   sync.Mutex
	refs int
}

var (
	pendingVerifyLocksMu sync.Mutex
	pendingVerifyLocks   = map[string]*refCountLock{}
)

func lockPendingVerify(programID string) func() {
	pendingVerifyLocksMu.Lock()
	l := pendingVerifyLocks[programID]
	if l == nil {
		l = &refCountLock{}
		pendingVerifyLocks[programID] = l
	}
	l.refs++
	pendingVerifyLocksMu.Unlock()

	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		pendingVerifyLocksMu.Lock()
		l.refs--
		if l.refs == 0 && pendingVerifyLocks[programID] == l {
			delete(pendingVerifyLocks, programID)
		}
		pendingVerifyLocksMu.Unlock()
	}
}

func computeVerifyDestBinding(sessionID, invocationID, argsDigest, destRel string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(strings.TrimSpace(sessionID)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strings.TrimSpace(invocationID)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strings.TrimSpace(argsDigest)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strings.TrimSpace(destRel)))
	return hex.EncodeToString(h.Sum(nil))
}

type verifySaveAsSettler struct {
	rt *ProgramRuntime
}

func (s verifySaveAsSettler) persistPending(run *programRun) error {
	r := s.rt
	if r == nil || run == nil || run.tool != "verify" {
		return nil
	}
	destRel := strings.TrimSpace(run.tc.Execution.PendingSaveAs)
	if destRel == "" {
		return nil
	}
	programID := strings.TrimSpace(run.root.Identity.ProgramID)
	if programID == "" {
		return fmt.Errorf("%w: missing program identity for pending verify save_as", scratchexport.ErrOutcomePersistence)
	}
	unlock := lockPendingVerify(programID)
	defer unlock()

	metaDir := strings.TrimSpace(run.tc.Host.SessionScratchExportMetaDir)
	scratchDir := strings.TrimSpace(run.tc.Host.SessionScratchDir)
	sessionID := strings.TrimSpace(run.tc.Identity.SessionID)
	invID := strings.TrimSpace(run.tc.Invocation.ID)
	if invID == "" {
		invID = strings.TrimSpace(run.parentReceipt)
	}
	if metaDir == "" || scratchDir == "" || sessionID == "" || invID == "" || r.Recorder == nil {
		return fmt.Errorf("%w: missing host metadata or occurrence identity for pending verify save_as", scratchexport.ErrOutcomePersistence)
	}
	dest, err := scratchexport.NormalizeDestination(destRel)
	if err != nil {
		return err
	}
	toolName, argsDigest, ok, recErr := invocation.ReceiptVerifyOrigin(context.Background(), r.Recorder, sessionID, invID)
	if recErr != nil || !ok || toolName != "verify" || strings.TrimSpace(argsDigest) == "" {
		return fmt.Errorf("%w: authoritative verify receipt unavailable", scratchexport.ErrOutcomePersistence)
	}
	return scratchexport.SavePendingVerifyBinding(metaDir, scratchexport.PendingVerifyBinding{
		SessionID:    sessionID,
		InvocationID: invID,
		ProgramID:    programID,
		DestRel:      dest.RelPath,
		DestBinding:  computeVerifyDestBinding(sessionID, invID, argsDigest, dest.RelPath),
	})
}

func (s verifySaveAsSettler) resolveAuthorizer(tc tools.ToolContext, sessionID string) func(context.Context, scratchexport.Destination) error {
	r := s.rt
	if r != nil && r.AuthorizeScratchWrite != nil {
		return func(ctx context.Context, dest scratchexport.Destination) error {
			if tc.Host.AuthorizeScratchWrite != nil {
				if err := tc.Host.AuthorizeScratchWrite(ctx, dest); err != nil {
					return err
				}
			}
			return r.AuthorizeScratchWrite(ctx, sessionID, dest)
		}
	}
	if tc.Host.AuthorizeScratchWrite != nil {
		return tc.Host.AuthorizeScratchWrite
	}
	return func(context.Context, scratchexport.Destination) error {
		return scratchexport.ErrWriteNotAuthorized
	}
}

func (s verifySaveAsSettler) settlePending(ctx context.Context, run *programRun, settledRaw string) string {
	r := s.rt
	if r == nil || run == nil || run.tool != "verify" {
		return settledRaw
	}
	destRel := strings.TrimSpace(run.tc.Execution.PendingSaveAs)
	if destRel == "" {
		return settledRaw
	}
	if programID := strings.TrimSpace(run.root.Identity.ProgramID); programID != "" {
		unlock := lockPendingVerify(programID)
		defer unlock()
	}
	settleTC := run.tc
	if strings.TrimSpace(settleTC.Invocation.ID) == "" {
		settleTC.Invocation.ID = strings.TrimSpace(run.parentReceipt)
	}
	if settleTC.Host.ScratchExport == nil {
		settleTC.Host.ScratchExport = r.ScratchExport
	}
	settleTC.Host.AuthorizeScratchWrite = s.resolveAuthorizer(settleTC, settleTC.Identity.SessionID)
	return settleVerifyExportOnce(ctx, settleTC, destRel, settledRaw)
}

func (s verifySaveAsSettler) settleByProgramID(ctx context.Context, sessionID, programID, parentReceiptID, settledRaw string) string {
	r := s.rt
	if r == nil || r.ScratchExport == nil || r.ScratchExportDirs == nil {
		return settledRaw
	}
	programID = strings.TrimSpace(programID)
	if programID == "" {
		return settledRaw
	}
	unlock := lockPendingVerify(programID)
	defer unlock()

	scratchDir, metaDir, exists, err := r.ScratchExportDirs(ctx, sessionID)
	if err != nil || !exists || strings.TrimSpace(metaDir) == "" || strings.TrimSpace(scratchDir) == "" {
		return settledRaw
	}
	rec, found, err := scratchexport.LoadPendingVerifyBinding(metaDir, programID)
	if err != nil {
		return scratchexport.AttachExportFailure(settledRaw, "", scratchexport.ErrOutcomePersistence)
	}
	if !found {
		return settledRaw
	}
	dest, destErr := scratchexport.NormalizeDestination(rec.DestRel)
	if destErr != nil {
		return scratchexport.AttachExportFailure(settledRaw, "", destErr)
	}
	parentReceiptID = strings.TrimSpace(parentReceiptID)
	if parentReceiptID == "" ||
		rec.SessionID != strings.TrimSpace(sessionID) ||
		rec.ProgramID != programID ||
		strings.TrimSpace(rec.InvocationID) == "" ||
		rec.InvocationID != parentReceiptID ||
		!s.verifyBinding(ctx, sessionID, parentReceiptID, dest.RelPath, rec.DestBinding) {
		return scratchexport.AttachExportFailure(settledRaw, dest.RelPath, scratchexport.ErrWriteNotAuthorized)
	}
	settleTC := tools.ToolContext{
		Invocation: tools.Invocation{ID: rec.InvocationID},
		Identity:   tools.InvocationIdentity{SessionID: rec.SessionID},
		Host: tools.InvocationHost{
			SessionScratchDir:           scratchDir,
			SessionScratchExportMetaDir: metaDir,
			ScratchExport:               r.ScratchExport,
			AuthorizeScratchWrite:       s.resolveAuthorizer(tools.ToolContext{}, rec.SessionID),
		},
	}
	return settleVerifyExportOnce(ctx, settleTC, dest.RelPath, settledRaw)
}

func (s verifySaveAsSettler) verifyBinding(ctx context.Context, sessionID, receiptID, destRel, gotBinding string) bool {
	r := s.rt
	if r == nil || r.Recorder == nil || strings.TrimSpace(gotBinding) == "" {
		return false
	}
	toolName, argsDigest, ok, err := invocation.ReceiptVerifyOrigin(ctx, r.Recorder, sessionID, receiptID)
	if err != nil || !ok || toolName != "verify" || strings.TrimSpace(argsDigest) == "" {
		return false
	}
	return gotBinding == computeVerifyDestBinding(sessionID, receiptID, argsDigest, destRel)
}

func settleVerifyExportOnce(ctx context.Context, settleTC tools.ToolContext, destRel, settledRaw string) string {
	svc := settleTC.Host.ScratchExport
	if svc == nil {
		return scratchexport.AttachExportFailure(settledRaw, destRel, scratchexport.ErrScratchUnavailable)
	}
	_, replayed, found, lookupErr := svc.LookupReplay(
		ctx,
		settleTC.Identity.SessionID,
		settleTC.Invocation.ID,
		settleTC.Host.SessionScratchDir,
		settleTC.Host.SessionScratchExportMetaDir,
		destRel,
		settleTC.Host.AuthorizeScratchWrite,
	)
	if lookupErr != nil {
		failedBody := scratchexport.AttachExportFailure(settledRaw, destRel, lookupErr)
		if errors.Is(lookupErr, scratchexport.ErrWriteNotAuthorized) {
			_ = svc.RecordTerminalDenial(
				ctx,
				settleTC.Host.SessionScratchExportMetaDir,
				settleTC.Identity.SessionID,
				settleTC.Invocation.ID,
				destRel,
				failedBody,
				lookupErr,
			)
		}
		return failedBody
	}
	if found {
		if body, fmtErr := tools.FormatReplayedSaveAs(&replayed); fmtErr == nil && strings.TrimSpace(body) != "" {
			return body
		}
		if strings.TrimSpace(replayed.ResponseBody) != "" {
			return replayed.ResponseBody
		}
	}
	origin := scratchexport.OriginInput{
		Custody:           scratchexport.CustodyMixed,
		ExternalUntrusted: true,
		SourceTool:        "verify",
		ExactMappingValid: false,
	}
	meta := map[string]any{"tool": "verify"}
	if settleTC.Effects.Out != nil && settleTC.Effects.Out.SourceRun != nil {
		meta["verdict"] = settleTC.Effects.Out.SourceRun.Verdict
		meta["exit_code"] = settleTC.Effects.Out.SourceRun.ExitCode
	}
	out, err := tools.PublishSingleJSONResponse(ctx, settleTC, destRel, settledRaw, origin, meta)
	if err != nil {
		return scratchexport.AttachExportFailure(settledRaw, destRel, err)
	}
	return out
}
