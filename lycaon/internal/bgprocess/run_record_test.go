package bgprocess_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	runSession = "session"
	// overrunScript outlives the limit startRun gives it. Programs have no limit,
	// and both pipeline modes share one, so only background jobs run it.
	overrunScript = "exec sleep 61"
	lastSecret    = "private-last-line-value-4182"
	lastLines     = "first\nprivate-last-line"
	printScript   = "printf 'first\\nprivate-last-line'"
	// unfinishedScript ends inside a character.
	unfinishedScript = "printf 'up\\346\\274'"
)

// runLedger records what a registry commits and what was visible at that moment.
type runLedger struct {
	mu           sync.Mutex
	registry     *bgprocess.Registry
	starts       []processruns.Start
	backgrounded []processruns.Run
	ends         []processruns.End
	early        []string
	completed    []bool
	refuse       error
	refuseEnd    error
	onEnd        func(processruns.Start)
	// onStart runs once, before the first start is recorded.
	onStart func()
	// notices names what announced an ended job.
	notices []string
}

func (l *runLedger) Start(ctx context.Context, start processruns.Start) (processruns.Run, error) {
	l.mu.Lock()
	before := l.onStart
	l.onStart = nil
	l.mu.Unlock()
	if before != nil {
		before()
	}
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

func (l *runLedger) Background(_ context.Context, run processruns.Run) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.backgrounded = append(l.backgrounded, run)
	return nil
}

func (l *runLedger) End(_ context.Context, _ processruns.Run, end processruns.End) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.onEnd != nil {
		l.onEnd(l.starts[len(l.starts)-1])
	}
	l.ends = append(l.ends, end)
	return l.refuseEnd == nil, l.refuseEnd
}

func (l *runLedger) Unrecorded() map[processruns.Run]processruns.End {
	l.mu.Lock()
	defer l.mu.Unlock()
	owed := map[processruns.Run]processruns.End{}
	if l.refuseEnd != nil {
		for i, end := range l.ends {
			owed[processruns.Run{SessionID: l.starts[i].SessionID, Handle: l.starts[i].Handle}] = end
		}
	}
	return owed
}

func (l *runLedger) WriteOwed(context.Context) error { return nil }

func (l *runLedger) complete(context.Context, bgprocess.Completion) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.completed = append(l.completed, len(l.ends) == 1)
	l.notices = append(l.notices, "completion")
}

func (l *runLedger) notice(source string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.notices = append(l.notices, source)
}

func newRunLedger(t *testing.T) (*runLedger, *bgprocess.Registry) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix command fixtures")
	}
	ledger := &runLedger{}
	ledger.registry = newTestRegistry(t, bgprocess.DefaultConfig(), bgprocess.Hooks{
		Complete: ledger.complete, Runs: ledger,
		Publish: func(_ context.Context, _, _ string, event api.BackgroundProcessEvent) {
			if event.Stream == "exit" {
				ledger.notice("exit event")
			}
		},
		PublishProject: func(_ context.Context, event api.ProjectBackgroundEvent) {
			if !event.Running {
				ledger.notice("project event")
			}
		},
	})
	ledger.registry.Output.SetWatchOutputHook(t.Context(), func(ctx context.Context, sessionID, handle string) {
		if state, err := ledger.registry.Output.InspectProcessOutput(ctx, sessionID, handle, 0); err == nil && state.HasExit {
			ledger.notice("output watch")
		}
	})
	return ledger, ledger.registry
}

func startRun(t *testing.T, registry *bgprocess.Registry, launch, script string, prepare func(context.Context) (hostcmd.SourceIdentity, error)) (string, error) {
	t.Helper()
	if launch == "program" {
		return registry.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
			SessionID: runSession, ProjectID: "project", CommandLine: script,
			Run: func(ctx context.Context, stdout, _ io.Writer) (bgprocess.ProgramJobResult, error) {
				switch script {
				case printScript:
					_, err := io.WriteString(stdout, lastLines)
					return bgprocess.ProgramJobResult{}, err
				case unfinishedScript:
					_, err := io.WriteString(stdout, "up\346\274")
					return bgprocess.ProgramJobResult{}, err
				case "exit 0":
					return bgprocess.ProgramJobResult{}, nil
				case "exit 3":
					return bgprocess.ProgramJobResult{ExitCode: 3}, nil
				case "exit 137", "kill -KILL $$":
					return bgprocess.ProgramJobResult{ExitCode: 137}, nil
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
		Timeout: limit, SessionID: runSession, ProjectID: "project", Mode: bgprocess.JobMode(launch), Runner: hostcmd.NewRunner(),
		Request: hostcmd.Request{
			Launch: exec.HostLaunch("run record test"), ProjectDir: t.TempDir(), BeforeStart: prepare,
			Stages: []exec.Stage{{Name: "/bin/sh", Args: []string{"-c", script}}},
		},
	})
}

// Every launch is recorded before its handle can be found, and every way it can
// end is recorded once, before its completion is published. An end the database
// refuses stays known to the host.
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
	intPtr := func(v int) *int { return &v }
	endings := []struct {
		name, script string
		end          func(*testing.T, *bgprocess.Registry, string)
		want         processruns.End
		wantCode     *int
		wantSignal   string
	}{
		{"succeeds", "exit 0", wait, processruns.Exited(true), intPtr(0), ""},
		{"fails", "exit 3", wait, processruns.Exited(false), intPtr(3), ""},
		{"exits 137", "exit 137", wait, processruns.Exited(false), intPtr(137), ""},
		{"killed", "kill -KILL $$", wait, processruns.Exited(false), intPtr(137), "SIGKILL"},
		{"times out", overrunScript, wait, processruns.Stopped(processruns.ReasonTimedOut), nil, "any"},
		{"stopped by the agent", "exec sleep 60", stop(bgprocess.TerminationStoppedByAgent), processruns.Stopped(processruns.ReasonStoppedByAgent), nil, "any"},
		{"stopped by a person", "exec sleep 60", stop(bgprocess.TerminationStoppedByUser), processruns.Stopped(processruns.ReasonStoppedByUser), nil, "any"},
		{"folder detached", "exec sleep 60", stop(bgprocess.TerminationRootDetached), processruns.Stopped(processruns.ReasonRootDetached), nil, "any"},
		{"chat deleted", "exec sleep 60", func(t *testing.T, registry *bgprocess.Registry, _ string) {
			testutil.FailErr(t, "dispose session", registry.Lifecycle.DisposeSession(t.Context(), runSession, bgprocess.TerminationChatDeleted))
		}, processruns.Stopped(processruns.ReasonSessionEnded), nil, "any"},
		{"app quits", "exec sleep 60", func(t *testing.T, registry *bgprocess.Registry, _ string) {
			testutil.FailErr(t, "close registry", registry.Lifecycle.Close(t.Context()))
		}, processruns.Stopped(processruns.ReasonAppQuit), nil, "any"},
	}
	for _, launch := range []string{"program", string(bgprocess.JobModeAwaited), string(bgprocess.JobModeBackground)} {
		for _, ending := range endings {
			if ending.script == overrunScript && launch != string(bgprocess.JobModeBackground) {
				continue
			}
			for _, written := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/written=%t", launch, ending.name, written), func(t *testing.T) {
					ledger, registry := newRunLedger(t)
					if !written {
						ledger.refuseEnd = errors.New("database is full")
					}
					handle, err := startRun(t, registry, launch, ending.script, nil)
					testutil.FailErr(t, "start job", err)
					ending.end(t, registry, handle)

					at, err := registry.Moment(t.Context(), func() (*sql.Tx, error) { return nil, nil })
					testutil.FailErr(t, "look at the runs", err)
					held := at.Live[runSession][handle].End
					ledger.mu.Lock()
					defer ledger.mu.Unlock()
					if len(ledger.starts) != 1 || ledger.starts[0].Handle != handle || len(ledger.early) != 0 {
						t.Fatalf("starts = %+v, visible before their record = %v", ledger.starts, ledger.early)
					}
					if ledger.starts[0].Backgrounded == (launch == string(bgprocess.JobModeAwaited)) || len(ledger.backgrounded) != 0 {
						t.Fatalf("start %+v, backgrounded later %v", ledger.starts[0], ledger.backgrounded)
					}
					if len(ledger.ends) != 1 {
						t.Fatalf("terminal records = %+v, want one", ledger.ends)
					}
					got := ledger.ends[0]
					if ending.wantCode != nil {
						if got.ExitCode == nil || *got.ExitCode != *ending.wantCode {
							t.Fatalf("terminal record = %+v, want exit code %d", got, *ending.wantCode)
						}
					} else if launch != "program" && (got.ExitCode == nil || *got.ExitCode <= 128) {
						t.Fatalf("terminal record = %+v, want signal exit code > 128", got)
					}
					switch {
					case launch == "program":
						if got.Signal != "" {
							t.Fatalf("program terminal record = %+v, want empty signal", got)
						}
					case ending.wantSignal == "":
						if got.Signal != "" {
							t.Fatalf("terminal record = %+v, want no signal for normal exit", got)
						}
					case ending.wantSignal == "any":
						if got.Signal == "" {
							t.Fatalf("terminal record = %+v, want non-empty signal for terminated process", got)
						}
					default:
						if got.Signal != ending.wantSignal {
							t.Fatalf("terminal record = %+v, want signal %q", got, ending.wantSignal)
						}
					}
					if got.SubState != ending.want.SubState || got.Outcome != ending.want.Outcome || got.Reason != ending.want.Reason || got.At.IsZero() {
						t.Fatalf("terminal record = %+v, want %+v", got, ending.want)
					}
					if !written && (held == nil || !reflect.DeepEqual(*held, got)) || written && held != nil {
						t.Fatalf("the host holds the end %+v of a run recorded %t", held, written)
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
}

// A reader that finds a job ended has all of its output, even where it ends in
// the start of a protected value, and no reader or notice shows the end before
// it is recorded.
func TestAnEndedRecordFollowsTheLastOutputAndPrecedesEveryNotice(t *testing.T) {
	for _, launch := range []string{"program", string(bgprocess.JobModeAwaited), string(bgprocess.JobModeBackground)} {
		t.Run(launch, func(t *testing.T) {
			ledger, registry := newRunLedger(t)
			registry.Output.SetCaptureProjector(captureprojection.New(protecting(lastSecret), nil))
			var output strings.Builder
			var delivered int64
			var early []string
			ledger.onEnd = func(start processruns.Start) {
				early = slices.Clone(ledger.notices)
				read, err := registry.Output.ReadRawOutput(start.SessionID, start.Handle, 0)
				if err != nil {
					t.Errorf("read output at the end: %v", err)
				}
				for _, chunk := range read.Output.Chunks {
					output.WriteString(chunk.Text)
				}
				if known, running := registry.State(start.SessionID, start.Handle); !known || !running || !read.Output.Running || read.Output.ExitCode != nil {
					t.Errorf("the end was shown before its record: known=%t running=%t output=%+v", known, running, read.Output)
				}
				if !registry.HasRunning(start.SessionID) || len(bgprocess.DeliverableFinishedHandles(registry, start.SessionID, nil)) != 0 {
					t.Error("the session was told that its last command had ended before the record")
				}
				for _, job := range registry.Output.List(t.Context(), start.SessionID) {
					if !job.Running || job.ExitCode != nil {
						t.Errorf("the list showed the exit before its record: %+v", job)
					}
				}
				for _, job := range registry.LedgerJobs(start.SessionID) {
					if job.Exited {
						t.Errorf("the ledger listed the exit before its record: %+v", job)
					}
				}
				rows, err := registry.Output.Rows(t.Context(), start.SessionID, bgprocess.OutputWindow{Last: math.MaxUint64}, start.Handle)
				if err != nil || len(rows.Tasks) != 1 || !rows.Tasks[0].Ended {
					t.Errorf("output rows at the end = %+v, %v", rows, err)
				}
				for _, row := range rows.Rows {
					delivered = row.EndOffset
				}
			}
			handle, err := startRun(t, registry, launch, printScript, nil)
			testutil.FailErr(t, "start job", err)
			_, _, err = registry.Lifecycle.Wait(t.Context(), runSession, handle)
			testutil.FailErr(t, "await job", err)
			// An awaited job announces its end only once it is shown.
			testutil.FailErr(t, "show job", registry.Output.Promote(t.Context(), runSession, handle))

			ledger.mu.Lock()
			defer ledger.mu.Unlock()
			if _, running := registry.State(runSession, handle); running {
				t.Fatal("a recorded end still reads as running")
			}
			if wasAwaited := launch == string(bgprocess.JobModeAwaited); wasAwaited != (len(ledger.backgrounded) == 1) {
				t.Fatalf("recorded as backgrounded %d times", len(ledger.backgrounded))
			}
			if output.String() != lastLines || delivered != int64(len(lastLines)) || len(early) != 0 || len(ledger.ends) != 1 {
				t.Fatalf("at the end: output %q, rows through %d, announced by %v, %d terminal records", output.String(), delivered, early, len(ledger.ends))
			}
			for _, source := range []string{"completion", "exit event", "project event", "output watch"} {
				if !slices.Contains(ledger.notices, source) {
					t.Errorf("no %s after the end in %v", source, ledger.notices)
				}
			}
		})
	}
}

// Shutdown ends the host context before it drops the remaining jobs.
func TestDroppedJobsReachWatchesOnlyWhileTheHostRuns(t *testing.T) {
	for _, hostEnded := range []bool{false, true} {
		t.Run(fmt.Sprintf("hostEnded=%t", hostEnded), func(t *testing.T) {
			_, registry := newRunLedger(t)
			handle, err := startRun(t, registry, string(bgprocess.JobModeBackground), printScript, nil)
			testutil.FailErr(t, "start job", err)
			_, _, err = registry.Lifecycle.Wait(t.Context(), runSession, handle)
			testutil.FailErr(t, "await job", err)

			host, end := context.WithCancel(t.Context())
			defer end()
			if hostEnded {
				end()
			}
			var dropped atomic.Int32
			registry.Output.SetWatchOutputHook(host, func(ctx context.Context, _, _ string) {
				if ctx == host {
					dropped.Add(1)
				}
			})
			testutil.FailErr(t, "close registry", registry.Lifecycle.Close(t.Context()))
			if told := dropped.Load() != 0; told == hostEnded {
				t.Fatalf("watches told of the dropped job = %t", told)
			}
		})
	}
}

// A stop that arrives once a job has exited, while its last output is released
// or its end is recorded, does not become the reason it ended.
func TestAStopAfterTheExitIsNotItsReason(t *testing.T) {
	for _, launch := range []string{"program", string(bgprocess.JobModeAwaited), string(bgprocess.JobModeBackground)} {
		t.Run(launch, func(t *testing.T) {
			ledger, registry := newRunLedger(t)
			stop := func(handle string) {
				_, err := registry.Lifecycle.Stop(runSession, handle, bgprocess.TerminationStoppedByAgent)
				if err != nil {
					t.Errorf("stop job: %v", err)
				}
			}
			registry.Output.SetWatchOutputHook(t.Context(), func(_ context.Context, _, handle string) {
				read, err := registry.Output.ReadRawOutput(runSession, handle, 0)
				// The bytes of a character that stays incomplete count only once
				// the writers have ended.
				if err == nil && read.Output.Next == 4 {
					stop(handle)
				}
			})
			ledger.onEnd = func(start processruns.Start) { stop(start.Handle) }
			handle, err := startRun(t, registry, launch, unfinishedScript, nil)
			testutil.FailErr(t, "start job", err)
			_, stopped, err := registry.Lifecycle.Wait(t.Context(), runSession, handle)
			testutil.FailErr(t, "await job", err)
			ledger.mu.Lock()
			defer ledger.mu.Unlock()
			if stopped || len(ledger.ends) != 1 || ledger.ends[0].Outcome != processruns.Exited(true).Outcome || ledger.ends[0].Reason != "" {
				t.Fatalf("stopped = %t, ends = %+v, want an ordinary end", stopped, ledger.ends)
			}
		})
	}
}

// While the end of a job is being recorded, every reader still finds it
// running; once it is recorded, every reader finds it ended.
func TestEveryReaderHearsOfAnEndAfterItsRecord(t *testing.T) {
	for _, launch := range []string{"program", string(bgprocess.JobModeAwaited), string(bgprocess.JobModeBackground)} {
		t.Run(launch, func(t *testing.T) {
			ledger, registry := newRunLedger(t)
			readers := map[string]func(handle string) bool{
				"output": func(handle string) bool {
					read, err := registry.Output.ReadRawOutput(runSession, handle, 0)
					return err == nil && (read.Output.ExitCode != nil || !read.Output.Running)
				},
				"watch": func(handle string) bool {
					state, err := registry.Output.InspectProcessOutput(t.Context(), runSession, handle, 0)
					return err == nil && (state.HasExit || !state.Running)
				},
				"snapshot": func(handle string) bool {
					snapshot, err := registry.Snapshot(t.Context(), runSession, handle, 0)
					return err == nil && snapshot.HasExit
				},
				"state": func(handle string) bool {
					known, running := registry.State(runSession, handle)
					return known && !running
				},
				"list": func(handle string) bool {
					return slices.ContainsFunc(registry.Output.List(t.Context(), runSession), func(job api.BackgroundProcess) bool {
						return job.ProcessID == handle && (job.ExitCode != nil || !job.Running)
					})
				},
				"project list": func(handle string) bool {
					jobs, _ := registry.ListProjectBackground(t.Context(), "project")
					return slices.ContainsFunc(jobs, func(job bgprocess.ProjectProcess) bool { return job.Handle == handle && !job.Running })
				},
			}
			ledger.onEnd = func(start processruns.Start) {
				for name, ended := range readers {
					if ended(start.Handle) {
						t.Errorf("%s: the job ended before its record", name)
					}
				}
			}
			handle, err := startRun(t, registry, launch, "exit 3", nil)
			testutil.FailErr(t, "start job", err)
			_, _, err = registry.Lifecycle.Wait(t.Context(), runSession, handle)
			testutil.FailErr(t, "await job", err)
			// An awaited job is listed once it is shown.
			testutil.FailErr(t, "show job", registry.Output.Promote(t.Context(), runSession, handle))
			for name, ended := range readers {
				if !ended(handle) {
					t.Errorf("%s: the job runs on after its record", name)
				}
			}
		})
	}
}

// A start that fails after its record ends that record with a typed reason, and
// a start that cannot be recorded returns no handle.
func TestFailedStartsLeaveATypedRecordOrNoHandle(t *testing.T) {
	refused := &toolrejection.ToolReject{Code: policycode.SandboxBoundaryRefused}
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
			if len(ledger.starts) != 1 || len(ledger.ends) != 1 {
				t.Fatalf("records = %d starts, %d ends", len(ledger.starts), len(ledger.ends))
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

// A start that another command overtakes while it is recorded ends as already
// running, not as a full table.
func TestAnOvertakenStartIsRecordedAsAlreadyRunning(t *testing.T) {
	ledger, registry := newRunLedger(t)
	awaited := string(bgprocess.JobModeAwaited)
	ledger.onStart = func() {
		_, err := startRun(t, registry, awaited, "exec sleep 60", nil)
		testutil.FailErr(t, "start the overtaking job", err)
	}
	handle, err := startRun(t, registry, awaited, "exit 0", nil)
	if handle != "" || !errors.Is(err, bgprocess.ErrCommandInFlight) {
		t.Fatalf("start = %q, %v; want the job in flight", handle, err)
	}
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	if len(ledger.ends) != 1 || ledger.ends[0].Reason != processruns.ReasonAlreadyRunning {
		t.Fatalf("terminal records = %+v, want one that is already running", ledger.ends)
	}
}

func protecting(secret string) *secretmatch.Matcher {
	matcher := &secretmatch.Matcher{}
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{{Secret: secret, RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle,
			Source: secretmatch.SourceRememberedMatch, NonDisclosable: true}}
	})
	return matcher
}

// A run that ends by itself records what its exit status leaves out: the stop
// policy's code before the error's own kind, and the screened error text.
func TestEndedRunsRecordWhatTheirExitStatusLeavesOut(t *testing.T) {
	const secret = "private-failure-value-7315"
	matcher := protecting(secret)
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

func TestProgramRunAndStageKeepTheClassifiedOutcomeBesideRawStatus(t *testing.T) {
	for _, tc := range []struct {
		state   api.CommandActivityState
		status  int
		outcome processruns.Outcome
	}{
		{api.CommandActivityStateCompleted, 1, processruns.OutcomeSucceeded},
		{api.CommandActivityStateFailed, 1, processruns.OutcomeFailed},
		{api.CommandActivityStateRefused, 0, processruns.OutcomeFailed},
	} {
		t.Run(string(tc.state), func(t *testing.T) {
			ledger, registry := newRunLedger(t)
			handle, err := registry.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
				SessionID: runSession, CommandLine: "comparison",
				Run: func(context.Context, io.Writer, io.Writer) (bgprocess.ProgramJobResult, error) {
					return bgprocess.ProgramJobResult{ExitCode: tc.status, ActivityState: tc.state}, nil
				},
			})
			testutil.FailErr(t, "start job", err)
			_, _, err = registry.Lifecycle.Wait(t.Context(), runSession, handle)
			testutil.FailErr(t, "await recorded job", err)
			snap, err := registry.Snapshot(t.Context(), runSession, handle, 64)
			testutil.FailErr(t, "read stages", err)
			if len(ledger.ends) != 1 || ledger.ends[0].Outcome != tc.outcome || ledger.ends[0].ExitCode == nil || *ledger.ends[0].ExitCode != tc.status ||
				len(snap.Stages) != 1 || snap.Stages[0].Failed != (tc.outcome == processruns.OutcomeFailed) {
				t.Fatalf("ends=%+v stages=%+v", ledger.ends, snap.Stages)
			}
		})
	}
}
