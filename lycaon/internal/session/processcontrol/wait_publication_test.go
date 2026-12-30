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
	outcome, err := service.Held.Run(t.Context(), heldcall.Spec{
		SessionID: "session", Tool: "grep", Budget: time.Millisecond,
	}, func(ctx context.Context) heldcall.Settled {
		select {
		case <-releaseHeld:
		case <-ctx.Done():
		}
		return heldcall.Settled{Outcome: api.ToolResultOutcomeCompleted, Content: secretOutput}
	})
	close(releaseHeld)
	testutil.FailErr(t, "run held call", err)
	if outcome.Handle != "" {
		testutil.WaitFor(t, "held call settles", func() bool {
			st, sErr := service.Held.Status("session", outcome.Handle)
			return sErr == nil && st.Settled != nil
		})
		if !service.HandlesRunning("session", nil) || !service.HandlesRunning("session", []string{outcome.Handle}) {
			t.Fatal("settled held call with unpublished report allowed wait to return before publication")
		}
		service.HandleHeldCallSettled("session", outcome.Handle)
		if service.HandlesRunning("session", nil) || service.HandlesRunning("session", []string{outcome.Handle}) {
			t.Fatal("published held call report kept HandlesRunning true")
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(phases) == 0 {
		t.Fatal("expected process_report_published phase records")
	}
	raw, mErr := json.Marshal(phases)
	testutil.FailErr(t, "marshal phases", mErr)
	if strings.Contains(string(raw), secretOutput) {
		t.Fatalf("phase record leaked command output: %s", string(raw))
	}
}

func ProgramJobResultZero() bgprocess.ProgramJobResult {
	return bgprocess.ProgramJobResult{ExitCode: 0}
}
