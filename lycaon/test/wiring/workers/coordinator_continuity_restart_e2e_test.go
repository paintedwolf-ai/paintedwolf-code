package workers

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

type restartScenarioMode int

const (
	restartCrashGapNoHold restartScenarioMode = iota
	restartFreshDeliveryUnderGenuineHold
)

func TestCoordinatorContinuity_CompactionRestartAndGenuineHoldRecovery(t *testing.T) {
	t.Run("crash_gap_committed_outcome_before_restart", func(t *testing.T) {
		runCompactionRestartScenario(t, restartCrashGapNoHold)
	})
	t.Run("genuine_hold_blocks_until_release", func(t *testing.T) {
		runCompactionRestartScenario(t, restartFreshDeliveryUnderGenuineHold)
	})
}

func runCompactionRestartScenario(t *testing.T, mode restartScenarioMode) {
	t.Helper()
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	stateDir := t.TempDir()
	wiring.CleanupBundledRuntime(t, filepath.Join(stateDir, "config"))
	projDir := filepath.Join(t.TempDir(), "proj")
	testutil.FailErr(t, "mkdir proj", os.MkdirAll(projDir, 0o755))
	wiring.WriteTestProjectApprovalsAllowWrite(t, projDir)
	testutil.FailErr(t, "seed doc.txt", os.WriteFile(filepath.Join(projDir, "doc.txt"), []byte("fact one\n"), 0o600))

	var (
		sessID       string
		projectID    string
		workerJobID  string
		runID        string
		askPhaseID   string
		compactedGen int
	)

	// Phase 1 runs in its own synchronous subtest so BuildForTestAt's t.Cleanup(app.Close)
	// fully closes h1 before Phase 2 opens h2 on the same stateDir (true cold restart).
	t.Run("phase1", func(t *testing.T) {
		var phase1Step atomic.Int32
		c1 := &continuityReplayClient{
			coordFn: func(_ context.Context, _ modelcall.CompletionRequest) modelcall.Completion {
				switch phase1Step.Add(1) {
				case 1:
					return modelcall.Completion{ToolCalls: []api.ToolCall{{
						ID:   uuid.NewString(),
						Name: "request_tools",
						Args: map[string]any{"names": []any{"task", "wait", "ask_user"}},
					}}}
				case 2:
					args := wiring.TaskToolArgs("path-explorer", "Inspect doc.txt.")
					args["name"] = "w-recover"
					args["scope"] = map[string]any{"mode": "read"}
					return modelcall.Completion{ToolCalls: []api.ToolCall{{
						ID:   uuid.NewString(),
						Name: "task",
						Args: args,
					}}}
				case 3:
					if mode == restartFreshDeliveryUnderGenuineHold {
						return modelcall.Completion{ToolCalls: []api.ToolCall{{
							ID:   uuid.NewString(),
							Name: "ask_user",
							Args: map[string]any{
								"prompt":        "Confirm target scope?",
								"response_type": "single_choice",
								"options":       []any{"Proceed", "Stop"},
							},
						}}}
					}
					return modelcall.Completion{ToolCalls: []api.ToolCall{{
						ID:   uuid.NewString(),
						Name: "wait",
						Args: map[string]any{"conditions": []any{map[string]any{"kind": "all_workers_idle"}}},
					}}}
				default:
					return modelcall.Completion{Content: "Phase 1 unexpected extra call."}
				}
			},
		}
		h1 := wiring.BuildForTestAt(t, stateDir, wiring.WithLLMClient(c1), wiring.WithoutCoordinatorLoop())
		ctx := h1.OwnerCtx(t, t.Context())
		sess, err := h1.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, projDir)
		testutil.FailErr(t, "create session", err)
		wiring.AttachDefaultAmbient(t, h1, ctx, sess.ID)
		sessID = sess.ID
		projectID = sess.ProjectID

		_, err = h1.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Check doc.txt via worker.")
		testutil.FailErr(t, "phase 1 prompt", err)

		// Seed sufficient real transcript history (> TargetTokens) AFTER the initial prompt so
		// ForceCompact itself compacts chunks and advances CompactionGeneration beyond beforeGen.
		st := sessionstore.NewSQL(h1.DB)
		beforeSess, err := st.Sessions.Get(ctx, sess.ID)
		testutil.FailErr(t, "read pre-compaction session", err)
		beforeGen := beforeSess.CompactionGeneration
		bigBody := strings.Repeat("subsystem audit observation payload with distinct repository findings\n", 1200)
		seedMsgs := make([]api.Message, 0, 28)
		for i := range 14 {
			seedMsgs = append(seedMsgs,
				api.Message{ID: uuid.NewString(), Role: api.MessageRoleUser, Content: "Audit pass " + string(rune('A'+i))},
				api.Message{ID: uuid.NewString(), Role: api.MessageRoleAssistant, Content: bigBody},
			)
		}
		testutil.FailErr(t, "append pre-compaction history", st.Transcript.AppendMessages(ctx, sess.ID, seedMsgs...))

		report, err := h1.Sessions.Manager.Runner.History.ForceCompact(ctx, sess.ID)
		testutil.FailErr(t, "real ForceCompact", err)
		if (!report.SessionCompacted && report.ChunksCompacted == 0) || report.CompactionGeneration <= beforeGen {
			t.Fatalf("ForceCompact did not advance compaction generation (before=%d): %+v", beforeGen, report)
		}
		compactedGen = report.CompactionGeneration

		tasks, err := h1.Workers.Queue.ListBySession(ctx, sess.ProjectID, sess.ID)
		testutil.FailErr(t, "list phase 1 tasks", err)
		if len(tasks) != 1 {
			t.Fatalf("phase 1 workers = %d, want 1", len(tasks))
		}
		workerJobID = tasks[0].ID

		if mode == restartCrashGapNoHold {
			// Exercise the crash gap: commit the worker outcome BEFORE restart with no wake queued.
			claimed, claimErr := h1.Workers.Queue.ClaimNext(ctx, worker.ClaimRequest{
				ProjectID:       sess.ProjectID,
				ClaimedBy:       "dc07-crash-gap-fixture",
				ExecutionTarget: api.ExecutionTargetLocal,
			})
			testutil.FailErr(t, "claim phase 1 worker before crash gap", claimErr)
			if claimed == nil || claimed.ID != workerJobID {
				t.Fatalf("claimed = %+v, want %s", claimed, workerJobID)
			}
			won, compErr := h1.Workers.Queue.Complete(ctx, claimed, api.WorkerResult{
				Status:  "complete",
				Summary: "doc.txt verified before restart crash gap.",
				CompletionReport: &api.WorkerCompletionReport{
					LegStatus: "complete",
					Brief:     "doc.txt verified before restart crash gap.",
				},
			})
			testutil.FailErr(t, "complete phase 1 worker before crash gap", compErr)
			if !won {
				t.Fatal("expected pre-restart worker completion to win")
			}
			pending, pendErr := h1.Workers.Queue.ListPendingOutcomes(ctx)
			testutil.FailErr(t, "verify pending outcome before crash gap", pendErr)
			if len(pending) != 1 {
				t.Fatalf("pending outcomes before cold restart = %d, want 1", len(pending))
			}
		} else {
			active, runErr := h1.Workflows.Manager.Store.Runs.ActiveBySession(ctx, sess.ID)
			testutil.FailErr(t, "load active run", runErr)
			ui, uiErr := h1.Workflows.Manager.Presentation.ComputeRunUI(ctx, active)
			testutil.FailErr(t, "compute run UI", uiErr)
			if ui.PendingFeedback == nil {
				t.Fatal("expected genuine pending ask_user hold before restart")
			}
			runID, askPhaseID = active.ID, ui.PendingFeedback.PhaseID
		}
	})

	if t.Failed() {
		return
	}

	// Phase 2 opens a fresh harness on the closed stateDir.
	t.Run("phase2", func(t *testing.T) {
		var phase2Calls atomic.Int32
		var workerRead atomic.Bool
		c2 := &continuityReplayClient{
			coordFn: func(_ context.Context, _ modelcall.CompletionRequest) modelcall.Completion {
				phase2Calls.Add(1)
				return modelcall.Completion{Content: "Recovered after cold restart with no new user prompt."}
			},
			workerFn: func(_ context.Context, _ string, _ modelcall.CompletionRequest) modelcall.Completion {
				if !workerRead.Swap(true) {
					return modelcall.Completion{ToolCalls: []api.ToolCall{reads("doc.txt")}}
				}
				return modelcall.Completion{ToolCalls: []api.ToolCall{
					delivers("complete", "doc.txt verified after cold restart."),
				}}
			},
		}
		h2 := wiring.BuildForTestAt(t, stateDir, wiring.WithLLMClient(c2))
		ctx2 := h2.OwnerCtx(t, t.Context())

		// Verify persisted compaction generation and view survived cold restart.
		st2 := sessionstore.NewSQL(h2.DB)
		reopenedSess, err := st2.Sessions.Get(ctx2, sessID)
		testutil.FailErr(t, "load reopened session", err)
		if reopenedSess.CompactionGeneration != compactedGen {
			t.Fatalf("reopened CompactionGeneration = %d, want %d", reopenedSess.CompactionGeneration, compactedGen)
		}
		view, hasView, err := st2.Compaction.GetCompactionView(ctx2, sessID)
		testutil.FailErr(t, "load reopened compaction view", err)
		if !hasView || view == nil || view.Generation != compactedGen {
			t.Fatalf("reopened compaction view = (has=%t, view=%+v), want generation %d", hasView, view, compactedGen)
		}

		if mode == restartFreshDeliveryUnderGenuineHold {
			// Verify pending genuine hold survived cold restart before starting runners.
			active2, runErr := h2.Workflows.Manager.Store.Runs.ActiveBySession(ctx2, sessID)
			testutil.FailErr(t, "load active run after reopen", runErr)
			ui2, uiErr := h2.Workflows.Manager.Presentation.ComputeRunUI(ctx2, active2)
			testutil.FailErr(t, "compute run UI after reopen", uiErr)
			if ui2.PendingFeedback == nil || ui2.PendingFeedback.PhaseID != askPhaseID {
				t.Fatalf("pending hold did not survive reopen: got=%+v want phase %s", ui2.PendingFeedback, askPhaseID)
			}
		}

		h2.Start(t)
		awaitStore2 := &await.Store{DB: h2.DB}

		if mode == restartFreshDeliveryUnderGenuineHold {
			// Let h2's real worker pool claim, execute, complete, and deliver w-recover under the active hold.
			testutil.WaitFor(t, "fresh post-restart worker completion delivered under active genuine hold", func() bool {
				tk, ok := h2.Workers.Queue.Get(workerJobID)
				if !ok || tk == nil || tk.Status != api.WorkerStatusComplete {
					return false
				}
				pending, listErr := h2.Workers.Queue.ListPendingOutcomes(ctx2)
				return listErr == nil && len(pending) == 0
			})
			if got := phase2Calls.Load(); got != 0 {
				t.Fatalf("coordinator calls under active genuine hold = %d, want 0", got)
			}
			// Release genuine hold WITHOUT any new user prompt.
			_, err = h2.Workflows.Manager.Feedback.ResolveUserDecision(ctx2, sessID, runID, askPhaseID, []string{"Proceed"}, "")
			testutil.FailErr(t, "release genuine hold", err)
		}

		testutil.WaitFor(t, "drained autonomous coordinator recovery after cold restart", func() bool {
			if phase2Calls.Load() < 1 {
				return false
			}
			curSess, sErr := st2.Sessions.Get(ctx2, sessID)
			if sErr != nil || curSess == nil || curSess.Status != api.SessionStatusIdle {
				return false
			}
			if _, hasLease, lErr := awaitStore2.ForSession(ctx2, sessID); lErr != nil || hasLease {
				return false
			}
			pending, pErr := h2.Workers.Queue.ListPendingOutcomes(ctx2)
			return pErr == nil && len(pending) == 0
		})
		if got := phase2Calls.Load(); got != 1 {
			t.Fatalf("autonomous coordinator resumes = %d, want 1", got)
		}
		msgs, err := h2.Sessions.Manager.Runner.Transcript.GetMessages(ctx2, sessID)
		testutil.FailErr(t, "load reopened transcript", err)
		recoveredCount := 0
		for _, m := range msgs {
			if m.Role == api.MessageRoleAssistant && strings.Contains(m.Content, "Recovered after cold restart") {
				recoveredCount++
			}
		}
		if recoveredCount != 1 {
			t.Fatalf("recovered publications = %d, want 1", recoveredCount)
		}
		t.Logf("DC07_COLD_RESTART mode=%d project=%s compacted_gen=%d phase2_calls=%d recovered_publications=%d",
			mode, projectID, compactedGen, phase2Calls.Load(), recoveredCount)
	})
}
