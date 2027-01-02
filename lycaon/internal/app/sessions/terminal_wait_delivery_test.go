package sessions

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/await/awaittest"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestTerminalWaitDeliveryAcrossAdmissionPublicationAndRecovery(t *testing.T) {
	h := newTerminalWaitHarness(t)

	var phaseMu sync.Mutex
	var phases []awaitstore.PhaseRecord
	phaseCtx := awaittest.CapturePhases(t, func(rec awaitstore.PhaseRecord) {
		phaseMu.Lock()
		phases = append(phases, rec)
		phaseMu.Unlock()
	})

	// 1. Published terminal report before the wait is taken up: one wake, no lease left.
	handle1, comp1 := h.startAndSettleJob(h.sess.ID, "stdout-stream-alpha\n", "stderr-stream-beta\n")
	h.procCtrl.HandleCommandCompletion(phaseCtx, comp1)
	h.takeUp(phaseCtx, "wait-published-1", handle1)
	published := testutil.Receive(t, "wake for a job that had already ended", h.resumeDone)
	h.loop.Turns.WaitForAsyncTurns(t.Context())
	if !strings.Contains(published.Report, "stdout-stream-alpha") || !strings.Contains(published.Report, "stderr-stream-beta") {
		t.Fatalf("wake lost a stream: %+v", published)
	}
	activeLeases, err := h.waitStore.Active(t.Context())
	testutil.FailErr(t, "active leases after ready wait", err)
	if len(activeLeases) != 0 || h.clock.Pending() != 0 {
		t.Fatalf("published wait left %d leases, %d ticks", len(activeLeases), h.clock.Pending())
	}

	// 2. Running job: arms 1 lease, wakes on report publication with 0 timer ticks.
	jobRelease := make(chan struct{})
	runningHandle, err := h.bg.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID: h.sess.ID, OriginTool: "command",
		Run: func(ctx context.Context, out, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			select {
			case <-jobRelease:
			case <-ctx.Done():
				return bgprocess.ProgramJobResult{}, ctx.Err()
			}
			_, _ = io.WriteString(out, "live-wake-output\n")
			return bgprocess.ProgramJobResult{ExitCode: 0}, nil
		},
	})
	testutil.FailErr(t, "start running job", err)
	h.takeUp(phaseCtx, "wait-running-3", runningHandle)
	activeLeases, err = h.waitStore.Active(t.Context())
	testutil.FailErr(t, "active lease for running job", err)
	if len(activeLeases) != 1 {
		t.Fatalf("expected 1 armed lease, got %d", len(activeLeases))
	}
	close(jobRelease)
	_, _, err = h.bg.Lifecycle.Wait(t.Context(), h.sess.ID, runningHandle)
	testutil.FailErr(t, "wait running job exit", err)
	h.procCtrl.HandleCommandCompletion(phaseCtx, h.completionOf(runningHandle))
	resumedCond := testutil.Receive(t, "terminal wake for running job", h.resumeDone)
	h.loop.Turns.WaitForAsyncTurns(t.Context())
	if !strings.Contains(resumedCond.Report, "live-wake-output") || resumedCond.Outcome != "satisfied" {
		t.Fatalf("event wake condition = %+v", resumedCond)
	}

	// 3. Termination before report publication: finished job with unpublished report parks instead of returning empty.
	handle4, comp4 := h.startAndSettleJob(h.sess.ID, "unpublished-then-published\n", "")
	h.takeUp(phaseCtx, "wait-unpub-4", handle4)
	activeLeases, err = h.waitStore.Active(t.Context())
	testutil.FailErr(t, "active lease on unpublished exit", err)
	if len(activeLeases) != 1 {
		t.Fatalf("finished job with unpublished report did not arm lease: %+v", activeLeases)
	}
	h.procCtrl.HandleCommandCompletion(phaseCtx, comp4)
	resumed4 := testutil.Receive(t, "terminal wake after report publication", h.resumeDone)
	h.loop.Turns.WaitForAsyncTurns(t.Context())
	if !strings.Contains(resumed4.Report, "unpublished-then-published") {
		t.Fatalf("resumed4 = %+v", resumed4)
	}

	assertTerminalWaitRecovery(t, h, phaseCtx)

	// Verify production phase diagnostics were recorded with full attributes
	// and contain zero command bodies or stream outputs.
	phaseMu.Lock()
	capturedPhases := append([]awaitstore.PhaseRecord(nil), phases...)
	phaseMu.Unlock()
	assertPhaseDiagnostics(t, h.sess.ID, capturedPhases)
}

// assertPhaseDiagnostics wants attributed phase records without any command output.
func assertPhaseDiagnostics(t *testing.T, sessionID string, phases []awaitstore.PhaseRecord) {
	t.Helper()
	if len(phases) == 0 {
		t.Fatal("expected recorded terminal wait phase diagnostics, got 0")
	}
	var sawWaitPhase, sawToolCall bool
	for _, rec := range phases {
		if strings.TrimSpace(rec.Phase) == "" || strings.TrimSpace(rec.SessionID) == "" {
			t.Fatalf("phase record missing core attributes: %+v", rec)
		}
		if rec.SessionID == sessionID {
			sawWaitPhase = true
		}
		if rec.ToolCallID != "" {
			sawToolCall = true
		}
	}
	if !sawWaitPhase || !sawToolCall {
		t.Fatalf("captured phases missing session/tool attribution (count=%d): %+v", len(phases), phases)
	}
	rawPhases, err := json.Marshal(phases)
	testutil.FailErr(t, "marshal phases", err)
	for _, secret := range []string{"stdout-stream-alpha", "stderr-stream-beta", "live-wake-output"} {
		if strings.Contains(string(rawPhases), secret) {
			t.Fatalf("phase diagnostics leaked stream payload %q", secret)
		}
	}
}

func assertTerminalWaitRecovery(t *testing.T, h *terminalWaitHarness, phaseCtx context.Context) {
	t.Helper()
	// 4. Missing and wrong-session handles.
	other, err := h.storage.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create other session", err)
	otherHandle, _ := h.startAndSettleJob(other.ID, "foreign-secret", "")
	for _, bad := range []string{"missing-handle", otherHandle} {
		h.takeUp(phaseCtx, "wait-bad-"+bad, bad)
		if ended := testutil.Receive(t, "end of a wait on "+bad, h.resumeDone); ended.Outcome != awaitstore.OutcomeUnavailable || strings.Contains(ended.Report, "foreign-secret") {
			t.Fatalf("handle %q was not reported unavailable: %+v", bad, ended)
		}
		h.loop.Turns.WaitForAsyncTurns(t.Context())
	}

	// 5. Restart recovery: arm lease on unpublished handle, publish while offline, recover into fresh LoopEngine.
	handle7, comp7 := h.startAndSettleJob(h.sess.ID, "recovered-after-restart\n", "")
	_, err = h.waitStore.Arm(t.Context(), awaitstore.Lease{
		SessionID: h.sess.ID, ProjectID: testdbseed.DefaultProjectID,
		Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{handle7}}},
	})
	testutil.FailErr(t, "arm restart lease", err)
	h.procCtrl.SetLoop(nil, nil)
	h.procCtrl.HandleCommandCompletion(phaseCtx, comp7)
	restarted := h.newLoopEngine()
	restarted.Subscriptions.SetWaitStore(h.waitStore)
	t.Cleanup(func() { restarted.ForgetSession(context.Background(), h.sess.ID) })
	testutil.FailErr(t, "recover wait leases", loopwake.RecoverWaitLeases(t.Context(), restarted.Subscriptions, h.waitStore))
	recovered := testutil.Receive(t, "terminal wake after lease recovery", h.resumeDone)
	restarted.Turns.WaitForAsyncTurns(t.Context())
	if !strings.Contains(recovered.Report, "recovered-after-restart") {
		t.Fatalf("recovered report = %+v", recovered)
	}
}
