package sessions

import (
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/processcontrol"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type noopTurnPolicy struct{ metas []tools.ToolMeta }

func (p noopTurnPolicy) ListForPrompt(context.Context, *api.Session, string) ([]tools.ToolMeta, error) {
	return p.metas, nil
}
func (noopTurnPolicy) EvaluateInvoke(context.Context, *api.Session, string, map[string]any) error {
	return nil
}
func (*noopTurnPolicy) AfterToolMessage(_ context.Context, _ *api.Session, _ string, _ map[string]any, out string, _ int, _ guidance.ToolResultFacts) string {
	return out
}

type terminalWaitHarness struct {
	t           *testing.T
	storage     *store.Repositories
	sess        *api.Session
	waitStore   *awaitstore.Store
	bg          *bgprocess.Registry
	procCtrl    *processcontrol.Service
	loop        *loopwake.LoopEngine
	clock       *programtest.ManualClock
	parkCalls   atomic.Int32
	resumeDone  chan awaitstore.Condition
	completions <-chan bgprocess.Completion
}

func (h *terminalWaitHarness) RecordSourceRunTerminal(context.Context, *api.Session, string, string, tools.SourceRunCapture, time.Time) {
}
func (*terminalWaitHarness) Emit(context.Context, string, anchor.ID, anchor.Envelope) {}

func newTerminalWaitHarness(t *testing.T) *terminalWaitHarness {
	t.Helper()
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	database := testdbfixture.Open(t, "sessions.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	storage := store.NewSQL(database)
	sess, err := storage.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	h := &terminalWaitHarness{
		t:          t,
		storage:    storage,
		sess:       sess,
		waitStore:  &awaitstore.Store{DB: database},
		clock:      programtest.NewManualClock(),
		resumeDone: make(chan awaitstore.Condition, 8),
	}
	h.procCtrl = processcontrol.New(storage.DB(), storage.Sessions, h, &noopTurnPolicy{}, h)
	completions := make(chan bgprocess.Completion, 16)
	h.completions = completions
	h.bg = bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
		Complete: func(_ context.Context, c bgprocess.Completion) { completions <- c },
		Runs:     h.procCtrl.Runs,
	})
	matcher, err := secretmatch.BuildMatcher()
	testutil.FailErr(t, "build matcher", err)
	h.bg.Output.SetCaptureProjector(captureprojection.New(matcher, nil))
	t.Cleanup(func() { _ = h.bg.Lifecycle.Close(context.Background()) })

	h.procCtrl.Background = h.bg

	h.loop = h.newLoopEngine()
	h.procCtrl.SetLoop(h.loop.Waits, h.loop.Nudges)
	t.Cleanup(func() { h.loop.ForgetSession(context.Background(), sess.ID) })

	h.loop.Subscriptions.Connect(loopwake.WaitDeps{Store: h.waitStore})
	return h
}

func (h *terminalWaitHarness) newLoopEngine() *loopwake.LoopEngine {
	loop := loopwake.NewLoopEngine()
	loop.SetDeps(loopwake.LoopDeps{
		GetSession: h.storage.Sessions.Get,
		// The host's reading for a session with no worker runtime.
		ParentWorkerReading: func(ctx context.Context, s *api.Session) (workeroutcomes.ParentReading, error) {
			return workeroutcomes.ReadParent(ctx, workeroutcomes.ReadParentRequest{ProjectID: s.ProjectID, CoordinatorSessionID: s.ID})
		},
		Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
			return settings.DefaultSessionLimits(), nil
		},
		PublishWaitLease: func(context.Context, string, loopwake.WaitLease) {
			h.parkCalls.Add(1)
		},
		RunWaitResume: func(ctx context.Context, sessionID string, delivery loopwake.WaitDelivery) (*promptresult.Result, error) {
			if err := delivery.Admitted(); err != nil {
				return nil, err
			}
			msg := api.Message{
				ID:        "resume-" + delivery.LeaseID,
				Role:      api.MessageRoleUser,
				Kind:      api.MessageKindHostLoopWake,
				Content:   loopwake.WaitEndedText(delivery.Condition),
				CreatedAt: time.Now().UTC(),
			}
			if err := h.storage.Transcript.AppendMessages(ctx, sessionID, msg); err != nil {
				return nil, err
			}
			awaitstore.EmitPhaseRecord(ctx, awaitstore.PhaseRecord{
				SessionID: sessionID, LeaseID: delivery.LeaseID,
				Handle: firstHandle(delivery.Condition.Handles), Tool: "wait",
				Phase: "transcript_result_commit", Outcome: string(delivery.Condition.Outcome),
			})
			h.resumeDone <- delivery.Condition
			return &promptresult.Result{}, nil
		},
		LoopProcessDeps: loopwake.LoopProcessDeps{
			ProcessRunning: h.procCtrl.HandlesRunning,
			ProcessState:   h.procCtrl.HandleState,
			ProcessSubject: h.procCtrl.HandleSubject,
			ProcessReport:  h.procCtrl.Report,
		},
	})
	return loop
}

func firstHandle(handles []string) string {
	if len(handles) > 0 {
		return handles[0]
	}
	return ""
}

// takeUp stores a wait for a job's end and lets the host go on with it.
func (h *terminalWaitHarness) takeUp(ctx context.Context, toolCallID, handle string) {
	h.t.Helper()
	_, err := h.waitStore.Arm(ctx, awaitstore.Lease{
		SessionID: h.sess.ID, ProjectID: testdbseed.DefaultProjectID, ToolCallID: toolCallID, ProfileID: "coordinator", UntilComplete: true,
		Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{handle}}},
	})
	testutil.FailErr(h.t, "store the wait "+toolCallID, err)
	testutil.FailErr(h.t, "take up the wait "+toolCallID, loopwake.RecoverWaitLeases(ctx, h.loop.Subscriptions, h.waitStore))
}

func (h *terminalWaitHarness) startAndSettleJob(sessionID, stdoutText, stderrText string) (string, bgprocess.Completion) {
	h.t.Helper()
	handle, err := h.bg.StartProgram(h.t.Context(), bgprocess.ProgramJobSpec{
		SessionID: sessionID,
		ProjectID: testdbseed.DefaultProjectID, OriginTool: "command", ToolCallID: "cmd-34",
		Run: func(_ context.Context, out, errOut io.Writer) (bgprocess.ProgramJobResult, error) {
			_, _ = io.WriteString(out, stdoutText)
			_, _ = io.WriteString(errOut, stderrText)
			return bgprocess.ProgramJobResult{ExitCode: 0}, nil
		},
	})
	testutil.FailErr(h.t, "start background program", err)
	return handle, h.completionOf(handle)
}

// completionOf receives the end the registry published for a job.
func (h *terminalWaitHarness) completionOf(handle string) bgprocess.Completion {
	h.t.Helper()
	completion := testutil.Receive(h.t, "job completion", h.completions)
	if completion.Handle != handle {
		h.t.Fatalf("completed handle = %q, want %q", completion.Handle, handle)
	}
	return completion
}
