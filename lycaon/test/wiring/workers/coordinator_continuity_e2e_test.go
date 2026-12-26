package workers

import (
	"context"
	"database/sql"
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
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/progress"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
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

type workerRoundCounters struct {
	requests        atomic.Int32
	waits           atomic.Int32
	earlyRepairs    atomic.Int32
	finalRepairs    atomic.Int32
	sawInstructTool atomic.Bool
}

func ackHandles(t *testing.T, ctx context.Context, h *wiring.Harness, projectID, sessID string) []any {
	t.Helper()
	reading, err := h.Sessions.Manager.Workers.State.ReadParent(ctx, &api.Session{ID: sessID, ProjectID: projectID})
	testutil.FailErr(t, "read parent worker state for durable unaccounted handles", err)
	recStore := workerrecords.New(h.DB)
	seen := map[string]bool{}
	var handles []any
	for _, jobID := range reading.Obligations().UnaccountedJobIDs {
		names, ok, nameErr := recStore.NamesByJob(ctx, jobID)
		testutil.FailErr(t, "resolve result handle for job "+jobID, nameErr)
		if !ok || strings.TrimSpace(names.Handle) == "" {
			t.Errorf("unaccounted job %s missing durable result handle", jobID)
			continue
		}
		if !seen[names.Handle] {
			seen[names.Handle] = true
			handles = append(handles, names.Handle)
		}
	}
	return handles
}

func buildWorkerRoundCoordinatorStep(
	t *testing.T,
	h **wiring.Harness,
	projectID string,
	sessID string,
	idleLeaseSettledEarly bool,
	counters *workerRoundCounters,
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
		if cur >= 9 {
			start := max(0, len(req.Messages)-5)
			for i := start; i < len(req.Messages); i++ {
				m := req.Messages[i]
				preview := m.Content
				if len(preview) > 220 {
					preview = preview[:220]
				}
				t.Logf("  tail msg[%d/%d] role=%s kind=%s content=%q", i, len(req.Messages), m.Role, m.Kind, preview)
			}
		}
		if isTypedCitationRepair {
			if cur < 9 {
				counters.earlyRepairs.Add(1)
			} else {
				counters.finalRepairs.Add(1)
			}
			var repairID string
			for _, occ := range stall.Draft.Occurrences {
				if occ.RepairID != "" && stall.RepairIDs[occ.RepairID] == stall.Revision {
					repairID = occ.RepairID
					break
				}
			}
			if repairID == "" {
				t.Errorf("citation repair missing current-revision occurrence RepairID (revision=%d occurrences=%d)",
					stall.Revision, len(stall.Draft.Occurrences))
				return modelcall.Completion{Content: "Missing repair ID."}
			}
			return modelcall.Completion{
				Content: fmt.Sprintf("[cite: %s => notes.txt:1]", repairID),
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
					"timeout_ms": 300000,
				},
			}}}
		case 3:
			stage.Store(4)
			args := (*h).ProgressUpdateArgs(t, ctx, sessID, planOneDone)
			handles := ackHandles(t, ctx, *h, projectID, sessID)
			wantHandles := 7
			if idleLeaseSettledEarly {
				wantHandles = 6
			}
			if len(handles) != wantHandles {
				t.Errorf("stage 3 durable unaccounted handles = %d, want %d (closure baseline=%d)",
					len(handles), wantHandles, len((*h).Sessions.Manager.Coordinator.ProgressClosure.UnaccountedResults(sessID)))
			}
			assertHandlesVisibleInRequest(t, "stage 3", req, handles)
			if len(handles) > 0 {
				args["acknowledge_results"] = handles
			}
			return modelcall.Completion{ToolCalls: []api.ToolCall{{
				ID:   uuid.NewString(),
				Name: "update_progress",
				Args: args,
			}}}
		case 4:
			// Verify durable and closure accounting and 4 pending rows from persisted progress before early bad draft.
			if rem := ackHandles(t, ctx, *h, projectID, sessID); len(rem) != 0 {
				t.Errorf("durable unaccounted handles at early bad draft = %v, want 0", rem)
			}
			if rem := (*h).Sessions.Manager.Coordinator.ProgressClosure.UnaccountedResults(sessID); len(rem) != 0 {
				t.Errorf("unaccounted results at early bad draft = %d, want 0", len(rem))
			}
			snap, snapErr := progress.NewSQLStore((*h).DB, sessionstore.NewSQL((*h).DB)).Snapshot(ctx, sessID)
			if snapErr != nil {
				t.Errorf("read persisted progress snapshot at early bad draft: %v", snapErr)
			} else {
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
					"timeout_ms": 300000,
				},
			}}}
		case 7:
			stage.Store(8)
			args := (*h).ProgressUpdateArgs(t, ctx, sessID, planAllDone)
			handles := ackHandles(t, ctx, *h, projectID, sessID)
			wantStage7 := 5
			if idleLeaseSettledEarly {
				wantStage7 = 6
			}
			if len(handles) != wantStage7 {
				t.Errorf("stage 7 durable unaccounted handles = %d, want %d", len(handles), wantStage7)
			}
			assertHandlesVisibleInRequest(t, "stage 7", req, handles)
			if len(handles) > 0 {
				args["acknowledge_results"] = handles
			}
			return modelcall.Completion{ToolCalls: []api.ToolCall{
				reads("notes.txt"),
				{ID: uuid.NewString(), Name: "update_progress", Args: args},
			}}
		default:
			if rem := ackHandles(t, ctx, *h, projectID, sessID); len(rem) != 0 {
				t.Errorf("durable unaccounted handles after stage 7 update = %v, want 0", rem)
			}
			stage.Store(9)
			return modelcall.Completion{
				Content: "All five audit rows are complete [missing_file.go:42].",
			}
		}
	}
}

func TestCoordinatorContinuityThroughWorkerRoundsPublishesOnce(t *testing.T) {
	for _, idleLeaseSettledEarly := range []bool{false, true} {
		name := "workers_settle_before_wake"
		if idleLeaseSettledEarly {
			name = "idle_lease_settled_while_worker_runs"
		}
		t.Run(name, func(t *testing.T) {
			runWorkerRoundContinuity(t, idleLeaseSettledEarly)
		})
	}
}

// A new coordinator request means every call of its previous batch has returned.
// A refused start can never satisfy a later wait for that worker.
func requireWorkerStarts(t *testing.T, ctx context.Context, h *wiring.Harness, sess *api.Session, round int, names ...string) {
	t.Helper()
	tasks, err := h.Workers.Tasks.ListBySession(ctx, sess.ProjectID, sess.ID)
	testutil.FailErr(t, "read worker admissions", err)
	for _, name := range names {
		if slices.ContainsFunc(tasks, func(task api.WorkerTask) bool {
			return task.Round == round && task.WorkerName == name
		}) {
			continue
		}
		messages, err := h.Store.Transcript.GetMessages(ctx, sess.ID)
		testutil.FailErr(t, "read worker start results", err)
		for _, m := range messages {
			if r := m.ToolResult; r != nil && (r.Tool == "task" || r.Tool == "instruct_worker") && r.Outcome != api.ToolResultOutcomeCompleted {
				t.Logf("%s call %s ended as %s with codes %v", r.Tool, r.ToolCallID, r.Outcome, r.Codes)
			}
		}
		t.Fatalf("worker %s did not start round %d", name, round)
	}
}

type holdLastStart struct {
	invocation.Recorder
	arrived chan struct{}
	allow   chan struct{}
}

func (gate *holdLastStart) Begin(ctx context.Context, start invocation.Start) (*api.InvocationReceipt, error) {
	if start.ToolName == "task" && start.Args["name"] == "w6" {
		close(gate.arrived)
		select {
		case <-gate.allow:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return gate.Recorder.Begin(ctx, start)
}

func runWorkerRoundContinuity(t *testing.T, idleLeaseSettledEarly bool) {
	t.Helper()
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	var h *wiring.Harness
	var counters workerRoundCounters
	var stage atomic.Int32
	var mu sync.Mutex
	parkedOnce := map[string]bool{}
	readOnce := map[string]bool{}
	gate := &holdLastStart{arrived: make(chan struct{}), allow: make(chan struct{})}
	firstLeaseArmed := make(chan struct{})
	var closeFirstLeaseOnce sync.Once
	defer closeFirstLeaseOnce.Do(func() { close(firstLeaseArmed) })

	client := &continuityReplayClient{
		workerFn: func(ctx context.Context, jobID string, req modelcall.CompletionRequest) modelcall.Completion {
			task, ok := h.Workers.Tasks.Get(jobID)
			if !ok || task == nil {
				return modelcall.Completion{Content: "Done."}
			}
			wName := strings.TrimSpace(task.WorkerName)
			// Hold only the final designated runnable worker (w6) until the parent's first
			// all_workers_idle lease is armed, cancellation-aware so teardown never hangs.
			if task.Round == 1 && wName == "w1" {
				select {
				case <-gate.arrived:
				case <-ctx.Done():
					return modelcall.Completion{Content: "Canceled."}
				}
			}
			if task.Round == 1 && wName != "w7" && wName != "w1" {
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
				readOnce[jobID] = true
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
			if !readOnce[jobID] {
				readOnce[jobID] = true
				mu.Unlock()
				return modelcall.Completion{ToolCalls: []api.ToolCall{reads("notes.txt")}}
			}
			mu.Unlock()
			_ = req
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
	dir := h.ProjectDir(t, "worker-rounds")
	wiring.WriteTestProjectApprovalsAllowWrite(t, dir)
	testutil.FailErr(t, "seed notes.txt", os.WriteFile(
		filepath.Join(dir, "notes.txt"), []byte("line one verified\nline two verified\n"), 0o600,
	))
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureOrchestrate}, dir)
	testutil.FailErr(t, "create session", err)
	h.SeedProgress(t, ctx, sess.ID)
	gate.Recorder = h.Sessions.Manager.Coordinator.Tools.Invocations
	h.Sessions.Manager.Coordinator.Tools.Invocations = gate
	client.coordFn = buildWorkerRoundCoordinatorStep(t, &h, sess.ProjectID, sess.ID, idleLeaseSettledEarly, &counters, &stage)
	awaitStore := &await.Store{DB: h.DB}
	h.Start(t)

	prompt := make(chan error, 1)
	go func() {
		_, err := h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Audit all five rows before reporting.")
		prompt <- err
	}()

	testutil.WaitFor(t, "first worker result before final start", func() bool {
		base, armed := h.Sessions.Manager.Coordinator.ProgressClosure.Baseline(sess.ID)
		if !armed {
			return stage.Load() >= 3
		}
		first, ok := h.Workers.Tasks.Get(base.JobIDs[0])
		if !ok || first.WorkerName != "w1" {
			t.Fatalf("unexpected first worker: %+v", first)
		}
		t.Logf("first worker %s completed before w6 admission", first.WorkerName)
		return true
	})
	close(gate.allow)
	testutil.FailErr(t, "initial prompt", testutil.Receive(t, "prompt released", prompt))
	testutil.WaitFor(t, "first worker batch returned", func() bool { return stage.Load() >= 3 })
	requireWorkerStarts(t, ctx, h, sess, 1, "w1", "w2", "w3", "w4", "w5", "w6", "w7")

	// Wait until parent's first all_workers_idle lease is armed and w7 is parked,
	// BEFORE releasing the last runnable round-1 publication (w6).
	var firstLease await.Lease
	testutil.WaitFor(t, "first parent all_workers_idle lease armed while w7 parked", func() bool {
		lease, ok, leaseErr := awaitStore.ForSession(ctx, sess.ID)
		if leaseErr != nil || !ok || len(lease.Conditions) == 0 || lease.Conditions[0].Kind != "all_workers_idle" {
			return false
		}
		tasks, listErr := h.Workers.Tasks.ListBySession(ctx, sess.ProjectID, sess.ID)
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
		tasks, listErr := h.Workers.Tasks.ListBySession(ctx, sess.ProjectID, sess.ID)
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

	if idleLeaseSettledEarly {
		winner := await.Condition{Kind: "all_workers_idle"}
		won, settleErr := awaitStore.SettleLease(ctx, firstLease.ID, "resolved", winner)
		testutil.FailErr(t, "settle the idle lease while a worker runs", settleErr)
		if !won {
			t.Fatalf("expected SettleLease on first parent lease %s to win", firstLease.ID)
		}
		h.Sessions.Manager.Runner.Coordinator.CoordinatorLoop().Subscriptions.Deliveries.NotifyWatchLeaseResolved(
			ctx, sess.ID, firstLease.ID, winner,
		)
	} else {
		releaseRunningRead("w7.gate")
	}

	testutil.WaitFor(t, "follow-up batch returned", func() bool { return stage.Load() >= 7 })
	requireWorkerStarts(t, ctx, h, sess, 2, "w2", "w3", "w4", "w5", "w6")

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
		tasks, listErr := h.Workers.Tasks.ListBySession(ctx, sess.ProjectID, sess.ID)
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

	if idleLeaseSettledEarly {
		// Confirm w7 was STILL parked when early draft rejection and restored instruct_worker ran.
		w7Now, ok := h.Workers.Tasks.Get(w7Task.ID)
		if !ok || w7Now == nil || w7Now.Status != api.WorkerStatusWaiting {
			t.Fatalf("expected w7 to still be parked after the early idle-lease settlement, got %+v", w7Now)
		}
		releaseRunningRead("w7.gate")
	}
	releaseRunningRead("w6.gate")

	var lastDrainState string
	testutil.WaitFor(t, "session drained after single final citation repair and publication", func() bool {
		if stage.Load() < 9 {
			return false
		}
		curSess, sErr := sessionstore.NewSQL(h.DB).Sessions.Get(ctx, sess.ID)
		_, hasLease, lErr := awaitStore.ForSession(ctx, sess.ID)
		pendingResumes, rErr := pendingSessionResumes(ctx, awaitStore, sess.ID)
		pending, pErr := h.Workers.Tasks.ListPendingOutcomes(ctx)
		statusStr := ""
		if curSess != nil {
			statusStr = string(curSess.Status)
		}
		sleepRec, sleepArmed := h.Sessions.Manager.Runner.Coordinator.CoordinatorLoop().Waits.ActiveSleepRecord(sess.ID)
		hasPendingWakes := h.Sessions.Manager.Runner.Coordinator.CoordinatorLoop().Nudges.HasPendingLoopWakes(sess.ID)
		msgsNow, _ := h.Sessions.Manager.Runner.Transcript.GetMessages(ctx, sess.ID)
		pubNow := 0
		for _, m := range msgsNow {
			if m.Role == api.MessageRoleAssistant && len(m.ToolCalls) == 0 && !api.IsAgentNoteMessage(m) {
				pubNow++
			}
		}
		state := fmt.Sprintf("status=%q hasLease=%t resumes=%d pending=%d finalRepairs=%d pub=%d sleep=(%t,%s,%s) wakes=%t sErr=%v lErr=%v rErr=%v pErr=%v",
			statusStr, hasLease, pendingResumes, len(pending), counters.finalRepairs.Load(), pubNow,
			sleepArmed, sleepRec.Kind, sleepRec.DecisionReason, hasPendingWakes, sErr, lErr, rErr, pErr)
		if state != lastDrainState {
			lastDrainState = state
			t.Logf("drain state: %s", state)
		}
		if sErr != nil || curSess == nil || curSess.Status != api.SessionStatusIdle {
			return false
		}
		if lErr != nil || hasLease || rErr != nil || pendingResumes != 0 || hasPendingWakes {
			return false
		}
		return pErr == nil && len(pending) == 0
	})
	msgs, err := h.Sessions.Manager.Runner.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "load final transcript after drain", err)
	var publishedMsgs []api.Message
	for _, m := range msgs {
		if m.Role == api.MessageRoleAssistant && len(m.ToolCalls) == 0 && !api.IsAgentNoteMessage(m) {
			publishedMsgs = append(publishedMsgs, m)
		}
	}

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
	assertWaitLeaseWinner(t, ctx, h.DB, "first", firstLease.ID, "all_workers_idle")
	assertWaitLeaseWinner(t, ctx, h.DB, "second", secondLease.ID, "all_workers_idle")
	if len(publishedMsgs) != 1 {
		t.Fatalf("published completion reports = %d, want 1", len(publishedMsgs))
	}
	finalMsg := publishedMsgs[0]
	if finalMsg.Kind != api.MessageKindCompletionReport ||
		!strings.Contains(finalMsg.Content, "All five audit rows are complete") ||
		(!strings.Contains(finalMsg.Content, "notes.txt#L1") && !strings.Contains(finalMsg.Content, "notes.txt:1")) {
		t.Fatalf("promoted final report missing completion_report kind, retained body, or repaired citation: kind=%q content=%q",
			finalMsg.Kind, finalMsg.Content)
	}
	assertTracedFileGrounding(t, finalMsg, "notes.txt", 1)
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
	t.Logf("worker round continuity mode=%s requests=%d waits=%d early_repairs=%d final_repairs=%d publications=%d first_lease=%s second_lease=%s",
		map[bool]string{false: "workers_settle_before_wake", true: "idle_lease_settled_while_worker_runs"}[idleLeaseSettledEarly],
		counters.requests.Load(), counters.waits.Load(),
		counters.earlyRepairs.Load(), counters.finalRepairs.Load(), len(publishedMsgs), firstLease.ID, secondLease.ID)
}

func assertFiveDistinctRound2Operations(t *testing.T, ctx context.Context, h *wiring.Harness, projectID, sessID string) {
	t.Helper()
	tasks, err := h.Workers.Tasks.ListBySession(ctx, projectID, sessID)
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

func pendingSessionResumes(ctx context.Context, store *await.Store, sessID string) (int, error) {
	leases, err := store.PendingAgentResumes(ctx)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, lease := range leases {
		if lease.SessionID == sessID {
			count++
		}
	}
	return count, nil
}

func assertHandlesVisibleInRequest(t *testing.T, label string, req modelcall.CompletionRequest, handles []any) {
	t.Helper()
	var buf strings.Builder
	for _, m := range req.Messages {
		buf.WriteString(m.Content)
		buf.WriteByte('\n')
	}
	combined := buf.String()
	for _, raw := range handles {
		h, ok := raw.(string)
		if !ok || strings.TrimSpace(h) == "" {
			t.Errorf("%s: non-string or empty handle %#v", label, raw)
			continue
		}
		if !strings.Contains(combined, h) {
			t.Errorf("%s: worker result handle %q not visible in provider request messages", label, h)
		}
	}
}

func assertTracedFileGrounding(t *testing.T, msg api.Message, wantPathSuffix string, wantLine int) {
	t.Helper()
	if msg.Grounding == nil || !msg.Grounding.Traced || msg.Grounding.EvidenceOptional {
		t.Fatalf("expected traced non-optional grounding, got %+v", msg.Grounding)
	}
	for _, ce := range msg.Grounding.CitedEvidence {
		if (ce.Path == wantPathSuffix || strings.HasSuffix(ce.Path, "/"+wantPathSuffix)) && ce.Line == wantLine {
			return
		}
	}
	t.Fatalf("expected cited evidence entry for %s:%d, got %+v", wantPathSuffix, wantLine, msg.Grounding.CitedEvidence)
}

func assertWaitLeaseWinner(
	t *testing.T,
	ctx context.Context,
	q interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	},
	label, leaseID, wantKind string,
) {
	t.Helper()
	var leaseStatus, winnerJSON string
	err := q.QueryRowContext(ctx,
		`SELECT status, COALESCE(winner_json, '') FROM wait_leases WHERE id = ?`,
		leaseID,
	).Scan(&leaseStatus, &winnerJSON)
	testutil.FailErr(t, "read "+label+" wait lease "+leaseID, err)
	var winner await.Condition
	if winnerJSON != "" {
		testutil.FailErr(t, "decode "+label+" wait lease winner_json", json.Unmarshal([]byte(winnerJSON), &winner))
	}
	if leaseStatus != "resolved" || winner.Kind != wantKind {
		t.Fatalf("%s wait lease %s: status=%q winner=%+v, want status=resolved kind=%q",
			label, leaseID, leaseStatus, winner, wantKind)
	}
}
