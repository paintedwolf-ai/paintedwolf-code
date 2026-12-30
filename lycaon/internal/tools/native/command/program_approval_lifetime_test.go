package command_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolapproval"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestProgramApprovalSurvivesTurnAndHonorsStop(t *testing.T) {
	for _, background := range []bool{false, true} {
		for _, stop := range []bool{false, true} {
			t.Run(fmt.Sprintf("background=%t/stop=%t", background, stop), func(t *testing.T) {
				approval := &programApprovalPoller{entered: make(chan context.Context, 1), answer: make(chan struct{})}
				// The program runs past its foreground budget before it asks, so
				// the approval is pending on a background job.
				invoked, ask := make(chan struct{}), make(chan struct{})
				f := programtest.New(t, programtest.Options{Natives: func(string) map[string]command.NativeOperation {
					operation := firstLineOperation()
					prepare := operation.Prepare
					operation.Prepare = func(ctx context.Context, paths *projectpaths.ProgramPaths, dispatch commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
						prepared, err := prepare(ctx, paths, dispatch, request)
						prepared.Invoke = func(ctx context.Context, _ tools.ToolContext, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
							close(invoked)
							<-ask
							_, err := hitl.WaitForCheckpoint(ctx, approval, "approval")
							return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectNone}, err
						}
						return prepared, err
					}
					return map[string]command.NativeOperation{"head": operation}
				}})
				clock := programtest.NewManualClock()
				f.Runtime.Clock = clock
				turn, endTurn := context.WithCancel(t.Context())
				defer endTurn()
				caller := hitl.WithStopContext(turn, turn)
				source := "head; echo continued"
				if background {
					source = "head & wait; echo continued"
				}
				done := make(chan callResult, 1)
				go func() {
					content, err := f.Call(t, caller, source)
					done <- callResult{content, err}
				}()
				<-invoked
				clock.Advance(toolcontract.ProgramInlineWait)
				got := <-done
				testutil.FailErr(t, "promote running program", got.err)
				close(ask)
				waitCtx := <-approval.entered
				var running command.RunningProgramResult
				testutil.FailErr(t, "decode continuation", json.Unmarshal([]byte(got.content), &running))
				if running.Handle == "" {
					t.Fatalf("missing continuation: %s", got.content)
				}
				endTurn()
				if err := waitCtx.Err(); err != nil {
					t.Fatalf("turn completion canceled approval: %v", err)
				}
				if stop {
					handle := running.Handle
					if background {
						for _, job := range f.Background.ActiveJobs(f.Session) {
							if job.Handle != running.Handle {
								handle = job.Handle
							}
						}
						if handle == running.Handle {
							t.Fatal("missing statement job")
						}
					}
					_, err := f.Background.Lifecycle.Stop(f.Session, handle, bgprocess.TerminationStoppedByAgent)
					testutil.FailErr(t, "stop approval owner", err)
				} else {
					close(approval.answer)
				}
				status, _, err := f.Background.Lifecycle.Wait(t.Context(), f.Session, running.Handle)
				testutil.FailErr(t, "join approval continuation", err)
				stdout, _ := continuationStreams(t, f, running.Handle)
				if !stop && (status != 0 || stdout != "continued\n") {
					t.Fatalf("approved continuation: status=%d output=%q", status, stdout)
				}
				if stop && !background && strings.Contains(stdout, "continued") {
					t.Fatal("stopped foreground executed the next statement")
				}
				if stop && waitCtx.Err() == nil {
					t.Fatal("owner stop did not cancel approval")
				}
			})
		}
	}
}

type programApprovalPoller struct {
	entered chan context.Context
	answer  chan struct{}
}

func (p *programApprovalPoller) ObserveCheckpointWait(ctx context.Context, _ string) func() {
	p.entered <- hitl.WaitContext(ctx)
	return func() {}
}

func (p *programApprovalPoller) PollCheckpoint(ctx context.Context, _ string) (*hitl.CheckpointResponse, error) {
	select {
	case <-p.answer:
		return &hitl.CheckpointResponse{Status: api.CheckpointStatusApproved}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// A program waiting on an approval card is not running: however long the
// card stays open, the call keeps the program in the foreground.
func TestProgramForegroundBudgetExcludesApprovalWaits(t *testing.T) {
	approval := &programApprovalPoller{entered: make(chan context.Context, 1), answer: make(chan struct{})}
	f := programtest.New(t, programtest.Options{Natives: func(string) map[string]command.NativeOperation {
		operation := firstLineOperation()
		prepare := operation.Prepare
		operation.Prepare = func(ctx context.Context, paths *projectpaths.ProgramPaths, dispatch commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
			prepared, err := prepare(ctx, paths, dispatch, request)
			prepared.Invoke = func(ctx context.Context, _ tools.ToolContext, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
				_, err := hitl.WaitForCheckpoint(ctx, approval, "approval")
				return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectNone}, err
			}
			return prepared, err
		}
		return map[string]command.NativeOperation{"head": operation}
	}})
	clock := programtest.NewManualClock()
	f.Runtime.Clock = clock
	done := make(chan callResult, 1)
	go func() {
		content, err := f.Call(t, t.Context(), "head; echo continued")
		done <- callResult{content, err}
	}()
	<-approval.entered
	for _, due := range clock.TimersDue() {
		if due <= toolcontract.ProgramInlineWait {
			t.Fatalf("foreground budget still running during the approval wait: %v", clock.TimersDue())
		}
	}
	clock.Advance(10 * toolcontract.ProgramInlineWait)
	close(approval.answer)
	got := <-done
	testutil.FailErr(t, "complete after approval", got.err)
	if outcome := decodeOutcome(t, got.content); outcome.State != "completed" || outcome.Stdout != "continued\n" {
		t.Fatalf("program left the foreground during approval: %s", got.content)
	}
}

// Stopping a job is an authority of its own: a reader that may only read stops
// its jobs with the token, and one that may change files does not without it.
func TestStoppingAJobNeedsItsTokenAndNoEffectClass(t *testing.T) {
	read, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "read-only effects", err)
	for name, tc := range map[string]struct {
		effects toolcontract.CommandEffects
		allowed bool
	}{
		"read with the token":         {read | toolcontract.AllCommandTokens(), true},
		"every class but not a token": {toolcontract.AllCommandEffects(), false},
	} {
		t.Run(name, func(t *testing.T) {
			f := programtest.New(t, programtest.Options{Effects: tc.effects})
			f.Runtime.Clock = programtest.NewManualClock()
			raw, err := f.Call(t, t.Context(), "sleep 60 &")
			testutil.FailErr(t, "start job", err)
			if out := decodeOutcome(t, raw); out.Status != 0 {
				t.Fatalf("start job outcome = %+v", out)
			}
			handle := f.Background.ActiveJobs(f.Session)[0].Handle
			raw, err = f.Call(t, t.Context(), "kill "+handle)
			testutil.FailErr(t, "run kill", err)
			out := decodeOutcome(t, raw)
			if !tc.allowed {
				if out.Refusal == nil || out.Refusal.Code != policycode.CommandEffectNotAllowed.String() || out.Refusal.Details["class"] != string(toolcontract.TokenSessionProcessControl) {
					t.Fatalf("kill without its token = %+v", out)
				}
				if !f.Background.HasRunning(f.Session) {
					t.Fatal("a refused kill stopped the job")
				}
				return
			}
			if out.Refusal != nil || out.Status != 0 {
				t.Fatalf("kill with its token = %+v", out)
			}
			_, stopped, err := f.Background.Lifecycle.Wait(t.Context(), f.Session, handle)
			testutil.FailErr(t, "wait for the stopped job", err)
			if !stopped {
				t.Fatal("killed job did not settle as stopped")
			}
		})
	}
}

type jobExplainer struct{}

func (jobExplainer) ExplainApproval(action hitl.ProposedAction) toolapproval.ApprovalExplanation {
	return toolapproval.ApprovalExplanation{What: strings.Join(action.Presentation.Jobs, ", ")}
}

func TestStopApprovalDoesNotNamePartialOrPatternTargets(t *testing.T) {
	for _, line := range []string{"pkill -f ", "kill command-unknown "} {
		t.Run(line, func(t *testing.T) {
			af, mgr := newPipelineApprovalFixtureWith(t, []settings.ApprovalRule{{
				Category: settings.ApprovalCategoryTool, Pattern: "process_signal", Effect: settings.ApprovalEffectAsk,
			}}, []string{"process_signal"})
			af.Runtime.Clock = programtest.NewManualClock()
			af.Runtime.Executor.Approvals.SetStoppedJobsResolver(af.Runtime.Supervisor.NamedJobs)
			af.Runtime.Executor.Approvals.SetApprovalExplainer(jobExplainer{})
			invoke := func(program string) (string, error) {
				return af.Invoke(t, t.Context(), "command", map[string]any{"command": program}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
					return af.Runtime.Executor.Invoke(ctx, "command", args, tc)
				})
			}
			_, err := invoke("sleep 60 &")
			testutil.FailErr(t, "start job", err)
			handle := af.Background.ActiveJobs(af.Session)[0].Handle
			_, _ = invoke(line + handle)
			if mgr.cardCount() != 1 || !af.Background.HasRunning(af.Session) {
				t.Fatalf("cards=%d running=%v", mgr.cardCount(), af.Background.HasRunning(af.Session))
			}
			req := mgr.requests[0]
			if len(req.ProposedAction.Presentation.Jobs) != 0 || req.Explanation == nil || strings.Contains(req.Explanation.What, "sleep 60") {
				t.Errorf("claimed an exact target for %s: %+v", line, req.Explanation)
			}
		})
	}
}

// A rule stored for a tool that kill replaced still asks a person or refuses,
// and the card says which job stops.
func TestStoredStopRulesJudgeKillAndNameTheJob(t *testing.T) {
	for _, pattern := range []string{"command_stop", "process_signal", "kill"} {
		for _, effect := range []settings.ApprovalEffect{settings.ApprovalEffectAsk, settings.ApprovalEffectDeny} {
			t.Run(pattern+"/"+string(effect), func(t *testing.T) {
				af, mgr := newPipelineApprovalFixtureWith(t, []settings.ApprovalRule{{
					Category: settings.ApprovalCategoryTool, Pattern: pattern, Effect: effect,
				}}, []string{"process_signal"})
				af.Runtime.Clock = programtest.NewManualClock()
				af.Runtime.Executor.Approvals.SetStoppedJobsResolver(af.Runtime.Supervisor.NamedJobs)
				af.Runtime.Executor.Approvals.SetApprovalExplainer(jobExplainer{})
				invoke := func(line string) (string, error) {
					return af.Invoke(t, t.Context(), "command", map[string]any{"command": line}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
						return af.Runtime.Executor.Invoke(ctx, "command", args, tc)
					})
				}
				_, err := invoke("sleep 60 &")
				testutil.FailErr(t, "start job", err)
				if mgr.cardCount() != 0 {
					t.Fatalf("starting a job asked: %s", cardTitles(mgr))
				}
				handle := af.Background.ActiveJobs(af.Session)[0].Handle
				_, err = invoke("kill " + handle)
				if effect == settings.ApprovalEffectDeny {
					if mgr.cardCount() != 0 || !af.Background.HasRunning(af.Session) {
						t.Fatalf("denied kill: cards=%d err=%v", mgr.cardCount(), err)
					}
					return
				}
				testutil.FailErr(t, "approved kill", err)
				if mgr.cardCount() != 1 {
					t.Fatalf("approval cards = %d, want 1 (%s)", mgr.cardCount(), cardTitles(mgr))
				}
				if jobs := mgr.requests[0].ProposedAction.Presentation.Jobs; len(jobs) != 1 || !strings.Contains(jobs[0], "sleep 60") {
					t.Fatalf("card names jobs %q, want the one it stops", jobs)
				}
				if card := mgr.requests[0].Explanation; card == nil || !strings.Contains(card.What, "sleep 60") {
					t.Fatalf("missing approved job: %+v", card)
				}
				_, stopped, err := af.Background.Lifecycle.Wait(t.Context(), af.Session, handle)
				testutil.FailErr(t, "wait for the stopped job", err)
				if !stopped {
					t.Fatal("approved kill did not stop the job")
				}
			})
		}
	}
}
