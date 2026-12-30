package command_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/watch"
)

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

// A call continued past its budget is a job of the session like any other: a
// later program waits for it by handle and gets its exit status, and a bare
// wait still joins only the jobs its own programs started.
func TestLaterProgramJoinsAContinuedCall(t *testing.T) {
	f, store, _, env, _ := newDerivedWatchProgramHarness(t)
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
		content, err := f.Call(t, t.Context(), "wait "+running.Handle+"; echo joined=$?")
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
				_, stopped, err := af.Background.Lifecycle.Wait(t.Context(), af.Session, handle)
				testutil.FailErr(t, "wait for the stopped job", err)
				if !stopped {
					t.Fatal("approved kill did not stop the job")
				}
			})
		}
	}
}
