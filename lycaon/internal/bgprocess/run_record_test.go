package bgprocess_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

const (
	runSession = "session"
	// overrunScript outlives the limit startRun gives it. Programs have no limit,
	// and both pipeline modes share one, so only background jobs run it.
	overrunScript = "exec sleep 61"
)

// runLedger records what a registry commits and what was visible at that moment.
type runLedger struct {
	mu        sync.Mutex
	registry  *bgprocess.Registry
	starts    []processruns.Start
	running   []processruns.Run
	ends      []processruns.End
	early     []string
	completed []bool
	refuse    error
}

func (l *runLedger) Start(ctx context.Context, start processruns.Start) (processruns.Run, error) {
	known, _ := l.registry.State(start.SessionID, start.Handle)
	l.mu.Lock()
	defer l.mu.Unlock()
	if known {
		l.early = append(l.early, start.Handle)
	}
	if l.refuse != nil {
		return processruns.Run{}, l.refuse
	}
	l.starts = append(l.starts, start)
	return processruns.Discard.Start(ctx, start)
}

func (l *runLedger) Running(_ context.Context, run processruns.Run) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.running = append(l.running, run)
	return nil
}

func (l *runLedger) End(_ context.Context, _ processruns.Run, end processruns.End) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ends = append(l.ends, end)
	return true, nil
}

func (l *runLedger) complete(context.Context, bgprocess.Completion) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.completed = append(l.completed, len(l.ends) == 1)
}

func newRunLedger(t *testing.T) (*runLedger, *bgprocess.Registry) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix command fixtures")
	}
	ledger := &runLedger{}
	ledger.registry = newTestRegistry(t, bgprocess.DefaultConfig(), bgprocess.Hooks{Complete: ledger.complete, Runs: ledger})
	return ledger, ledger.registry
}

func startRun(t *testing.T, registry *bgprocess.Registry, launch, script string, prepare func(context.Context) (hostcmd.SourceIdentity, error)) (string, error) {
	t.Helper()
	if launch == "program" {
		return registry.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
			SessionID: runSession, CommandLine: script,
			Run: func(ctx context.Context, _, _ io.Writer) (bgprocess.ProgramJobResult, error) {
				switch script {
				case "exit 0":
					return bgprocess.ProgramJobResult{}, nil
				case "exit 3", "kill -KILL $$":
					return bgprocess.ProgramJobResult{ExitCode: 3}, nil
				}
				<-ctx.Done()
				return bgprocess.ProgramJobResult{ExitCode: 130}, ctx.Err()
			},
		})
	}
	var limit time.Duration
	if script == overrunScript {
		limit = 5 * time.Second
	}
	return registry.StartPipeline(t.Context(), bgprocess.PipelineSpec{
		Timeout: limit, SessionID: runSession, Mode: bgprocess.JobMode(launch), Runner: hostcmd.NewRunner(),
		Request: hostcmd.Request{
			Launch: exec.HostLaunch("run record test"), ProjectDir: t.TempDir(), BeforeStart: prepare,
			Stages: []exec.Stage{{Name: "/bin/sh", Args: []string{"-c", script}}},
		},
	})
}

// Every launch is recorded before its handle can be found, and every way it can
// end is recorded once, before its completion is published.
func TestEveryJobIsRecordedBeforeItIsVisibleAndOnceWhenItEnds(t *testing.T) {
	stop := func(reason bgprocess.TerminationReason) func(*testing.T, *bgprocess.Registry, string) {
		return func(t *testing.T, registry *bgprocess.Registry, handle string) {
			_, err := registry.Lifecycle.Stop(runSession, handle, reason)
			testutil.FailErr(t, "stop job", err)
			_, _, err = registry.Lifecycle.Wait(t.Context(), runSession, handle)
			testutil.FailErr(t, "await stopped job", err)
		}
	}
	wait := func(t *testing.T, registry *bgprocess.Registry, handle string) {
		_, _, err := registry.Lifecycle.Wait(t.Context(), runSession, handle)
		testutil.FailErr(t, "await job", err)
	}
	endings := []struct {
		name, script string
		end          func(*testing.T, *bgprocess.Registry, string)
		want         processruns.End
	}{
		{"succeeds", "exit 0", wait, processruns.Exited(true)},
		{"fails", "exit 3", wait, processruns.Exited(false)},
		{"killed", "kill -KILL $$", wait, processruns.Exited(false)},
		{"times out", overrunScript, wait, processruns.Stopped(processruns.ReasonTimedOut)},
		{"stopped by the agent", "exec sleep 60", stop(bgprocess.TerminationStoppedByAgent), processruns.Stopped(processruns.ReasonStoppedByAgent)},
		{"stopped by a person", "exec sleep 60", stop(bgprocess.TerminationStoppedByUser), processruns.Stopped(processruns.ReasonStoppedByUser)},
		{"folder detached", "exec sleep 60", stop(bgprocess.TerminationRootDetached), processruns.Stopped(processruns.ReasonRootDetached)},
		{"chat deleted", "exec sleep 60", func(t *testing.T, registry *bgprocess.Registry, _ string) {
			testutil.FailErr(t, "dispose session", registry.Lifecycle.DisposeSession(t.Context(), runSession, bgprocess.TerminationChatDeleted))
		}, processruns.Stopped(processruns.ReasonSessionEnded)},
		{"app quits", "exec sleep 60", func(t *testing.T, registry *bgprocess.Registry, _ string) {
			testutil.FailErr(t, "close registry", registry.Lifecycle.Close(t.Context()))
		}, processruns.Stopped(processruns.ReasonAppQuit)},
	}
	for _, launch := range []string{"program", string(bgprocess.JobModeAwaited), string(bgprocess.JobModeBackground)} {
		for _, ending := range endings {
			if ending.script == overrunScript && launch != string(bgprocess.JobModeBackground) {
				continue
			}
			t.Run(launch+"/"+ending.name, func(t *testing.T) {
				ledger, registry := newRunLedger(t)
				handle, err := startRun(t, registry, launch, ending.script, nil)
				testutil.FailErr(t, "start job", err)
				ending.end(t, registry, handle)

				ledger.mu.Lock()
				defer ledger.mu.Unlock()
				if len(ledger.starts) != 1 || ledger.starts[0].Handle != handle || len(ledger.early) != 0 {
					t.Fatalf("starts = %+v, visible before their record = %v", ledger.starts, ledger.early)
				}
				if ledger.starts[0].Running == (len(ledger.running) == 1) {
					t.Fatalf("running recorded %d times for start %+v", len(ledger.running), ledger.starts[0])
				}
				if len(ledger.ends) != 1 {
					t.Fatalf("terminal records = %+v, want one", ledger.ends)
				}
				got := ledger.ends[0]
				if wantSignal := launch != "program" && got.ExitCode != nil && *got.ExitCode > 128; wantSignal != (got.Signal != "") {
					t.Fatalf("terminal record = %+v, want a signal exactly for a process one ended", got)
				}
				if got.SubState != ending.want.SubState || got.Outcome != ending.want.Outcome || got.Reason != ending.want.Reason || got.At.IsZero() {
					t.Fatalf("terminal record = %+v, want %+v", got, ending.want)
				}
				for _, recorded := range ledger.completed {
					if !recorded {
						t.Fatal("completion was published before the terminal record")
					}
				}
			})
		}
	}
}

// A start that fails after its record ends that record with a typed reason, and
// a start that cannot be recorded returns no handle.
func TestFailedStartsLeaveATypedRecordOrNoHandle(t *testing.T) {
	refused := &toolrejection.ToolReject{Code: policycode.HeldCallNotFound}
	for _, tc := range []struct {
		name    string
		prepare error
		want    processruns.Reason
	}{
		{"refused by policy", refused, processruns.Reason(refused.Code.String())},
		{"canceled", context.Canceled, processruns.ReasonStartCanceled},
		{"out of time", context.DeadlineExceeded, processruns.ReasonTimedOut},
		{"failed", errors.New("no such program"), processruns.ReasonLaunchFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger, registry := newRunLedger(t)
			handle, err := startRun(t, registry, string(bgprocess.JobModeAwaited), "exit 0", func(context.Context) (hostcmd.SourceIdentity, error) {
				return hostcmd.SourceIdentity{}, tc.prepare
			})
			if handle != "" || !errors.Is(err, tc.prepare) {
				t.Fatalf("start = %q, %v; want the preparation error", handle, err)
			}
			if len(ledger.starts) != 1 || len(ledger.running) != 0 || len(ledger.ends) != 1 {
				t.Fatalf("records = %d starts, %d running, %d ends", len(ledger.starts), len(ledger.running), len(ledger.ends))
			}
			if end := ledger.ends[0]; end.SubState != processruns.SubStateUnavailable || end.Reason != tc.want {
				t.Fatalf("terminal record = %+v, want unavailable for %q", end, tc.want)
			}
		})
	}
	for _, launch := range []string{"program", string(bgprocess.JobModeAwaited), string(bgprocess.JobModeBackground)} {
		t.Run(launch+" without a record", func(t *testing.T) {
			ledger, registry := newRunLedger(t)
			ledger.refuse = errors.New("store unavailable")
			handle, err := startRun(t, registry, launch, "exit 0", nil)
			if handle != "" || !errors.Is(err, ledger.refuse) || registry.HasRunningHandles(runSession, nil) {
				t.Fatalf("start = %q, %v; want no handle and no job", handle, err)
			}
		})
	}
}

// A run that ends by itself records what its exit status leaves out: the stop
// policy's code before the error's own kind, and the screened error text.
func TestEndedRunsRecordWhatTheirExitStatusLeavesOut(t *testing.T) {
	const secret = "private-failure-value-7315"
	matcher := &secretmatch.Matcher{}
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{{Secret: secret, RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle,
			Source: secretmatch.SourceRememberedMatch, NonDisclosable: true}}
	})
	for _, failure := range []struct {
		err  error
		want processruns.Reason
	}{
		{nil, ""},
		{exec.ErrRedirectCommit, processruns.ReasonRedirectCommit},
		{exec.ErrStageNotLaunched, processruns.ReasonStageLaunch},
		{errors.New("broken pipe"), processruns.ReasonRunFailed},
	} {
		for _, stopCode := range []string{"", "COMMAND_STOPPED"} {
			t.Run(fmt.Sprintf("%v/%s", failure.err, stopCode), func(t *testing.T) {
				ledger, registry := newRunLedger(t)
				registry.Output.SetCaptureProjector(captureprojection.New(matcher, nil))
				handle, err := registry.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
					SessionID: runSession, CommandLine: "make",
					Run: func(context.Context, io.Writer, io.Writer) (bgprocess.ProgramJobResult, error) {
						result := bgprocess.ProgramJobResult{ProgramStop: bgprocess.ProgramStop{Code: stopCode}}
						if failure.err == nil {
							return result, nil
						}
						return result, fmt.Errorf("write %s: %w", secret, failure.err)
					},
				})
				testutil.FailErr(t, "start job", err)
				_, _, err = registry.Lifecycle.Wait(t.Context(), runSession, handle)
				testutil.FailErr(t, "await job", err)
				ledger.mu.Lock()
				defer ledger.mu.Unlock()
				want := failure.want
				if stopCode != "" {
					want = processruns.Reason(stopCode)
				}
				end := ledger.ends[0]
				if end.SubState != processruns.SubStateExited || end.Reason != want || (end.Outcome == processruns.OutcomeSucceeded) != (failure.err == nil) {
					t.Fatalf("terminal record = %+v, want an exit for %q", end, want)
				}
				if (end.Failure == "") != (failure.err == nil) || strings.Contains(end.Failure, secret) ||
					failure.err != nil && !strings.Contains(end.Failure, failure.err.Error()) {
					t.Fatalf("recorded failure = %q", end.Failure)
				}
			})
		}
	}
}
