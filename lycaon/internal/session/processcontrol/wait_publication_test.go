package processcontrol

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/await/awaittest"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/heldcall"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestHandlesRunningHoldsUntilTerminalReportPublishesAndEmitsValueFreePhase(t *testing.T) {
	f := &completionFixture{}
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	service := newCompletionFixtureService(t, f)
	service.Background = bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	service.Held = heldcall.New(nil, nil)
	t.Cleanup(func() { _ = service.Background.Lifecycle.Close(context.Background()) })

	var mu sync.Mutex
	var phases []awaitstore.PhaseRecord
	phaseCtx := awaittest.CapturePhases(t, func(rec awaitstore.PhaseRecord) {
		mu.Lock()
		phases = append(phases, rec)
		mu.Unlock()
	})

	const secretOutput = "private-stdout-payload-7711"
	handle, err := service.Background.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID: "session",
		Run: func(_ context.Context, out, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			_, _ = io.WriteString(out, secretOutput)
			return ProgramJobResultZero(), nil
		},
	})
	testutil.FailErr(t, "start program", err)
	_, _, err = service.Background.Lifecycle.Wait(t.Context(), "session", handle)
	testutil.FailErr(t, "wait program exit", err)

	// Process exited, but HandleCommandCompletion has not published its report yet.
	if !service.HandlesRunning("session", nil) || !service.HandlesRunning("session", []string{handle}) {
		t.Fatal("finished job with unpublished report allowed cycle to close prematurely")
	}
	if _, ok := service.Report("session", handle); ok {
		t.Fatal("report marked published before HandleCommandCompletion")
	}

	finishedAt := time.Now().UTC().Add(-10 * time.Millisecond)
	service.HandleCommandCompletion(phaseCtx, bgprocess.Completion{
		SessionID:         "session",
		Handle:            handle,
		OriginTool:        "command",
		ToolCallID:        "call-34",
		TerminationReason: bgprocess.TerminationExited,
		FinishedAt:        finishedAt,
		Tail:              secretOutput,
	})
	if _, ok := service.Report("session", handle); !ok {
		t.Fatal("terminal report was not stored")
	}
	testdbseed.InsertSession(t, service.database, "another-session", testdbseed.DefaultProjectID)
	for i := range 257 {
		later := fmt.Sprintf("later-%d", i)
		_, err := service.database.ExecContext(t.Context(), `
			INSERT INTO command_completions
				(session_id, handle, occurrence_id, outcome, code, digest, finished_at, published_at)
			VALUES ('another-session', ?, 'later', 'satisfied', '', '', '', '')
		`, later)
		testutil.FailErr(t, "seed later completion", err)
	}
	if service.HandlesRunning("session", nil) {
		t.Fatal("later completions hid the published report and held the wait open")
	}
	restarted := New(service.database, f, f, f, f)
	got, known, err := restarted.ProcessCompletion(t.Context(), "session", handle)
	testutil.FailErr(t, "read completion after rebuilding the service", err)
	if !known || got.Handle != handle || got.Outcome != "satisfied" {
		t.Fatalf("restarted completion = %+v, known=%v", got, known)
	}

	// Held call settlement also records publication phase.
	releaseHeld := make(chan struct{})
	var closeHeld sync.Once
	t.Cleanup(func() { closeHeld.Do(func() { close(releaseHeld) }) })
	outcome, err := service.Held.Run(t.Context(), heldcall.Spec{
		SessionID: "session", Tool: "grep", Budget: time.Millisecond,
	}, func(ctx context.Context) heldcall.Settled {
		select {
		case <-releaseHeld:
		case <-ctx.Done():
		}
		return heldcall.Settled{Outcome: api.ToolResultOutcomeCompleted, Content: secretOutput}
	})
	closeHeld.Do(func() { close(releaseHeld) })
	testutil.FailErr(t, "run held call", err)
	if outcome.Handle == "" {
		t.Fatal("expected held call to exceed budget and return a handle")
	}
	testutil.WaitFor(t, "held call settles", func() bool {
		st, sErr := service.Held.Status("session", outcome.Handle)
		return sErr == nil && st.Settled != nil
	})
	if !service.HandlesRunning("session", nil) || !service.HandlesRunning("session", []string{outcome.Handle}) {
		t.Fatal("settled held call with unpublished report allowed wait to return before publication")
	}
	service.recordHeldCall(phaseCtx, "session", outcome.Handle)
	if service.HandlesRunning("session", nil) || service.HandlesRunning("session", []string{outcome.Handle}) {
		t.Fatal("published held call report kept HandlesRunning true")
	}

	mu.Lock()
	defer mu.Unlock()
	seenBG, seenHeld := false, false
	for _, rec := range phases {
		if rec.Phase != "process_report_published" {
			continue
		}
		if rec.Handle == handle {
			seenBG = true
		}
		if rec.Handle == outcome.Handle {
			seenHeld = true
		}
	}
	if !seenBG || !seenHeld {
		t.Fatalf("expected process_report_published phase records for both background (%q, seen=%v) and held (%q, seen=%v) publishers; got %+v",
			handle, seenBG, outcome.Handle, seenHeld, phases)
	}
	raw, mErr := json.Marshal(phases)
	testutil.FailErr(t, "marshal phases", mErr)
	if strings.Contains(string(raw), secretOutput) {
		t.Fatalf("phase record leaked command output: %s", string(raw))
	}
}

func TestHeldCallReportIsSavedByALaterPass(t *testing.T) {
	f := &completionFixture{}
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	service := newCompletionFixtureService(t, f)
	service.SetWatches(watch.NewStore(service.database, testutil.NewFakeClock(time.Now()), watch.ProjectRootAuthority(service.database)))
	service.Held = heldcall.New(nil, service.HandleHeldCallSettled)
	t.Cleanup(func() { _ = service.Held.Close(context.Background()) })

	// Force command_completions inserts to fail once, then restore the DB.
	_, err := service.database.ExecContext(t.Context(), `
		CREATE TRIGGER fail_command_completions_insert
		BEFORE INSERT ON command_completions
		BEGIN
			SELECT RAISE(ABORT, 'simulated db failure');
		END;
	`)
	testutil.FailErr(t, "install failing trigger", err)

	releaseHeld := make(chan struct{})
	var closeHeld sync.Once
	t.Cleanup(func() { closeHeld.Do(func() { close(releaseHeld) }) })
	outcome, err := service.Held.Run(t.Context(), heldcall.Spec{
		SessionID: "session", Tool: "grep", Budget: time.Millisecond,
	}, func(ctx context.Context) heldcall.Settled {
		select {
		case <-releaseHeld:
		case <-ctx.Done():
		}
		return heldcall.Settled{Outcome: api.ToolResultOutcomeCompleted, Content: "ok"}
	})
	testutil.FailErr(t, "run held call", err)
	if outcome.Handle == "" {
		t.Fatal("expected held call handle")
	}
	closeHeld.Do(func() { close(releaseHeld) })
	testutil.WaitFor(t, "held call settles", func() bool {
		st, sErr := service.Held.Status("session", outcome.Handle)
		return sErr == nil && st.Settled != nil
	})

	_, err = service.database.ExecContext(t.Context(), `DROP TRIGGER fail_command_completions_insert;`)
	testutil.FailErr(t, "drop failing trigger", err)

	// The registry announces the end after it settles, so a pass may find nothing held yet.
	testutil.WaitFor(t, "held call report saved by a later pass", func() bool {
		service.watches.AskAgain(t.Context())
		_, ok := service.Report("session", outcome.Handle)
		return ok
	})
	if service.HandlesRunning("session", []string{outcome.Handle}) {
		t.Fatal("HandlesRunning remained true after retried held report succeeded")
	}
}

func TestHeldCallSettledNotPrunedBeforeReportSavedAcross17Results(t *testing.T) {
	f := &completionFixture{}
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	service := newCompletionFixtureService(t, f)

	firstGate := make(chan struct{})
	var closeFirstGate sync.Once
	var firstMu sync.Mutex
	var firstHandle string

	service.Held = heldcall.New(nil, func(sessID, h string) {
		firstMu.Lock()
		isFirst := h == firstHandle
		firstMu.Unlock()
		if isFirst {
			<-firstGate
		}
		service.HandleHeldCallSettled(sessID, h)
	})
	t.Cleanup(func() { _ = service.Held.Close(context.Background()) })
	// Close waits for the first call's report, so its gate opens before Close.
	t.Cleanup(func() { closeFirstGate.Do(func() { close(firstGate) }) })

	runHeld := func(args string) string {
		release := make(chan struct{})
		var closeOnce sync.Once
		t.Cleanup(func() { closeOnce.Do(func() { close(release) }) })
		out, err := service.Held.Run(t.Context(), heldcall.Spec{
			SessionID: "session", Tool: "grep", ArgsDigest: args, Budget: time.Millisecond,
		}, func(ctx context.Context) heldcall.Settled {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return heldcall.Settled{Outcome: api.ToolResultOutcomeCompleted, Content: "ok"}
		})
		testutil.FailErr(t, "run held call", err)
		if out.Handle == "" {
			t.Fatal("expected held call handle")
		}
		firstMu.Lock()
		if firstHandle == "" {
			firstHandle = out.Handle
		}
		firstMu.Unlock()
		closeOnce.Do(func() { close(release) })
		return out.Handle
	}

	// Settle 17 held calls while the first call's report is held back.
	h1 := runHeld("first")
	others := make([]string, 0, 16)
	for i := range 16 {
		h := runHeld(fmt.Sprintf("later-%d", i))
		others = append(others, h)
		testutil.WaitFor(t, "later held call report saved", func() bool {
			_, ok := service.Report("session", h)
			return ok
		})
	}

	// The first call must still be retained in the registry until reported.
	if st, err := service.Held.Status("session", h1); err != nil || st.Settled == nil {
		t.Fatalf("unreported first held call %q was pruned before its report was saved: st=%+v err=%v", h1, st, err)
	}

	closeFirstGate.Do(func() { close(firstGate) })
	testutil.WaitFor(t, "first held call report saved after release", func() bool {
		_, ok := service.Report("session", h1)
		return ok
	})
	if service.HandlesRunning("session", append([]string{h1}, others...)) {
		t.Fatal("HandlesRunning remained true after all 17 held calls reported")
	}
}

func ProgramJobResultZero() bgprocess.ProgramJobResult {
	return bgprocess.ProgramJobResult{ExitCode: 0}
}
