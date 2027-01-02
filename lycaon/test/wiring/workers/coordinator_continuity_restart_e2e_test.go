package workers

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/recordrelations"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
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
		sessID        string
		projectID     string
		workerJobID   string
		phase1LeaseID string
		runID         string
		askPhaseID    string
		compactedGen  int
		beforeGen     int
		dbFile        string
	)

	// Phase 1 runs in its own synchronous subtest so BuildForTestAt's t.Cleanup(app.Close)
	// fully closes h1 before Phase 2 opens h2 on the same stateDir (true cold restart).
	t.Run("phase1", func(t *testing.T) {
		var phase1Step atomic.Int32
		var phase1WorkerRead atomic.Bool
		c1 := &continuityReplayClient{
			workerFn: func(_ context.Context, _ string, _ modelcall.CompletionRequest) modelcall.Completion {
				if !phase1WorkerRead.Swap(true) {
					return modelcall.Completion{ToolCalls: []api.ToolCall{reads("doc.txt")}}
				}
				return modelcall.Completion{ToolCalls: []api.ToolCall{
					delivers("complete", "doc.txt verified before restart crash gap."),
				}}
			},
			coordFn: func(_ context.Context, req modelcall.CompletionRequest) modelcall.Completion {
				step := phase1Step.Add(1)
				t.Logf("phase1 coord step=%d msgs=%d tools=%d", step, len(req.Messages), len(req.Tools))
				if step >= 2 {
					for i := len(req.Messages) - 1; i >= 0; i-- {
						if req.Messages[i].Role != api.MessageRoleSystem {
							p := req.Messages[i].Content
							if len(p) > 3000 {
								p = p[:3000]
							}
							t.Logf("  phase1 last non-sys[%d] role=%s content=%q", i, req.Messages[i].Role, p)
							break
						}
					}
				}
				switch step {
				case 1:
					args := wiring.TaskToolArgs("path-explorer", "Inspect doc.txt.")
					args["name"] = "w-recover"
					args["scope"] = map[string]any{"mode": "read"}
					return modelcall.Completion{ToolCalls: []api.ToolCall{wiring.RecordInsert(uuid.NewString(), recordrelations.Workers, args)}}
				case 2:
					if mode == restartFreshDeliveryUnderGenuineHold {
						return modelcall.Completion{ToolCalls: []api.ToolCall{runsOnRecords(
							"INSERT INTO user_questions(question, response_type, options) VALUES ('Confirm target scope?', 'single_choice', json_array('Proceed', 'Stop'))")}}
					}
					return modelcall.Completion{ToolCalls: []api.ToolCall{{ID: uuid.NewString(), Name: "command", Args: wiring.WaitForWorkers()}}}
				case 3:
					if mode == restartCrashGapNoHold {
						return modelcall.Completion{Content: "Waiting for worker w-recover to complete."}
					}
					t.Errorf("unexpected extra phase1 call #%d under genuine hold", step)
					return modelcall.Completion{Content: "Phase 1 unexpected extra call."}
				default:
					t.Errorf("unexpected extra phase1 call #%d", step)
					return modelcall.Completion{Content: "Phase 1 unexpected extra call."}
				}
			},
		}
		h1 := wiring.BuildForTestAt(t, stateDir, wiring.WithLLMClient(c1))
		ctx := h1.OwnerCtx(t, t.Context())
		sess, err := h1.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, projDir)
		testutil.FailErr(t, "create session", err)
		h1.SeedProgress(t, ctx, sess.ID)
		sessID = sess.ID
		projectID = sess.ProjectID

		// Seed realistic pre-prompt transcript history BEFORE dispatch so auto-compaction
		// advances CompactionGeneration realistically with zero post-dispatch user messages.
		st := sessionstore.NewSQL(h1.DB)
		beforeSess, err := st.Sessions.Get(ctx, sess.ID)
		testutil.FailErr(t, "read pre-compaction session", err)
		beforeGen = beforeSess.CompactionGeneration
		var seq int
		var name string
		testutil.FailErr(t, "locate sqlite db path", h1.DB.QueryRowContext(ctx, "PRAGMA database_list").Scan(&seq, &name, &dbFile))
		bigBody := strings.Repeat("subsystem audit observation payload with distinct repository findings\n", 550)
		seedMsgs := make([]api.Message, 0, 44)
		for i := range 22 {
			seedMsgs = append(seedMsgs,
				api.Message{ID: uuid.NewString(), Role: api.MessageRoleUser, Content: "Audit pass " + string(rune('A'+i))},
				api.Message{ID: uuid.NewString(), Role: api.MessageRoleAssistant, Content: bigBody},
			)
		}
		testutil.FailErr(t, "append pre-prompt history", st.Transcript.AppendMessages(ctx, sess.ID, seedMsgs...))

		_, err = h1.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Check doc.txt via worker.")
		testutil.FailErr(t, "phase 1 prompt", err)

		// Wait for Phase 1's prompt turn to dispatch w-recover and arm a wait or a question.
		awaitStore1 := &await.Store{DB: h1.DB}
		testutil.WaitFor(t, "phase 1 worker dispatched and wait or hold armed", func() bool {
			if t.Failed() {
				t.FailNow()
			}
			tks, listErr := h1.Workers.Tasks.ListBySession(ctx, sess.ProjectID, sess.ID)
			if listErr != nil || len(tks) != 1 {
				return false
			}
			workerJobID = tks[0].ID
			if mode == restartFreshDeliveryUnderGenuineHold {
				active, rErr := h1.Workflows.Manager.Store.Runs.ActiveBySession(ctx, sess.ID)
				if rErr != nil || active == nil {
					return false
				}
				ui, uErr := h1.Workflows.Manager.Presentation.ComputeRunUI(ctx, active)
				if uErr != nil || ui.PendingFeedback == nil {
					return false
				}
				runID, askPhaseID = active.ID, ui.PendingFeedback.PhaseID
				return true
			}
			_, hasLease, lErr := awaitStore1.ForSession(ctx, sess.ID)
			return lErr == nil && hasLease
		})

		// Require the Phase 1 turn to have finished cleanly (not Error/Preparing,
		// no active prompt execution) while preserving the real armed wait lease
		// or genuine question before shutdown.
		testutil.WaitFor(t, "phase 1 turn parked cleanly before cold restart", func() bool {
			if h1.Sessions.Manager.Runner.Coordinator.CoordinatorLoop().Admission.PromptExecutionActive(sess.ID) {
				return false
			}
			cur, sErr := st.Sessions.Get(ctx, sess.ID)
			if sErr != nil || cur == nil {
				return false
			}
			if cur.Status == api.SessionStatusError || cur.Status == api.SessionStatusPreparing {
				return false
			}
			return cur.Status == api.SessionStatusBusy || cur.Status == api.SessionStatusIdle
		})
		curBeforeClose, err := st.Sessions.Get(ctx, sess.ID)
		testutil.FailErr(t, "read phase 1 status before cold restart", err)
		t.Logf("phase1 pre-shutdown status=%s", curBeforeClose.Status)
		if mode == restartCrashGapNoHold {
			if curBeforeClose.Status != api.SessionStatusBusy {
				t.Fatalf("expected busy status while wait lease is armed before cold restart, got %s", curBeforeClose.Status)
			}
			lease, hasLease, lErr := awaitStore1.ForSession(ctx, sess.ID)
			if lErr != nil || !hasLease || lease.ID == "" {
				t.Fatalf("expected armed wait lease before cold restart: hasLease=%t lease=%+v err=%v", hasLease, lease, lErr)
			}
			phase1LeaseID = lease.ID
		}
		afterSess, err := st.Sessions.Get(ctx, sess.ID)
		testutil.FailErr(t, "read post-prompt compacted session", err)
		if afterSess.CompactionGeneration <= beforeGen {
			// If auto-compaction did not trigger during Prompt, force-compact now.
			report, compactErr := h1.Sessions.Manager.Runner.History.ForceCompact(ctx, sess.ID)
			testutil.FailErr(t, "real ForceCompact", compactErr)
			if report.CompactionGeneration <= beforeGen {
				t.Fatalf("compaction did not advance generation (before=%d): %+v", beforeGen, report)
			}
			compactedGen = report.CompactionGeneration
		} else {
			compactedGen = afterSess.CompactionGeneration
		}

		if mode == restartCrashGapNoHold {
			// Exercise the crash gap: execute the claimed worker through the real
			// LocalWorkerExecutor (binding a real child session, transcript, and
			// evaluated result) and commit its terminal outcome BEFORE restart
			// without running SessionOutcomeBridge.OnWorkerComplete or MarkOutcomeDelivered.
			claimed, claimErr := h1.Workers.Queue.ClaimNext(ctx, worker.ClaimRequest{
				ProjectID:       sess.ProjectID,
				ClaimedBy:       "crash-gap-fixture",
				ExecutionTarget: api.ExecutionTargetLocal,
			})
			testutil.FailErr(t, "claim phase 1 worker before crash gap", claimErr)
			if claimed == nil || claimed.ID != workerJobID {
				t.Fatalf("claimed = %+v, want %s", claimed, workerJobID)
			}
			exec := wiring.WiringWorkerExecutor(h1)
			result, execErr := exec.Execute(ctx, *claimed, worker.RunContextForTask(*claimed, claimed.WorkspacePath))
			testutil.FailErr(t, "execute phase 1 worker before crash gap", execErr)
			won, compErr := h1.Workers.Queue.Complete(ctx, claimed, result)
			testutil.FailErr(t, "complete phase 1 worker before crash gap", compErr)
			if !won {
				t.Fatal("expected pre-restart worker completion to win")
			}
			reloaded, ok := h1.Workers.Tasks.Lookup(ctx, workerJobID)
			if !ok || reloaded == nil || reloaded.Status != api.WorkerStatusComplete || strings.TrimSpace(reloaded.ChildSessionID) == "" {
				t.Fatalf("expected production-valid committed worker with child session binding before shutdown, got ok=%t task=%+v", ok, reloaded)
			}
			pending, pendErr := h1.Workers.Tasks.ListPendingOutcomes(ctx)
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
				t.Fatal("expected genuine pending question before restart")
			}
			runID, askPhaseID = active.ID, ui.PendingFeedback.PhaseID
		}
	})

	if t.Failed() {
		return
	}

	// Read the final CompactionGeneration persisted by h1 after its full shutdown
	// (including any background compaction synthesis) and before h2 opens.
	{
		closedDB := testdbfixture.OpenPath(t, dbFile)
		stClosed := sessionstore.NewSQL(closedDB)
		closedSess, err := stClosed.Sessions.Get(t.Context(), sessID)
		testutil.FailErr(t, "read post-shutdown session", err)
		testutil.FailErr(t, "close post-shutdown db", closedDB.Close())
		if closedSess.CompactionGeneration <= beforeGen {
			t.Fatalf("persisted CompactionGeneration = %d, want > %d", closedSess.CompactionGeneration, beforeGen)
		}
		compactedGen = closedSess.CompactionGeneration
	}

	// Phase 2 opens a fresh harness on the closed stateDir.
	t.Run("phase2", func(t *testing.T) {
		var phase2Calls atomic.Int32
		var turnMu sync.Mutex
		distinctTurns := map[string]bool{}
		var workerRead atomic.Bool
		var h2 *wiring.Harness
		var ctx2 context.Context
		c2 := &continuityReplayClient{
			coordFn: func(reqCtx context.Context, req modelcall.CompletionRequest) modelcall.Completion {
				call := phase2Calls.Add(1)
				turnID := actionoutcome.CurrentTurn(reqCtx).ID()
				turnMu.Lock()
				if turnID != "" {
					distinctTurns[turnID] = true
				}
				turnMu.Unlock()
				t.Logf("phase2 coord call=%d turn=%s", call, turnID)
				switch call {
				case 1:
					handles := ackHandles(t, ctx2, h2, projectID, sessID)
					if len(handles) != 1 {
						t.Errorf("restart phase2 call 1: durable unaccounted handles = %d, want 1", len(handles))
					} else {
						assertHandlesVisibleInRequest(t, "restart phase2 call 1", req, handles)
					}
					return modelcall.Completion{ToolCalls: []api.ToolCall{
						reads("doc.txt"),
						{ID: uuid.NewString(), Name: "command", Args: h2.PlanCommand(t, ctx2, sessID, "## Progress\n- [x] wiring test plan\n", handles...)},
					}}
				case 2:
					if rem := ackHandles(t, ctx2, h2, projectID, sessID); len(rem) != 0 {
						t.Errorf("durable unaccounted handles after phase2 update = %v, want 0", rem)
					}
					return modelcall.Completion{Content: "Recovered after cold restart with no new user prompt [doc.txt:1]."}
				default:
					t.Errorf("unexpected extra phase2 coordinator call #%d (turn=%s)", call, turnID)
					return modelcall.Completion{Content: "Recovered after cold restart with no new user prompt [doc.txt:1]."}
				}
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
		h2 = wiring.BuildForTestAt(t, stateDir, wiring.WithLLMClient(c2))
		ctx2 = h2.OwnerCtx(t, t.Context())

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
				tk, ok := h2.Workers.Tasks.Get(workerJobID)
				if !ok || tk == nil || tk.Status != api.WorkerStatusComplete {
					return false
				}
				pending, listErr := h2.Workers.Tasks.ListPendingOutcomes(ctx2)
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
			// Fail promptly if extra repair calls fire (even while still busy).
			if phase2Calls.Load() > 2 {
				return true
			}
			if phase2Calls.Load() < 2 {
				return false
			}
			curSess, sErr := st2.Sessions.Get(ctx2, sessID)
			if sErr != nil || curSess == nil || curSess.Status != api.SessionStatusIdle {
				return false
			}
			if _, hasLease, lErr := awaitStore2.ForSession(ctx2, sessID); lErr != nil || hasLease {
				return false
			}
			if pendingResumes, rErr := pendingSessionResumes(ctx2, awaitStore2, sessID); rErr != nil || pendingResumes != 0 {
				return false
			}
			if h2.Sessions.Manager.Runner.Coordinator.CoordinatorLoop().Nudges.HasPendingLoopWakes(sessID) {
				return false
			}
			pending, pErr := h2.Workers.Tasks.ListPendingOutcomes(ctx2)
			return pErr == nil && len(pending) == 0
		})
		if mode == restartCrashGapNoHold {
			assertWaitLeaseWinner(t, ctx2, h2.DB, "phase1-crash-gap", phase1LeaseID, await.ConditionProgramDone)
		}
		turnMu.Lock()
		turnCount := len(distinctTurns)
		turnMu.Unlock()
		if got := phase2Calls.Load(); got != 2 || turnCount != 1 {
			t.Fatalf("autonomous coordinator calls=%d distinct_turns=%d, want 2 calls in 1 turn", got, turnCount)
		}
		msgs, err := h2.Sessions.Manager.Runner.Transcript.GetMessages(ctx2, sessID)
		testutil.FailErr(t, "load reopened transcript", err)
		var recoveredMsgs []api.Message
		for _, m := range msgs {
			if m.Role == api.MessageRoleAssistant &&
				m.Kind == api.MessageKindCompletionReport &&
				strings.Contains(m.Content, "Recovered after cold restart") {
				recoveredMsgs = append(recoveredMsgs, m)
			}
		}
		if len(recoveredMsgs) != 1 {
			t.Fatalf("promoted recovered completion reports = %d, want 1", len(recoveredMsgs))
		}
		assertTracedFileGrounding(t, recoveredMsgs[0], "doc.txt", 1)
		t.Logf("compaction restart mode=%d project=%s compacted_gen=%d phase2_calls=%d distinct_turns=%d recovered_publications=%d",
			mode, projectID, compactedGen, phase2Calls.Load(), turnCount, len(recoveredMsgs))
	})
}
