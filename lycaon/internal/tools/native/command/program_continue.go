package command

import (
	"context"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command/programstages"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// RunningProgramResult identifies the original program; no statements are replayed.
type RunningProgramResult struct {
	ProgramID     string                  `json:"program_id"`
	State         api.CommandProgramState `json:"state"`
	Handle        string                  `json:"handle"`
	WatchHandle   string                  `json:"watch_handle,omitempty"`
	WaitCondition *awaitstore.Condition   `json:"wait_condition,omitempty"`
	// ListeningPorts are the approved ports on which the program listened when
	// this call returned.
	ListeningPorts []uint16 `json:"listening_ports,omitempty"`
	// Chunks are the output so far, up to OutputCursor. UnreadBytes of it stay
	// for a read from there. Truncated says that the host dropped the start.
	Chunks       []bgprocess.OutputChunk `json:"chunks,omitempty"`
	Truncated    bool                    `json:"truncated,omitempty"`
	UnreadBytes  int64                   `json:"unread_bytes,omitempty"`
	OutputCursor int64                   `json:"output_cursor"`
	NextCalls    []toolreach.Call        `json:"next_calls,omitempty"`
}

func (r *ProgramRuntime) continueProgram(ctx context.Context, e *programEvaluation, ending *programEnding, startedAt time.Time) (string, error) {
	run := e.run
	job, err := r.startProgramJob(ctx, e, ending, startedAt, nil)
	if err != nil {
		if !errors.Is(err, errProgramOutputDetached) {
			interruptForeground(ctx, r.Supervisor, r.clock(), run.root.Identity.ProgramID, ending)
			go func() {
				<-ending.done
				ending.releaseNotices()
				tools.ReleaseFires(run.tc.Effects.Out.TakeShownFires())
			}()
		}
		return "", err
	}
	e.call.detach()
	if out := e.callTC.Effects.Out; out != nil {
		out.MergeChild(context.WithoutCancel(ctx), run.tc.Effects.Out.TakeCommitted(), tools.MergeProgram)
		if projection, err := r.Recorder.ProjectProgram(ctx, run.tc.Identity.SessionID, run.root.Identity.ProgramID, 1); err == nil {
			out.CommandProgram = &projection.Program
		}
	}
	storeLateEdits(context.WithoutCancel(ctx), r.Effects, run)
	e.observeRunningConfinement(job.handle)
	if out := e.callTC.Effects.Out; out != nil {
		if job.stamped.Observation.Applied {
			out.Facts.Confine = out.Facts.Confine.WithoutStageReports()
		}
		out.Facts = tools.ApplyRefusalFacts(out.Facts, job.stamped)
	}
	run.tc.Effects.LeftOut.State(e.callTC.Effects.Out)
	running := r.runningProgram(ctx, e, job)
	if r.DerivedWatches != nil {
		if handoff, ok, hErr := r.DerivedWatches.HandoffCommand(context.WithoutCancel(ctx), e.callTC, job.handle, running.OutputCursor); hErr == nil && ok {
			running.WatchHandle, running.WaitCondition, running.OutputCursor = handoff.WatchHandle, &handoff.WaitCondition, handoff.OutputCursor
		}
	}
	result, err := literaljson.Marshal(running)
	return string(result), err
}

// startedProgramJob is the background job a running program continues as.
type startedProgramJob struct {
	handle    string
	stamped   confine.StampedRefusal
	listening []uint16
}

// errProgramOutputDetached reports a job that started but could not take over
// the program's output; the job has already interrupted the program.
var errProgramOutputDetached = errors.New("program output could not follow its job")

// startProgramJob continues a running program as a background job that
// carries its stages and output.
func (r *ProgramRuntime) startProgramJob(ctx context.Context, e *programEvaluation, ending *programEnding, startedAt time.Time, delivery <-chan bool) (startedProgramJob, error) {
	run := e.run
	supervisor := r.Supervisor
	programID := run.root.Identity.ProgramID
	attached := make(chan error, 1)
	named := make(chan string, 1)
	registry, session := r.Supervisor.Background, run.tc.Identity.SessionID
	var job startedProgramJob
	handle, err := e.stages.Bind(func(history bgprocess.ProgramHistory, observed confine.SandboxRefusals) (string, error) {
		job.listening = history.Listening
		job.stamped = confine.StampRefusal(run.tool, session, history.Boundary, confine.RefusalContext{
			MediatedNetwork:        history.Network,
			RemotePackageExecution: history.Report.RemotePackageExecution,
			Running:                true,
			Refusals:               observed,
			GitTransports:          history.GitTransports,
			Programs:               &history.Programs,
		})
		cwdDisplay := e.paths.Cwd().DisplayPath
		if abs := e.paths.Cwd().Abs; abs != "" {
			cwdDisplay = run.tc.PathDisplay(abs)
		}
		return registry.StartProgram(ctx, bgprocess.ProgramJobSpec{
			SessionID: session, RootSessionID: run.tc.ChatSessionID(),
			ProjectID: run.tc.Identity.ProjectID, Cwd: cwdDisplay, Folder: commandFolder(run.tc, e.paths.Cwd().Abs),
			CommandLine: run.source, OriginTool: run.tool, ToolCallID: run.tc.Identity.ToolCallID, StartedAt: startedAt,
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
				// The fires are in the output of this job, whose end tells of it.
				tools.LeaveFiresWithJob(context.WithoutCancel(ctx), <-named, ending.fires)
				endReturned := delivery != nil && !<-delivery
				settled := ending.jobResult(run)
				settled.EndReturned = endReturned
				return settled, errors.Join(ending.err, attachErr)
			},
		})
	}, func(handle string) *programstages.Job {
		return programstages.JobOf(context.WithoutCancel(ctx), registry, session, handle)
	})
	named <- handle
	if err != nil {
		return startedProgramJob{}, err
	}
	if err := <-attached; err != nil {
		return startedProgramJob{}, errors.Join(errProgramOutputDetached, err)
	}
	job.handle, job.stamped.Observation.RunningHandle = handle, handle
	ending.continued.Store(true)
	supervisor.continueAs(programID, handle)
	e.waits.promoted(func() func() { return registry.BeginPersonWait(session, handle) })
	return job, nil
}

// runningProgram describes the job with its screened output so far. Output that
// cannot be read now stays for a read from the cursor.
func (r *ProgramRuntime) runningProgram(ctx context.Context, e *programEvaluation, job startedProgramJob) RunningProgramResult {
	running := RunningProgramResult{
		ProgramID: e.run.root.Identity.ProgramID, State: api.CommandProgramStateRunning, Handle: job.handle,
		ListeningPorts: job.listening, NextCalls: jobControls(ctx, r.Supervisor, e.callTC, job.handle),
	}
	snapshot, err := r.Supervisor.Background.Output.ReadCommandOutput(context.WithoutCancel(ctx), e.run.tc.Identity.SessionID, job.handle, 0)
	if err != nil {
		return running
	}
	output := snapshot.Output
	running.Chunks, running.OutputCursor = firstOutput(output, CommandOutputBudget(e.run.tc.Host.ModelContextWindow))
	running.Truncated, running.UnreadBytes = output.Truncated, output.Next-running.OutputCursor
	return running
}

// firstOutput is the output that fits budget and the cursor just past it. Only a
// chunk without a screened value can be cut, because its text has the source's
// offsets; one with such a value is shown whole when nothing else would be.
func firstOutput(output bgprocess.RawOutput, budget int) (shown []bgprocess.OutputChunk, cursor int64) {
	for i, chunk := range output.Chunks {
		end := output.Next
		if i+1 < len(output.Chunks) {
			end = output.Chunks[i+1].Cursor
		}
		if len(chunk.Text) > budget {
			if end-chunk.Cursor == int64(len(chunk.Text)) {
				chunk.Text = wholeCharacters(chunk.Text, budget)
				if line := strings.LastIndexByte(chunk.Text, '\n'); line >= 0 {
					chunk.Text = chunk.Text[:line+1]
				}
				end = chunk.Cursor + int64(len(chunk.Text))
			} else if len(shown) > 0 {
				end = chunk.Cursor
				chunk.Text = ""
			}
			if chunk.Text != "" {
				shown = append(shown, chunk)
			}
			return shown, end
		}
		budget -= len(chunk.Text)
		shown = append(shown, chunk)
	}
	return shown, output.Next
}

// wholeCharacters is the start of text that fits limit bytes and splits no
// character. Bytes that are no text stay and count as what they are.
func wholeCharacters(text string, limit int) string {
	limit = max(0, min(limit, len(text)))
	for cut := limit; cut > 0 && limit-cut < utf8.UTFMax; cut-- {
		if utf8.RuneStart(text[cut-1]) {
			if utf8.FullRuneInString(text[cut-1 : limit]) {
				return text[:limit]
			}
			return text[:cut-1]
		}
	}
	return text[:limit]
}

func programReceiptCertainty(outcome ProgramOutcome) toolcontract.EffectCertainty {
	if outcome.UncertainEffects > 0 {
		return toolcontract.EffectUnknown
	}
	var certainty toolcontract.EffectCertainty
	observedNone := false
	if outcome.CompletedEffects > 0 {
		certainty = toolcontract.EffectCompleted
	}
	for _, child := range outcome.NonzeroExecutions {
		if child.EffectCertainty == "" {
			continue // No child evidence to add to the program's reported facts.
		}
		switch reportedEffectCertainty(toolcontract.EffectCertainty(child.EffectCertainty)) {
		case toolcontract.EffectUnknown:
			return toolcontract.EffectUnknown
		case toolcontract.EffectAttempted:
			certainty = toolcontract.EffectAttempted
		case toolcontract.EffectCompleted:
			if certainty != toolcontract.EffectAttempted {
				certainty = toolcontract.EffectCompleted
			}
		case toolcontract.EffectNone:
			observedNone = true
		}
	}
	if observedNone && certainty == "" {
		return toolcontract.EffectNone
	}
	return certainty
}

// jobResult names no shown ends: a job whose end the program waited for stays
// owed until a result names it.
func (e *programEnding) jobResult(run *programRun) bgprocess.ProgramJobResult {
	outcome := e.settlement.outcome
	status := outcome.Status
	if e.err != nil && status == 0 {
		status = 1
	}
	state := foregroundEnd(outcome.State, e.settlement.foreground).SettledActivityState()
	if state == api.CommandActivityStateCompleted && (e.err != nil || (status != 0 && !e.settlement.comparison)) {
		state = api.CommandActivityStateFailed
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
			if out.Facts.Confine.Applied || out.Facts.Confine.Settled.Count > 0 || out.Facts.Confine.OutputLeftOpen {
				obs := out.Facts.Confine
				obs.Running, obs.RunningHandle = false, ""
				settled.Observation = &obs
			}
		})
	}
	if e.settlement.releaseFeedback != nil {
		settled.ReleaseNotices = e.releaseNotices
	}
	settled.Feedback = slices.DeleteFunc(slices.Clone(e.feedback.Feedback), func(raised api.ToolFeedback) bool {
		return slices.ContainsFunc(e.told, func(told api.ToolFeedback) bool { return reflect.DeepEqual(told, raised) })
	})
	settled.ProgramStop.Code, settled.ProgramStop.Unstarted = outcome.StopCode, e.settlement.unstarted
	if refusal := outcome.Refusal; refusal != nil {
		settled.ProgramStop.Code, settled.ProgramStop.Feedback = refusal.Code, refusal.Feedback
		settled.ProgramStop.ChangesSaved, _ = oarcopy.CountObservation(refusal.Details["changes_saved"])
		settled.ProgramStop.JobsStopped, _ = oarcopy.CountObservation(refusal.Details["jobs_stopped"])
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
