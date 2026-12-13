package workers

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/progress"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

type continuityReplayClient struct {
	coordFn  func(ctx context.Context, req modelcall.CompletionRequest) modelcall.Completion
	workerFn func(ctx context.Context, jobID string, req modelcall.CompletionRequest) modelcall.Completion
}

func (c *continuityReplayClient) Complete(
	ctx context.Context,
	req modelcall.CompletionRequest,
) (*modelcall.Completion, error) {
	var comp modelcall.Completion
	if jobID := workercontext.Job(ctx); jobID != "" && c.workerFn != nil {
		comp = c.workerFn(ctx, jobID, req)
	} else if c.coordFn != nil {
		comp = c.coordFn(ctx, req)
	}
	return &comp, nil
}

func (c *continuityReplayClient) Stream(
	ctx context.Context,
	req modelcall.CompletionRequest,
) (<-chan modelcall.StreamChunk, error) {
	comp, err := c.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	ch := make(chan modelcall.StreamChunk, 1)
	ch <- modelcall.StreamChunk{
		Content:   comp.Content,
		ToolCalls: comp.ToolCalls,
		Done:      true,
		Usage:     modelcall.TokenUsage{Present: true, PromptTokens: 120, CompletionTokens: 40},
	}
	close(ch)
	return ch, nil
}

func hasOfferedToolWithProps(defs []tools.ToolMeta, name string, wantProps ...string) bool {
	for _, td := range defs {
		if td.Name != name {
			continue
		}
		props, _ := td.ArgsSchema["properties"].(map[string]any)
		for _, p := range wantProps {
			if _, ok := props[p]; !ok {
				return false
			}
		}
		return true
	}
	return false
}

type caseACounters struct {
	requests        atomic.Int32
	waits           atomic.Int32
	earlyRepairs    atomic.Int32
	finalRepairs    atomic.Int32
	sawInstructTool atomic.Bool
}

func ackHandles(h *wiring.Harness, sessID string) []any {
	unaccounted := h.Sessions.Manager.Coordinator.ProgressClosure.UnaccountedResults(sessID)
	handles := make([]any, 0, len(unaccounted))
	for _, u := range unaccounted {
		handles = append(handles, u.Handle)
	}
	return handles
}

func buildCaseACoordStep(
	t *testing.T,
	h **wiring.Harness,
	sessID string,
	counters *caseACounters,
	stage *atomic.Int32,
) func(context.Context, modelcall.CompletionRequest) modelcall.Completion {
	const (
		planFiveOpen = "## Progress\n- [ ] Audit row 1\n- [ ] Audit row 2\n- [ ] Audit row 3\n- [ ] Audit row 4\n- [ ] Audit row 5\n"
		planOneDone  = "## Progress\n- [x] Audit row 1\n- [ ] Audit row 2\n- [ ] Audit row 3\n- [ ] Audit row 4\n- [ ] Audit row 5\n"
		planAllDone  = "## Progress\n- [x] Audit row 1\n- [x] Audit row 2\n- [x] Audit row 3\n- [x] Audit row 4\n- [x] Audit row 5\n"
	)
	followUps := []struct {
		worker string
		prompt string
	}{
		{"w2", "Complete verification for row 2."},
		{"w3", "Complete verification for row 3."},
		{"w4", "Complete verification for row 4."},
		{"w5", "Complete verification for row 5."},
		{"w6", "Cross-check remaining evidence for row 5."},
	}
	return func(ctx context.Context, req modelcall.CompletionRequest) modelcall.Completion {
		n := counters.requests.Add(1)
		cur := stage.Load()
		stall := (*h).Sessions.Manager.Runner.Closeouts.CloseoutStallState(ctx, sessID)
		isTypedCitationRepair := stall.CitationRepair && slices.ContainsFunc(stall.ForcedBy, guidance.IsCitationRepairCode)
		t.Logf("coord req #%d stage=%d tools=%d stall_active=%t repair=%t forced=%v",
			n, cur, len(req.Tools), stall.Active, isTypedCitationRepair, stall.ForcedBy)
		if len(req.Messages) > 0 && cur >= 2 {
			last := req.Messages[len(req.Messages)-1]
			preview := last.Content
			if len(preview) > 220 {
				preview = preview[:220]
			}
			t.Logf("  last msg role=%s kind=%s content=%q", last.Role, last.Kind, preview)
		}
		if isTypedCitationRepair {
			if cur < 9 {
				counters.earlyRepairs.Add(1)
			} else {
				counters.finalRepairs.Add(1)
			}
			return modelcall.Completion{
				Content: "All five audit rows are complete and verified [notes.txt:1].",
			}
		}
		switch cur {
		case 0:
			stage.Store(1)
			return modelcall.Completion{ToolCalls: []api.ToolCall{
				{
					ID:   uuid.NewString(),
					Name: "request_tools",
					Args: map[string]any{"names": []any{"task", "instruct_worker", "wait"}},
				},
				{
					ID:   uuid.NewString(),
					Name: "update_progress",
					Args: (*h).ProgressUpdateArgs(t, ctx, sessID, planFiveOpen),
				},
			}}
		case 1:
			stage.Store(2)
			order := []int{7, 1, 2, 3, 4, 5, 6}
			calls := make([]api.ToolCall, 0, len(order))
			for _, i := range order {
				args := wiring.TaskToolArgs("path-explorer", fmt.Sprintf("Audit subsystem %d.", i))
				args["name"] = fmt.Sprintf("w%d", i)
				args["scope"] = map[string]any{"mode": "read"}
				calls = append(calls, api.ToolCall{
					ID:   uuid.NewString(),
					Name: "task",
					Args: args,
				})
			}
			return modelcall.Completion{ToolCalls: calls}
		case 2:
			stage.Store(3)
			counters.waits.Add(1)
			return modelcall.Completion{ToolCalls: []api.ToolCall{{
				ID:   uuid.NewString(),
				Name: "wait",
				Args: map[string]any{
					"conditions": []any{map[string]any{"kind": "all_workers_idle"}},
				},
			}}}
		case 3:
			stage.Store(4)
			args := (*h).ProgressUpdateArgs(t, ctx, sessID, planOneDone)
			if handles := ackHandles(*h, sessID); len(handles) > 0 {
				args["acknowledge_results"] = handles
			}
			return modelcall.Completion{ToolCalls: []api.ToolCall{{
				ID:   uuid.NewString(),
				Name: "update_progress",
				Args: args,
			}}}
		case 4:
			// Verify acknowledged count and 4 pending rows from persisted progress before early bad draft.
			if rem := (*h).Sessions.Manager.Coordinator.ProgressClosure.UnaccountedResults(sessID); len(rem) != 0 {
				t.Errorf("unaccounted results at early bad draft = %d, want 0", len(rem))
			}
			if snap, snapErr := progress.NewSQLStore((*h).DB, sessionstore.NewSQL((*h).DB)).Snapshot(ctx, sessID); snapErr == nil {
				pending := 0
				for _, r := range snap.Rows {
					if r.State != "done" {
						pending++
					}
				}
				if pending != 4 {
					t.Errorf("pending rows at early bad draft = %d, want 4", pending)
				}
			}
			stage.Store(5)
			return modelcall.Completion{
				Content: "Progress update: row 1 complete; rows 2-5 still open [nonexistent.go:999].",
			}
		case 5:
			if hasOfferedToolWithProps(req.Tools, "instruct_worker", "worker", "instructions") {
				counters.sawInstructTool.Store(true)
			}
			stage.Store(6)
			calls := make([]api.ToolCall, 0, len(followUps))
			for _, f := range followUps {
				calls = append(calls, api.ToolCall{
					ID:   uuid.NewString(),
					Name: "instruct_worker",
					Args: map[string]any{
						"worker":       f.worker,
						"instructions": f.prompt,
					},
				})
			}
			return modelcall.Completion{ToolCalls: calls}
		case 6:
			stage.Store(7)
			counters.waits.Add(1)
			return modelcall.Completion{ToolCalls: []api.ToolCall{{
				ID:   uuid.NewString(),
				Name: "wait",
				Args: map[string]any{
					"conditions": []any{map[string]any{"kind": "all_workers_idle"}},
				},
			}}}
		case 7:
			stage.Store(8)
			args := (*h).ProgressUpdateArgs(t, ctx, sessID, planAllDone)
			if handles := ackHandles(*h, sessID); len(handles) > 0 {
				args["acknowledge_results"] = handles
			}
			return modelcall.Completion{ToolCalls: []api.ToolCall{
				{ID: uuid.NewString(), Name: "command", Args: map[string]any{"command": "cat -n notes.txt"}},
				{ID: uuid.NewString(), Name: "update_progress", Args: args},
			}}
		default:
			stage.Store(9)
			return modelcall.Completion{
				Content: "All five audit rows are complete [missing_file.go:42].",
			}
		}
	}
}

func TestCoordinatorContinuity_CaseA_DeterministicProviderReplay(t *testing.T) {
	for _, forcedLegacyFalseWake := range []bool{false, true} {
		name := "normal_watch"
		if forcedLegacyFalseWake {
			name = "forced_legacy_false_wake"
		}
		t.Run(name, func(t *testing.T) {
			runCaseADeterministicReplay(t, forcedLegacyFalseWake)
		})
	}
}

func runCaseADeterministicReplay(t *testing.T, forcedLegacyFalseWake bool) {
	t.Helper()
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	var h *wiring.Harness
	var counters caseACounters
	var stage atomic.Int32
	var mu sync.Mutex
	parkedOnce := map[string]bool{}
	firstLeaseArmed := make(chan struct{})
	var closeFirstLeaseOnce sync.Once
	defer closeFirstLeaseOnce.Do(func() { close(firstLeaseArmed) })

	client := &continuityReplayClient{
		workerFn: func(ctx context.Context, jobID string, req modelcall.CompletionRequest) modelcall.Completion {
			task, ok := h.Workers.Queue.Get(jobID)
			if !ok || task == nil {
				return modelcall.Completion{Content: "Done."}
			}
			wName := strings.TrimSpace(task.WorkerName)
			// Hold only the final designated runnable worker (w6) until the parent's first
			// all_workers_idle lease is armed, cancellation-aware so teardown never hangs.
			if task.Round == 1 && wName == "w6" {
				select {
				case <-firstLeaseArmed:
				case <-ctx.Done():
					return modelcall.Completion{Content: "Canceled."}
				}
			}
			mu.Lock()
			alreadyParked := parkedOnce[jobID]
			shouldPark := !alreadyParked && ((wName == "w7" && task.Round == 1) || (wName == "w6" && task.Round == 2))
			if shouldPark {
				parkedOnce[jobID] = true
				mu.Unlock()
				gateFile := "w7.gate"
				if wName == "w6" {
					gateFile = "w6.gate"
				}
				return modelcall.Completion{ToolCalls: []api.ToolCall{{
					ID:   uuid.NewString(),
					Name: "command",
					Args: map[string]any{
						"command":        fmt.Sprintf("while [ ! -f %s ]; do sleep 0.05; done; cat notes.txt", gateFile),
						"until_complete": true,
					},
				}}}
			}
			mu.Unlock()
			status := "partial"
			if wName == "w1" || task.Round >= 2 {
				status = "complete"
			}
			return modelcall.Completion{ToolCalls: []api.ToolCall{
				delivers(status, fmt.Sprintf("%s round %d %s.", wName, task.Round, status)),
			}}
		},
	}

	h = wiring.BuildForTest(t, wiring.WithLLMClient(client))
	off := false
	testutil.FailErr(t, "disable scanners", h.Boards.Snapshot.SecurityScanners.PutGlobal(
		settings.SecurityScannersUserOverlay{Enabled: &off},
	))
	ctx := h.OwnerCtx(t, t.Context())
	dir := h.ProjectDir(t, "case-a-replay")
	wiring.WriteTestProjectApprovalsAllowWrite(t, dir)
	testutil.FailErr(t, "seed notes.txt", os.WriteFile(
		filepath.Join(dir, "notes.txt"), []byte("line one verified\nline two verified\n"), 0o600,
	))
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)
	h.SeedProgress(t, ctx, sess.ID)
	client.coordFn = buildCaseACoordStep(t, &h, sess.ID, &counters, &stage)
	awaitStore := &await.Store{DB: h.DB}
	h.Start(t)

	_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Audit all five rows before reporting.")
	testutil.FailErr(t, "initial prompt", err)

	// Wait until parent's first all_workers_idle lease is armed and w7 is parked,
	// BEFORE releasing the last runnable round-1 publication (w6).
	var firstLease await.Lease
	testutil.WaitFor(t, "first parent all_workers_idle lease armed while w7 parked", func() bool {
		lease, ok, leaseErr := awaitStore.ForSession(ctx, sess.ID)
		if leaseErr != nil || !ok || len(lease.Conditions) == 0 || lease.Conditions[0].Kind != "all_workers_idle" {
			return false
		}
		tasks, listErr := h.Workers.Queue.ListBySession(ctx, sess.ProjectID, sess.ID)
		if listErr != nil || len(tasks) < 7 {
			return false
		}
		for i := range tasks {
			if tasks[i].WorkerName == "w7" && tasks[i].Round == 1 && tasks[i].Status == api.WorkerStatusWaiting {
				firstLease = lease
				return true
			}
		}
		return false
	})
	closeFirstLeaseOnce.Do(func() { close(firstLeaseArmed) })

	var w7Task *api.WorkerTask
	testutil.WaitFor(t, "six round-1 workers finished after first lease armed while w7 parked", func() bool {
		tasks, listErr := h.Workers.Queue.ListBySession(ctx, sess.ProjectID, sess.ID)
		if listErr != nil || len(tasks) < 7 {
			return false
		}
		done := 0
		w7Task = nil
		for i := range tasks {
			tk := tasks[i]
			if tk.Round == 1 && tk.Status == api.WorkerStatusComplete {
				done++
			}
			if tk.WorkerName == "w7" && tk.Round == 1 && tk.Status == api.WorkerStatusWaiting {
				w7Task = &tk
			}
		}
		return done == 6 && w7Task != nil
	})
	// First lease must STILL be armed after the last runnable publication (w6) while w7 is parked.
	stillArmed, hasFirstLease, err := awaitStore.ForSession(ctx, sess.ID)
	testutil.FailErr(t, "recheck first parent wait lease", err)
	if !hasFirstLease || stillArmed.ID != firstLease.ID {
		t.Fatalf("first parent lease did not stay armed while w7 parked: ok=%t got=%s want=%s",
			hasFirstLease, stillArmed.ID, firstLease.ID)
	}

	releaseRunningRead := func(gateFile string) {
		t.Helper()
		testutil.FailErr(t, "release "+gateFile, os.WriteFile(filepath.Join(dir, gateFile), []byte("go\n"), 0o600))
	}

	if forcedLegacyFalseWake {
		_, err = awaitStore.SettleLease(ctx, firstLease.ID, "matched", await.Condition{Kind: "all_workers_idle"})
		testutil.FailErr(t, "force legacy false wake", err)
		h.Sessions.Manager.Runner.Coordinator.CoordinatorLoop().Nudges.NudgeLegFinished(
			ctx, sess.ID, firstLease.Deadline, "forced-legacy-wake",
		)
	} else {
		releaseRunningRead("w7.gate")
	}

	// Synchronize fresh second parent all_workers_idle lease independently of child parking.
	var secondLease await.Lease
	testutil.WaitFor(t, "fresh second parent all_workers_idle lease armed", func() bool {
		lease, ok, leaseErr := awaitStore.ForSession(ctx, sess.ID)
		if leaseErr != nil || !ok || lease.ID == firstLease.ID {
			return false
		}
		if len(lease.Conditions) == 0 || lease.Conditions[0].Kind != "all_workers_idle" {
			return false
		}
		secondLease = lease
		return true
	})

	// Wait for w6 round 2 to park on its running read and verify 5 distinct round-2 operations.
	var w6Task *api.WorkerTask
	testutil.WaitFor(t, "five round-2 follow-ups with w6 parked", func() bool {
		tasks, listErr := h.Workers.Queue.ListBySession(ctx, sess.ProjectID, sess.ID)
		if listErr != nil {
			return false
		}
		r2 := 0
		w6Task = nil
		for i := range tasks {
			tk := tasks[i]
			if tk.Round == 2 {
				r2++
				if tk.WorkerName == "w6" && tk.Status == api.WorkerStatusWaiting {
					w6Task = &tk
				}
			}
		}
		return r2 == 5 && w6Task != nil
	})
	assertFiveDistinctRound2Operations(t, ctx, h, sess.ProjectID, sess.ID)

	if forcedLegacyFalseWake {
		releaseRunningRead("w7.gate")
	}
	releaseRunningRead("w6.gate")

	var publishedMsgs []api.Message
	testutil.WaitFor(t, "single published completion report after one final citation repair", func() bool {
		msgs, msgErr := h.Sessions.Manager.Runner.Transcript.GetMessages(ctx, sess.ID)
		if msgErr != nil {
			return false
		}
		publishedMsgs = nil
		for _, m := range msgs {
			if m.Role == api.MessageRoleAssistant && len(m.ToolCalls) == 0 && !api.IsAgentNoteMessage(m) {
				publishedMsgs = append(publishedMsgs, m)
			}
		}
		return len(publishedMsgs) >= 1 && stage.Load() >= 9
	})

	if !counters.sawInstructTool.Load() {
		t.Fatal("instruct_worker with worker+instructions schema was not offered after wake")
	}
	if counters.earlyRepairs.Load() != 0 {
		t.Fatalf("early bad citation opened %d citation repairs, want 0", counters.earlyRepairs.Load())
	}
	if counters.finalRepairs.Load() != 1 {
		t.Fatalf("final citation repairs = %d, want 1", counters.finalRepairs.Load())
	}
	if counters.waits.Load() < 2 || secondLease.ID == "" || secondLease.ID == firstLease.ID {
		t.Fatalf("waits=%d first=%s second=%s", counters.waits.Load(), firstLease.ID, secondLease.ID)
	}
	if len(publishedMsgs) != 1 {
		t.Fatalf("published completion reports = %d, want 1", len(publishedMsgs))
	}
	finalMsg := publishedMsgs[0]
	if !strings.Contains(finalMsg.Content, "notes.txt#L1") || finalMsg.Grounding == nil {
		t.Fatalf("promoted final report missing repaired citation or grounding: content=%q grounding=%+v",
			finalMsg.Content, finalMsg.Grounding)
	}
	// Verify acknowledgements and terminal progress from persisted state.
	if rem := h.Sessions.Manager.Coordinator.ProgressClosure.UnaccountedResults(sess.ID); len(rem) != 0 {
		t.Fatalf("persisted unaccounted results after final report = %d, want 0", len(rem))
	}
	progSnap, err := progress.NewSQLStore(h.DB, sessionstore.NewSQL(h.DB)).Snapshot(ctx, sess.ID)
	testutil.FailErr(t, "read persisted progress snapshot", err)
	pendingRows := 0
	for _, row := range progSnap.Rows {
		if row.State != "done" {
			pendingRows++
		}
	}
	if len(progSnap.Rows) != 5 || pendingRows != 0 {
		t.Fatalf("persisted progress rows=%d pending=%d, want 5 rows and 0 pending", len(progSnap.Rows), pendingRows)
	}
	t.Logf("DC07_CASE_A_REPLAY mode=%s requests=%d waits=%d early_repairs=%d final_repairs=%d publications=%d first_lease=%s second_lease=%s",
		map[bool]string{false: "normal", true: "forced_legacy"}[forcedLegacyFalseWake],
		counters.requests.Load(), counters.waits.Load(),
		counters.earlyRepairs.Load(), counters.finalRepairs.Load(), len(publishedMsgs), firstLease.ID, secondLease.ID)
}

func assertFiveDistinctRound2Operations(t *testing.T, ctx context.Context, h *wiring.Harness, projectID, sessID string) {
	t.Helper()
	tasks, err := h.Workers.Queue.ListBySession(ctx, projectID, sessID)
	testutil.FailErr(t, "list tasks for round-2 op check", err)
	r1Child := map[string]string{}
	for _, tk := range tasks {
		if tk.Round == 1 {
			if tk.WorkerName == "" || tk.ChildSessionID == "" {
				t.Fatalf("round-1 task missing identity: %+v", tk)
			}
			r1Child[tk.WorkerName] = tk.ChildSessionID
		}
	}
	wantNames := map[string]bool{"w2": true, "w3": true, "w4": true, "w5": true, "w6": true}
	r2Jobs := map[string]api.WorkerTask{}
	for _, tk := range tasks {
		if tk.Round == 1 {
			continue
		}
		if tk.Round != 2 || !wantNames[tk.WorkerName] {
			t.Fatalf("unexpected follow-up round=%d worker=%q", tk.Round, tk.WorkerName)
		}
		if _, dup := r2Jobs[tk.WorkerName]; dup {
			t.Fatalf("duplicate round-2 job for worker %s", tk.WorkerName)
		}
		if tk.ChildSessionID == "" || tk.ChildSessionID != r1Child[tk.WorkerName] {
			t.Fatalf("worker %s round 2 child %q != round 1 %q", tk.WorkerName, tk.ChildSessionID, r1Child[tk.WorkerName])
		}
		r2Jobs[tk.WorkerName] = tk
	}
	if len(r2Jobs) != 5 {
		t.Fatalf("round-2 follow-up workers = %d, want exact w2-w6", len(r2Jobs))
	}
	rows, err := h.DB.QueryContext(ctx,
		`SELECT operation_id, receipt_json FROM worker_operations WHERE kind = 'start_round' AND session_id = ?`,
		sessID,
	)
	testutil.FailErr(t, "query start_round operations", err)
	defer rows.Close()
	matchedJobs := map[string]string{}
	seenOps := map[string]bool{}
	for rows.Next() {
		var opID, raw string
		testutil.FailErr(t, "scan worker_operation", rows.Scan(&opID, &raw))
		var rec workerrecords.RoundStartReceipt
		testutil.FailErr(t, "unmarshal RoundStartReceipt", json.Unmarshal([]byte(raw), &rec))
		if rec.Ordinal != 2 {
			continue
		}
		if opID == "" || seenOps[opID] {
			t.Fatalf("duplicate or empty operation_id %q", opID)
		}
		seenOps[opID] = true
		matchedJobs[rec.JobID] = opID
	}
	testutil.FailErr(t, "iterate worker_operations", rows.Err())
	for name, tk := range r2Jobs {
		if matchedJobs[tk.ID] == "" {
			t.Fatalf("round-2 worker %s job %s has no persisted RoundStartReceipt", name, tk.ID)
		}
	}
}

func TestCoordinatorContinuity_CompactionRestartAndGenuineHoldRecovery(t *testing.T) {
	t.Run("genuine_hold_blocks_until_release", func(t *testing.T) {
		runCompactionRestartScenario(t, true)
	})
	t.Run("autonomous_recovery_without_hold", func(t *testing.T) {
		runCompactionRestartScenario(t, false)
	})
}

func runCompactionRestartScenario(t *testing.T, withGenuineHold bool) {
	t.Helper()
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	stateDir := t.TempDir()
	wiring.CleanupBundledRuntime(t, filepath.Join(stateDir, "config"))
	projDir := filepath.Join(t.TempDir(), "proj")
	testutil.FailErr(t, "mkdir proj", os.MkdirAll(projDir, 0o755))
	wiring.WriteTestProjectApprovalsAllowWrite(t, projDir)
	testutil.FailErr(t, "seed doc.txt", os.WriteFile(filepath.Join(projDir, "doc.txt"), []byte("fact one\n"), 0o600))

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
				if withGenuineHold {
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

	_, err = h1.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Check doc.txt via worker.")
	testutil.FailErr(t, "phase 1 prompt", err)
	_, err = h1.Sessions.Manager.Runner.History.ForceCompact(ctx, sess.ID)
	testutil.FailErr(t, "real ForceCompact", err)

	tasks, err := h1.Workers.Queue.ListBySession(ctx, sess.ProjectID, sess.ID)
	testutil.FailErr(t, "list phase 1 tasks", err)
	if len(tasks) != 1 {
		t.Fatalf("phase 1 workers = %d, want 1", len(tasks))
	}
	workerJobID := tasks[0].ID

	var runID, askPhaseID string
	if withGenuineHold {
		active, runErr := h1.Workflows.Manager.Store.Runs.ActiveBySession(ctx, sess.ID)
		testutil.FailErr(t, "load active run", runErr)
		ui, uiErr := h1.Workflows.Manager.Presentation.ComputeRunUI(ctx, active)
		testutil.FailErr(t, "compute run UI", uiErr)
		if ui.PendingFeedback == nil {
			t.Fatal("expected genuine pending ask_user hold before restart")
		}
		runID, askPhaseID = active.ID, ui.PendingFeedback.PhaseID
	}

	var phase2Calls atomic.Int32
	c2 := &continuityReplayClient{
		coordFn: func(_ context.Context, _ modelcall.CompletionRequest) modelcall.Completion {
			phase2Calls.Add(1)
			return modelcall.Completion{Content: "Recovered after restart with no new user prompt."}
		},
	}
	h2 := wiring.BuildForTestAt(t, stateDir, wiring.WithLLMClient(c2))
	ctx2 := h2.OwnerCtx(t, t.Context())
	h2.Start(t)

	claimed, err := h2.Workers.Queue.ClaimNext(ctx2, worker.ClaimRequest{
		ProjectID:       sess.ProjectID,
		ClaimedBy:       "dc07-restart-fixture",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "claim persisted worker", err)
	if claimed == nil || claimed.ID != workerJobID {
		t.Fatalf("claimed = %+v, want %s", claimed, workerJobID)
	}
	won, err := h2.Workers.Queue.Complete(ctx2, claimed, api.WorkerResult{
		Status:  "complete",
		Summary: "doc.txt verified after restart.",
		CompletionReport: &api.WorkerCompletionReport{
			LegStatus: "complete",
			Brief:     "doc.txt verified after restart.",
		},
	})
	testutil.FailErr(t, "complete persisted worker", err)
	if !won {
		t.Fatal("expected persisted worker completion to win")
	}

	if withGenuineHold {
		// Explicit barrier: wait until worker outcome delivery is processed under the hold.
		testutil.WaitFor(t, "worker completion delivered under active genuine hold", func() bool {
			pending, listErr := h2.Workers.Queue.ListPendingOutcomes(ctx2)
			return listErr == nil && len(pending) == 0
		})
		if got := phase2Calls.Load(); got != 0 {
			t.Fatalf("coordinator calls under active genuine hold = %d, want 0", got)
		}
		// Release genuine hold WITHOUT any new user prompt.
		_, err = h2.Workflows.Manager.Feedback.ResolveUserDecision(ctx2, sess.ID, runID, askPhaseID, []string{"Proceed"}, "")
		testutil.FailErr(t, "release genuine hold", err)
	}

	testutil.WaitFor(t, "exactly one autonomous coordinator resume and publication after restart", func() bool {
		if phase2Calls.Load() < 1 {
			return false
		}
		msgs, msgErr := h2.Sessions.Manager.Runner.Transcript.GetMessages(ctx2, sess.ID)
		if msgErr != nil {
			return false
		}
		for _, m := range msgs {
			if m.Role == api.MessageRoleAssistant && strings.Contains(m.Content, "Recovered after restart") {
				return true
			}
		}
		return false
	})
	if got := phase2Calls.Load(); got != 1 {
		t.Fatalf("autonomous coordinator resumes = %d, want 1", got)
	}
	t.Logf("DC07_RESTART_RECOVERY with_genuine_hold=%t phase2_calls=%d", withGenuineHold, phase2Calls.Load())
}
