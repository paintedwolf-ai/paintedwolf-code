package command_test

import (
	"context"
	"encoding/json"
	"fmt"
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

// A call continued past its budget is a job of the session like any other: a
// later program waits for it by handle and gets its exit status, and a bare
// wait still joins only the jobs its own programs started.
func TestLaterProgramJoinsAContinuedCall(t *testing.T) {
	f, store, _, env, _ := newDerivedWatchProgramHarness(t)
	f.Context = func(_ string, tc *tools.ToolContext) {
		tc.Turn.TurnOfferedToolNames = []string{"command"}
		tc.Turn.TurnPrograms = toolreach.TableFromPrograms(func(name string) bool { return name == "wait" })
	}
	clock := programtest.NewManualClock()
	f.Runtime.Clock = clock
	started := make(chan callResult, 1)
	go func() {
		content, err := f.Call(t, t.Context(), "sleep 300; exit 7")
		started <- callResult{content, err}
	}()
	testutil.WaitFor(t, "program sleeping", func() bool { return len(clock.TimersDue()) >= 2 })
	clock.Advance(toolcontract.ProgramInlineWait)
	got := testutil.Receive(t, "continued call", started)
	testutil.FailErr(t, "continue call", got.err)
	var running command.RunningProgramResult
	testutil.FailErr(t, "decode continuation", json.Unmarshal([]byte(got.content), &running))

	if len(running.NextCalls) != 1 || running.NextCalls[0].Program != "wait" {
		t.Fatalf("continued controls = %+v", running.NextCalls)
	}
	wait := running.NextCalls[0].Args["command"].(string)
	listed, err := f.Call(t, t.Context(), "jobs "+running.Handle)
	testutil.FailErr(t, "list continued call", err)
	if fields := strings.Fields(decodeOutcome(t, listed).Stdout); len(fields) == 0 || fields[0] != running.Handle {
		t.Errorf("continued job missing its usable handle: %s", listed)
	}
	raw, err := f.Call(t, t.Context(), "wait; echo bare=$?")
	testutil.FailErr(t, "bare wait", err)
	if out := decodeOutcome(t, raw); out.Stdout != "bare=0\n" {
		t.Fatalf("bare wait outcome = %+v", out)
	}
	if !f.Background.HasRunning(f.Session) {
		t.Fatal("the continued call ended before it was joined")
	}

	joined := make(chan callResult, 1)
	go func() {
		content, err := f.Call(t, t.Context(), wait+"; echo joined=$?")
		joined <- callResult{content, err}
	}()
	testutil.WaitFor(t, "sleep timer armed", func() bool { return len(clock.TimersDue()) >= 1 })
	clock.Advance(300 * time.Second)
	got = testutil.Receive(t, "joined call", joined)
	testutil.FailErr(t, "join continued call", got.err)
	if !strings.Contains(got.content, "joined=7") {
		t.Fatalf("join lost the exit status: %s", got.content)
	}
	owner := watch.Owner{Kind: watch.OwnerSession, ProjectID: testdbseed.DefaultProjectID, SessionID: f.Session}
	_, has, err := watch.ReserveCollectBatch(t.Context(), store, owner, inject.WatchDestination{Key: "req:joined:1"})
	testutil.FailErr(t, "collect after explicit join", err)
	if has || len(env.activeKicks()) != 0 {
		t.Fatalf("joined call delivered again: batch=%v kicks=%v", has, env.activeKicks())
	}
}

func TestStartControlsActOnTheOfferedJob(t *testing.T) {
	f, _, _, _, _ := newDerivedWatchProgramHarness(t)
	f.Runtime.Clock = programtest.NewManualClock()
	f.Context = func(_ string, tc *tools.ToolContext) {
		tc.Turn.TurnOfferedToolNames = []string{"command"}
		tc.Turn.TurnPrograms = toolreach.TableFromPrograms(func(name string) bool { return name == "kill" || name == "wait" })
	}
	raw, err := f.Call(t, t.Context(), "sleep 60 & sleep 90 &")
	testutil.FailErr(t, "start jobs", err)
	jobs := decodeOutcome(t, raw).BackgroundJobs
	if len(jobs) != 2 {
		t.Fatalf("background jobs: %+v", jobs)
	}
	for i, job := range jobs {
		calls := job.NextCalls
		if len(calls) != 2 || calls[0].Program != "wait" || calls[1].Program != "kill" {
			t.Fatalf("missing controls for %s: %+v", job.Handle, calls)
		}
		for _, call := range []toolreach.Call{calls[1], calls[0]} {
			raw, err = f.CallArgs(t, t.Context(), call.Args)
			testutil.FailErr(t, "invoke job control", err)
			if out := decodeOutcome(t, raw); out.Refusal != nil || (call.Program == "kill" && out.Status != 0) || (call.Program == "wait" && out.Status == 0) {
				t.Fatalf("control %+v: %+v", call, out)
			}
		}
		if _, running := f.Background.State(f.Session, job.Handle); running || f.Background.HasRunning(f.Session) != (i == 0) {
			t.Fatalf("wrong target after stopping %s", job.Handle)
		}
	}
}
