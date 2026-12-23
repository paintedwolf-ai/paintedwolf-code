package command_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/processcontrol"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

type derivedWatchTestEnv struct {
	mu          sync.Mutex
	workerChild bool
	emitted     []string
	dropped     []string
}

func (e *derivedWatchTestEnv) setWorkerChild(v bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.workerChild = v
}

func (e *derivedWatchTestEnv) Get(_ context.Context, id string) (*api.Session, error) {
	e.mu.Lock()
	isWorker := e.workerChild || strings.HasPrefix(id, "worker-")
	e.mu.Unlock()
	if isWorker {
		return &api.Session{ID: id, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "parent-1", OwnerPersonID: "fixture-person"}, nil
	}
	return &api.Session{ID: id, ProjectID: testdbseed.DefaultProjectID, OwnerPersonID: "fixture-person"}, nil
}

func (e *derivedWatchTestEnv) RecordSourceRunTerminal(context.Context, *api.Session, string, string, tools.SourceRunCapture, time.Time) {
}

func (e *derivedWatchTestEnv) AfterTool(_ context.Context, _ *api.Session, _ string, _ map[string]any, digest string, _ int, _ guidance.ToolResultFacts) (string, guidance.ToolResultFacts) {
	return digest, guidance.ToolResultFacts{}
}

func (e *derivedWatchTestEnv) Emit(_ context.Context, _ string, id anchor.ID, env anchor.Envelope) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.emitted = append(e.emitted, string(id)+":"+env.Subject)
}

func (e *derivedWatchTestEnv) DropSubject(_ string, _ anchor.ID, subject string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	var kept []string
	removed := false
	for _, item := range e.emitted {
		if strings.HasSuffix(item, ":"+subject) {
			removed = true
			continue
		}
		kept = append(kept, item)
	}
	e.emitted = kept
	if removed {
		e.dropped = append(e.dropped, subject)
	}
	return removed
}

func (e *derivedWatchTestEnv) activeKicks() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.emitted...)
}

type testDerivedAdapter struct {
	store *watch.Store
}

func (a testDerivedAdapter) HandoffCommand(ctx context.Context, tc tools.ToolContext, commandHandle string, outputCursor int64) (command.DerivedCommandHandoff, bool, error) {
	owner := watch.ScopeOwner(tc.Identity.ProjectID, tc.Identity.SessionID, tc.Identity.WorkerJobID)
	h, err := a.store.HandoffDerivedCommand(ctx, owner, watch.Authority{}, commandHandle, outputCursor)
	if err != nil {
		return command.DerivedCommandHandoff{}, false, err
	}
	return command.DerivedCommandHandoff{
		Handle:        h.Handle,
		WatchHandle:   h.WatchHandle,
		WaitCondition: h.WaitCondition,
		OutputCursor:  h.OutputCursor,
	}, true, nil
}

func (testDerivedAdapter) HandoffBound(commandHandle string, outputCursor int64) command.DerivedCommandHandoff {
	h := watch.DerivedCommandHandoffBound(commandHandle, outputCursor)
	return command.DerivedCommandHandoff{Handle: h.Handle, WatchHandle: h.WatchHandle, WaitCondition: h.WaitCondition, OutputCursor: h.OutputCursor}
}

func (a testDerivedAdapter) ReconcileShellJoin(ctx context.Context, tc tools.ToolContext, commandHandle string) error {
	owner := watch.ScopeOwner(tc.Identity.ProjectID, tc.Identity.SessionID, tc.Identity.WorkerJobID)
	return a.store.ReconcileShellJoin(ctx, owner, commandHandle)
}

func newDerivedWatchProgramHarness(t *testing.T) (*programtest.Fixture, *watch.Store, *processcontrol.Service, *derivedWatchTestEnv, *testutil.FakeClock) {
	t.Helper()
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	env := &derivedWatchTestEnv{}
	var procSvc *processcontrol.Service

	registry := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
		Complete: func(ctx context.Context, completion bgprocess.Completion) {
			procSvc.HandleCommandCompletion(ctx, completion)
		},
		Refused: func(ctx context.Context, notice bgprocess.RefusalNotice) {
			procSvc.HandleCommandRefusal(ctx, notice)
		},
	})
	registry.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })
	f := programtest.New(t, programtest.Options{Background: registry})
	procSvc = processcontrol.New(f.Database, env, env, env, env)
	procSvc.Background = registry
	clock := testutil.NewFakeClock(time.Date(2026, 11, 23, 18, 0, 0, 0, time.UTC))
	watchStore := watch.NewStore(f.Database, clock, watch.ProjectRootAuthority(f.Database))
	procSvc.SetWatches(watchStore)
	watchStore.SetProcessLookup(procSvc.ProcessCompletion)
	f.Runtime.SetDerivedWatches(testDerivedAdapter{store: watchStore})
	return f, watchStore, procSvc, env, clock
}

func TestBashDerivedWatchesFastExitSameCallAndLaterJoins(t *testing.T) {
	f, watchStore, _, env, _ := newDerivedWatchProgramHarness(t)
	owner := watch.Owner{Kind: watch.OwnerSession, ProjectID: testdbseed.DefaultProjectID, SessionID: f.Session}

	// 1. Same-call join and quoted/unexecuted ampersands create zero derived watches and zero kicks.
	rawSameCall, err := f.CallArgs(t, t.Context(), map[string]any{
		"command": `echo "quoted & text"; if false; then echo never & fi; { echo joined-out; } & wait`,
	})
	testutil.FailErr(t, "same-call join command", err)
	var sameOutcome command.ProgramOutcome
	testutil.FailErr(t, "decode same-call outcome", json.Unmarshal([]byte(rawSameCall), &sameOutcome))
	if len(sameOutcome.BackgroundJobs) != 0 {
		t.Fatalf("same-call join exposed background_jobs: %+v", sameOutcome.BackgroundJobs)
	}
	if kicks := env.activeKicks(); len(kicks) != 0 {
		t.Fatalf("same-call join leaked fallback kicks: %v", kicks)
	}
	if _, has, err := watch.ReserveCollectBatch(t.Context(), watchStore, owner, inject.WatchDestination{Key: "req:same:1"}); err != nil || has {
		t.Fatalf("same-call join left watch matches: has=%v err=%v", has, err)
	}

	// 2. Fast exit on unjoined & hands off watch_handle + watch_match + output_cursor=0 and transfers any raced kick.
	rawFast, err := f.CallArgs(t, t.Context(), map[string]any{
		"command": `{ echo fast-job; } & echo "pid=$!"`,
	})
	testutil.FailErr(t, "fast unjoined command", err)
	var fastOutcome command.ProgramOutcome
	testutil.FailErr(t, "decode fast outcome", json.Unmarshal([]byte(rawFast), &fastOutcome))
	if !strings.Contains(fastOutcome.Stdout, "pid=") || strings.Contains(fastOutcome.Stdout, "watch-") {
		t.Fatalf("shell stdout polluted or missing $!: %q", fastOutcome.Stdout)
	}
	if len(fastOutcome.BackgroundJobs) != 1 {
		t.Fatalf("expected 1 background_job handoff, got %+v", fastOutcome.BackgroundJobs)
	}
	bj := fastOutcome.BackgroundJobs[0]
	if bj.Handle == "" || bj.WatchHandle != "watch-1" || bj.WaitCondition == nil ||
		bj.WaitCondition.Kind != "watch_match" || len(bj.WaitCondition.Handles) != 1 || bj.WaitCondition.Handles[0] != "watch-1" ||
		bj.OutputCursor != 0 {
		t.Fatalf("unexpected background_job handoff: %+v", bj)
	}
	_, _, err = f.Background.Lifecycle.Wait(t.Context(), f.Session, bj.Handle)
	testutil.FailErr(t, "await fast job", err)
	testutil.WaitFor(t, "fast job match recorded", func() bool {
		v, vErr := watchStore.Inspect(t.Context(), owner, bj.WatchHandle)
		return vErr == nil && v.PendingMatches == 1
	})
	if kicks := env.activeKicks(); len(kicks) != 0 {
		t.Fatalf("watched job leaked fallback kicks: %v", kicks)
	}
	batch, has, err := watch.ReserveCollectBatch(t.Context(), watchStore, owner, inject.WatchDestination{Key: "req:fast:1"})
	testutil.FailErr(t, "reserve fast batch", err)
	if !has || len(batch.Matches) != 1 {
		t.Fatalf("expected 1 collected match, got %+v", batch)
	}
	testutil.FailErr(t, "commit fast batch", watch.CommitCollectBatch(t.Context(), watchStore, f.Session, batch.DeliveryID))

	// 3. Later-call shell wait on a previously handed-off job preserves shell exit code and reconciles watch delivery.
	rawUnjoined, err := f.CallArgs(t, t.Context(), map[string]any{
		"command": `{ sleep 0.05; false; } &`,
	})
	testutil.FailErr(t, "start job for later join", err)
	var unjoinedOut command.ProgramOutcome
	testutil.FailErr(t, "decode unjoined outcome", json.Unmarshal([]byte(rawUnjoined), &unjoinedOut))
	if len(unjoinedOut.BackgroundJobs) != 1 {
		t.Fatalf("expected 1 background job, got %+v", unjoinedOut.BackgroundJobs)
	}
	laterJob := unjoinedOut.BackgroundJobs[0]

	rawLaterWait, err := f.CallArgs(t, t.Context(), map[string]any{
		"command": fmt.Sprintf("wait %s", laterJob.Handle),
	})
	testutil.FailErr(t, "later shell wait", err)
	var waitOutcome command.ProgramOutcome
	testutil.FailErr(t, "decode wait outcome", json.Unmarshal([]byte(rawLaterWait), &waitOutcome))
	if waitOutcome.Status != 1 {
		t.Fatalf("later shell wait status = %d, want 1", waitOutcome.Status)
	}
	if _, hasAfterJoin, err := watch.ReserveCollectBatch(t.Context(), watchStore, owner, inject.WatchDestination{Key: "req:after-join:1"}); err != nil || hasAfterJoin {
		t.Fatalf("later shell join failed to reconcile derived watch: has=%v err=%v", hasAfterJoin, err)
	}
	if kicks := env.activeKicks(); len(kicks) != 0 {
		t.Fatalf("later shell join leaked fallback kicks: %v", kicks)
	}
}

func TestBashDerivedWatchesQuotaBypassCancelCoalescingContinuationAndWorkerCollect(t *testing.T) {
	f, watchStore, _, env, _ := newDerivedWatchProgramHarness(t)
	owner := watch.Owner{Kind: watch.OwnerSession, ProjectID: testdbseed.DefaultProjectID, SessionID: f.Session}

	// Fill all 8 explicit live watch slots; & job handoff still succeeds without consuming explicit quota.
	for i := range watch.MaxLiveExplicitWatches {
		_, err := watchStore.Register(t.Context(), watch.RegisterRequest{
			Owner:      owner,
			Conditions: []awaitstore.Condition{{Kind: "timer", DelayMS: int64(60000 + i)}},
		})
		testutil.FailErr(t, "fill explicit slot", err)
	}
	if _, err := watchStore.Register(t.Context(), watch.RegisterRequest{
		Owner:      owner,
		Conditions: []awaitstore.Condition{{Kind: "timer", DelayMS: 90000}},
	}); err == nil {
		t.Fatal("expected explicit quota full")
	}

	rawUnderFullQuota, err := f.CallArgs(t, t.Context(), map[string]any{
		"command": `sleep 5 &`,
	})
	testutil.FailErr(t, "run & with full explicit watch quota", err)
	var quotaOut command.ProgramOutcome
	testutil.FailErr(t, "decode quota outcome", json.Unmarshal([]byte(rawUnderFullQuota), &quotaOut))
	if len(quotaOut.BackgroundJobs) != 1 || quotaOut.BackgroundJobs[0].WatchHandle == "" {
		t.Fatalf("derived watch blocked by explicit quota: %+v", quotaOut.BackgroundJobs)
	}
	liveCmdHandle := quotaOut.BackgroundJobs[0].Handle
	liveWatchHandle := quotaOut.BackgroundJobs[0].WatchHandle

	// Canceling the derived watch stops observation while leaving the command running.
	cancelRcpt, err := watchStore.Cancel(t.Context(), owner, liveWatchHandle)
	testutil.FailErr(t, "cancel derived watch", err)
	if cancelRcpt.Outcome != watch.OutcomeCanceled {
		t.Fatalf("cancel outcome = %s, want canceled", cancelRcpt.Outcome)
	}
	known, running := f.Background.State(f.Session, liveCmdHandle)
	if !known || !running {
		t.Fatalf("canceling derived watch stopped the underlying job: known=%v running=%v", known, running)
	}
	_, _ = f.Background.Lifecycle.Stop(f.Session, liveCmdHandle, bgprocess.TerminationStoppedByAgent)

	// Worker & job creates a job-scoped derived watch and collects quietly on worker's next eligible input.
	workerJobID := "worker-job-sw05"
	_, err = f.Database.ExecContext(t.Context(), `INSERT INTO worker_jobs
		(id, project_id, child_session_id, agent_type, prompt, brief, created_at)
		VALUES (?, ?, ?, 'implementer', 'work', 'work', '2026-11-23T18:00:00Z')`,
		workerJobID, testdbseed.DefaultProjectID, f.Session)
	testutil.FailErr(t, "seed worker job", err)

	env.setWorkerChild(true)
	f.Configure = func(tc *tools.ToolContext) {
		tc.Identity.WorkerJobID = workerJobID
	}
	rawWorker, err := f.CallArgs(t, t.Context(), map[string]any{
		"command": `{ echo worker-bg; } &`,
	})
	testutil.FailErr(t, "worker & command", err)
	f.Configure = nil

	var workerOut command.ProgramOutcome
	testutil.FailErr(t, "decode worker outcome", json.Unmarshal([]byte(rawWorker), &workerOut))
	if len(workerOut.BackgroundJobs) != 1 {
		t.Fatalf("worker missing derived watch handoff: %+v", workerOut.BackgroundJobs)
	}
	workerJobHandle := workerOut.BackgroundJobs[0].Handle
	_, _, err = f.Background.Lifecycle.Wait(t.Context(), f.Session, workerJobHandle)
	testutil.FailErr(t, "await worker bg job", err)

	workerOwner := watch.JobOwner(f.Session, workerJobID)
	workerOwner.ProjectID = testdbseed.DefaultProjectID
	testutil.WaitFor(t, "worker job match recorded", func() bool {
		v, vErr := watchStore.Inspect(t.Context(), workerOwner, workerOut.BackgroundJobs[0].WatchHandle)
		return vErr == nil && v.PendingMatches == 1 && v.Destination == "job"
	})
	wBatch, hasW, err := watch.ReserveCollectBatch(t.Context(), watchStore, workerOwner, inject.WatchDestination{Key: "req:worker:1"})
	testutil.FailErr(t, "reserve worker batch", err)
	if !hasW || len(wBatch.Matches) != 1 {
		t.Fatalf("expected 1 quiet worker match, got %+v", wBatch)
	}
	if kicks := env.activeKicks(); len(kicks) != 0 {
		t.Fatalf("worker job leaked ambient kicks: %v", kicks)
	}
	env.setWorkerChild(false)

	// Promoted foreground program exposes watch_handle, watch_match, and output_cursor=0 while staying outside Bash jobs.
	pClock := programtest.NewManualClock()
	f.Runtime.Clock = pClock
	entered, release := make(chan struct{}), make(chan struct{})
	origEval := f.Runtime.Evaluate
	t.Cleanup(func() { f.Runtime.Evaluate = origEval })
	f.Runtime.Evaluate = func(ctx context.Context, _ commandsurface.ProgramSnapshot, _ commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
		close(entered)
		select {
		case <-release:
			return commandprogram.ProgramOutcome{Status: 0}, nil
		case <-ctx.Done():
			return commandprogram.ProgramOutcome{Status: 130}, ctx.Err()
		}
	}
	done := make(chan string, 1)
	go func() {
		res, cErr := f.CallArgs(t, t.Context(), map[string]any{"command": "echo promoted"})
		testutil.FailErr(t, "promoted call", cErr)
		done <- res
	}()
	<-entered
	pClock.Advance(toolcontract.ProgramInlineWait + time.Second)
	rawPromoted := <-done
	close(release)

	var promotedRes command.RunningProgramResult
	testutil.FailErr(t, "decode promoted RunningProgramResult", json.Unmarshal([]byte(rawPromoted), &promotedRes))
	if promotedRes.State != "running" || promotedRes.Handle == "" || promotedRes.WatchHandle == "" ||
		promotedRes.WaitCondition == nil || promotedRes.WaitCondition.Kind != "watch_match" || promotedRes.OutputCursor != 0 {
		t.Fatalf("promoted foreground program missing derived watch handoff: %+v", promotedRes)
	}
	if !strings.Contains(rawPromoted, `"output_cursor":0`) {
		t.Fatalf("expected explicit output_cursor:0 in JSON: %s", rawPromoted)
	}
	_, _, _ = f.Background.Lifecycle.Wait(t.Context(), f.Session, promotedRes.Handle)
}

type jobOutputSink struct{ session, dir string }

func (s jobOutputSink) SessionOutputDir(session string) (string, bool) {
	return s.dir, session == s.session
}
func (jobOutputSink) ReserveLiveFiles(_ context.Context, _ bgprocess.LiveFiles, want int64) (int64, error) {
	return want, nil
}
func (jobOutputSink) SettleLiveFiles(bgprocess.LiveFiles, int64) {}
func (jobOutputSink) EndLiveFiles(context.Context, bgprocess.LiveFiles, bgprocess.TerminationReason) error {
	return nil
}
func (jobOutputSink) RetainEndedFiles(context.Context, bgprocess.LiveEndedRetention) error {
	return nil
}

type handoffRegistrar struct{ cursor int64 }

func (h handoffRegistrar) HandoffCommand(_ context.Context, _ tools.ToolContext, handle string, _ int64) (command.DerivedCommandHandoff, bool, error) {
	if h.cursor < 0 {
		return command.DerivedCommandHandoff{}, false, errors.New("watch unavailable")
	}
	watch := "watch-" + handle
	return command.DerivedCommandHandoff{Handle: handle, WatchHandle: watch, WaitCondition: awaitstore.Condition{Kind: "watch_match", Handles: []string{watch}}, OutputCursor: h.cursor}, true, nil
}
func (h handoffRegistrar) HandoffBound(handle string, cursor int64) command.DerivedCommandHandoff {
	watch := "watch-" + handle
	return command.DerivedCommandHandoff{Handle: handle, WatchHandle: watch, WaitCondition: awaitstore.Condition{Kind: "watch_match", Handles: []string{watch}}, OutputCursor: cursor}
}
func (handoffRegistrar) ReconcileShellJoin(context.Context, tools.ToolContext, string) error {
	return nil
}

func TestBackgroundJobHandoffReachesProviderWithAndWithoutWatch(t *testing.T) {
	for _, tc := range []struct {
		name      string
		registrar command.DerivedWatchRegistrar
		publish   bool
		reader    bool
		cursor    int64
	}{
		{"unwatched", nil, true, false, 0},
		{"failed watch", handoffRegistrar{-1}, true, true, 0},
		{"resumed cursor", handoffRegistrar{2}, true, true, 2},
		{"no output storage", nil, false, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, _, _, _ := newDerivedWatchProgramHarness(t)
			f.Runtime.SetDerivedWatches(tc.registrar)
			if tc.publish {
				f.Background.SetLiveOutputSink(jobOutputSink{f.Session, f.OutputDir})
			}
			var inv api.InvocationReceipt
			out := &tools.ToolInvocationOut{}
			f.Configure = func(ctx *tools.ToolContext) {
				ctx.Effects.Out = out
				inv = api.InvocationReceipt{ID: ctx.Invocation.ID, Tool: "command", ToolCallID: ctx.Identity.ToolCallID, Invoked: true}
			}
			reach := toolreach.Offered([]string{"command"}).WithPrograms(func(name string) bool {
				return name == "cat" && tc.reader
			})
			raw, err := f.Call(t, toolreach.WithRequest(t.Context(), reach), "(echo amber) & (echo teal) &")
			testutil.FailErr(t, "launch two jobs", err)
			original := decodeOutcome(t, raw)
			jobs := projectJobs(t, raw, &inv, out.CommandProgram)
			if len(jobs) != 2 || jobs[0].Handle == jobs[1].Handle || !reflect.DeepEqual(original.BackgroundJobs, jobs) {
				t.Fatalf("handoff lost in projection: %+v -> %+v", original.BackgroundJobs, jobs)
			}
			for i, job := range jobs {
				requireJobRequest(t, job, tc.cursor)
				wantShell := ""
				if tc.publish && tc.reader {
					wantShell = `"$output/jobs/` + job.Handle + `/output.txt"`
				}
				if job.ShellOutputPath != wantShell {
					t.Fatalf("job shell path %q, want %q", job.ShellOutputPath, wantShell)
				}
				if (job.WatchHandle != "") != (tc.cursor > 0) || (job.WaitCondition != nil) != (tc.cursor > 0) {
					t.Fatalf("unexpected watch %+v", job)
				}
				_, _, err = f.Background.Lifecycle.Wait(t.Context(), f.Session, job.Handle)
				testutil.FailErr(t, "wait for job", err)
				if !tc.publish {
					if job.OutputPath != "" {
						t.Fatalf("unpublished path %q", job.OutputPath)
					}
					continue
				}
				if job.OutputPath != "@output/jobs/"+job.Handle+"/" {
					t.Fatalf("unexpected path %q", job.OutputPath)
				}
				data, err := os.ReadFile(filepath.Join(f.OutputDir, strings.TrimPrefix(job.OutputPath, "@output/"), "output.txt"))
				testutil.FailErr(t, "read job projection", err)
				want := []string{"amber\n", "teal\n"}[i]
				if string(data) != want {
					t.Fatalf("job %s data %q, want %q", job.Handle, data, want)
				}
			}
		})
	}
}

func requireJobRequest(t *testing.T, job command.ProgramBackgroundJob, cursor int64) {
	t.Helper()
	if job.Handle == "" || job.OutputCursor != cursor {
		t.Fatalf("invalid job handoff %+v", job)
	}
}

func projectJobs(t *testing.T, body string, inv *api.InvocationReceipt, program *api.CommandProgramReceipt) []command.ProgramBackgroundJob {
	t.Helper()
	msg := api.Message{ID: "result", Role: api.MessageRoleTool, Origin: api.MessageOriginTool, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierUntrusted, Content: body, ToolResult: &api.ToolResult{
		Tool: "command", ToolCallID: inv.ToolCallID, Content: body, Outcome: api.ToolResultOutcomeCompleted, Invocation: inv, CommandProgram: program,
	}}
	projected := transcript.Project([]api.Message{msg})
	wire := projected[len(projected)-1].Content
	var metadata command.ProgramOutcome
	for _, line := range strings.Split(wire, "\n") {
		if start := strings.IndexByte(line, '{'); start >= 0 && json.Unmarshal([]byte(line[start:]), &metadata) == nil && metadata.ProgramID == "" && metadata.State != "" {
			return metadata.BackgroundJobs
		}
	}
	t.Fatalf("no projected command metadata: %s", wire)
	return nil
}
