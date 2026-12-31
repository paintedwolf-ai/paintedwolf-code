package session_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/reporting"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const fittedSessionHardContextTokens = 200000

type fittedScriptedClient struct {
	mu    sync.Mutex
	steps []modelcall.StreamChunk
	idx   int
	reqs  []modelcall.CompletionRequest
}

func (c *fittedScriptedClient) Complete(_ context.Context, _ modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return &modelcall.Completion{Content: "Done."}, nil
}

func (c *fittedScriptedClient) Stream(_ context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	c.mu.Lock()
	c.reqs = append(c.reqs, req)
	var step modelcall.StreamChunk
	if c.idx < len(c.steps) {
		step = c.steps[c.idx]
		c.idx++
	} else {
		step = modelcall.StreamChunk{Content: "Done."}
	}
	c.mu.Unlock()
	ch := make(chan modelcall.StreamChunk, 2)
	ch <- step
	ch <- modelcall.StreamChunk{Done: true}
	close(ch)
	return ch, nil
}

func (c *fittedScriptedClient) reqCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.reqs)
}

func (c *fittedScriptedClient) reqAt(i int) modelcall.CompletionRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reqs[i]
}

func (c *fittedScriptedClient) lastReq() modelcall.CompletionRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reqs[len(c.reqs)-1]
}

type fittedSessionHarness struct {
	mgr   *session.Host
	store *store.Repositories
	prog  progress.Store
	sess  *wire.Session
	llm   *fittedScriptedClient
	jobs  *settledRounds
}

type fittedSummarizer struct{}

func (fittedSummarizer) Summarize(_ context.Context, _, _ string, _ int) (string, error) {
	return "Compacted prior exploration turns.", nil
}

type fittedSessionBoard struct {
	seq atomic.Int64
}

func (b *fittedSessionBoard) BuildBoardSnapshot(context.Context, string, string, string, wire.BoardDetailLevel, []projectroot.RootRef) (*wire.BoardSnapshot, error) {
	n := b.seq.Add(1)
	return &wire.BoardSnapshot{
		Host:            &wire.BoardHostSlice{OS: fmt.Sprintf("linux-%d", n)},
		PackContentHash: fmt.Sprintf("fitted-board-%d", n),
	}, nil
}

func (*fittedSessionBoard) FormatBoardInject(wire.BoardSnapshot, bool, time.Time) (string, bool) {
	return "Pack board: active coordinator items.", true
}

type emptyToolsRegistry struct {
	tools.ToolRegistry
}

func (emptyToolsRegistry) List() []tools.ToolMeta { return nil }

type fittedCycleLedger struct {
	tasks   []wire.WorkerTask
	pending []wire.WorkerTask
}

func (l *fittedCycleLedger) ListBySession(_ context.Context, projectID, sessionID string, statuses ...wire.WorkerStatus) ([]wire.WorkerTask, error) {
	var out []wire.WorkerTask
	for _, tk := range l.tasks {
		if projectID != "" && tk.ProjectID != projectID {
			continue
		}
		if tk.ParentSessionID != sessionID {
			continue
		}
		if len(statuses) > 0 && !slices.Contains(statuses, tk.Status) {
			continue
		}
		out = append(out, tk)
	}
	return out, nil
}

func (l *fittedCycleLedger) ListPendingOutcomesForParent(_ context.Context, projectID, parentSessionID string) ([]wire.WorkerTask, error) {
	var out []wire.WorkerTask
	for _, task := range l.pending {
		if task.ProjectID == projectID && task.ParentSessionID == parentSessionID {
			out = append(out, task)
		}
	}
	return out, nil
}

func (l *fittedCycleLedger) ListPendingOverlaysForParent(ctx context.Context, projectID, parentSessionID string) ([]wire.WorkerTask, error) {
	return l.ListBySession(ctx, projectID, parentSessionID, wire.WorkerStatusComplete)
}

func (l *fittedCycleLedger) ParentGeneration(context.Context, string) (int64, error) { return 0, nil }

func (l *fittedCycleLedger) ReadTask(_ context.Context, id string) (*wire.WorkerTask, bool, error) {
	task, found := l.Get(id)
	return task, found, nil
}

func (l *fittedCycleLedger) Get(id string) (*wire.WorkerTask, bool) {
	for i := range l.tasks {
		if l.tasks[i].ID == id {
			cp := l.tasks[i]
			return &cp, true
		}
	}
	return nil, false
}

var _ workeroutcomes.CycleLedger = (*fittedCycleLedger)(nil)

func fittedExecutionReceipt(batch, call, tool, digest, verdict, revision, root string, args map[string]any, startedAt, settledAt time.Time) wire.Message {
	settled := settledAt
	receipt := &wire.InvocationReceipt{
		ID:               "receipt-" + call,
		Tool:             tool,
		ToolCallID:       call,
		ArgsDigest:       digest,
		Status:           wire.InvocationStatusCompleted,
		Invoked:          true,
		StartedAt:        startedAt,
		SettledAt:        &settled,
		SourceVerdict:    verdict,
		SourceRevision:   revision,
		SourceRootDigest: root,
	}
	return wire.Message{
		ID:   "msg-" + call,
		Role: wire.MessageRoleTool,
		ToolResult: &wire.ToolResult{
			Tool:               tool,
			ToolCallID:         call,
			AssistantMessageID: batch,
			Content:            fmt.Sprintf("%s verdict=%s source=%s", tool, verdict, revision),
			Invocation:         receipt,
			ToolArgs:           args,
		},
	}
}

func findMessageContaining(req modelcall.CompletionRequest, needle string) string {
	for _, msg := range req.Messages {
		if strings.Contains(msg.Content, needle) {
			return msg.Content
		}
		if msg.ToolResult != nil && strings.Contains(msg.ToolResult.Content, needle) {
			return msg.ToolResult.Content
		}
		for _, p := range msg.ContentParts {
			if strings.Contains(p.Content, needle) {
				return p.Content
			}
		}
	}
	return ""
}

func newFittedSessionHarness(t *testing.T, limits settings.SessionLimits, steps []modelcall.StreamChunk, withTools bool) fittedSessionHarness {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "session-fitted.db")
	st := store.NewSQL(sqlDB)
	prog := progress.NewSQLStore(sqlDB, st)
	client := &fittedScriptedClient{steps: steps}

	var reg tools.ToolRegistry
	var rtMeta func(*session.Host)
	if withTools {
		rt := newContextualToolsRuntime(t, configlayout.FindModuleRoot())
		dreg := rt.Registry
		schemas, err := toolschema.LoadBundled()
		testutil.FailErr(t, "LoadBundled", err)
		rt.Executor.Metadata.SetToolSchemas(schemas)
		for _, name := range []string{"command", "instruct_worker", "wait", "task", "worker_history", "pack_board", "promote_overlay"} {
			n := name
			err := dreg.Register(n, func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
				return "ok:" + n, nil
			})
			testutil.FailErr(t, "register "+n, err)
		}
		err = dreg.Register("update_progress", reporting.ProgressHandler(prog, nil))
		testutil.FailErr(t, "register update_progress", err)
		reg = dreg
		rtMeta = func(m *session.Host) {
			m.Coordinator.Guards.SetToolMetadata(rt.Executor.Metadata)
		}
	} else {
		reg = emptyToolsRegistry{ToolRegistry: toolstest.NewRegistry()}
	}

	mgr := session.NewHost(st, session.Models{Client: client, Limits: limits}, reg)
	mgr.SetProjectRegistry(project.NewSQLRegistry(sqlDB))
	mgr.SetProgressStore(prog)
	mgr.SetWorkerQueue(worker.NewSQLServices(sqlDB, 1).Tasks, nil, nil)
	mgr.Workers.State.SetWorkerFacts(workeroutcomes.WorkerFactsPort{Records: workerrecords.New(sqlDB)})
	cfg := compaction.DefaultCompactionConfig()
	cfg.Enabled = true
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: fittedSessionHardContextTokens, HardCeilingPct: 100, TargetPct: 1})
	cfg.ChunkTokenThreshold = 50
	cfg.ChunkStrategyDefault = "truncate"
	cfg.ChunkMinSavingsTokens = 100
	cfg.ChunkTargetTokens = 30
	mgr.Runner.History.SetCompactor(compaction.NewSimpleCompactor(cfg, fittedSummarizer{}))

	agents := orchestration.NewMemoryAgentRegistry()
	testutil.FailErr(t, "LoadRequiredAgentRegistry", orchestration.LoadRequiredAgentRegistry(context.Background(), agents))
	mgr.Profiles.SetAgentRegistry(agents)
	testutil.FailErr(t, "InstallAnchorRegistry", mgr.Coordinator.Guidance.InstallAnchorRegistry())
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	board := &fittedSessionBoard{}
	mgr.Coordinator.Runtime.SetBoardInject(board, board, nil)
	mgr.Coordinator.Runtime.Board().SetInjectRenderer(nil)

	dir := t.TempDir()
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)
	oartest.InstallCloseoutPolicy(t, mgr)
	if rtMeta != nil {
		rtMeta(mgr)
	}
	wireBundledToolPolicyForTest(t, mgr)

	sess, err := st.Sessions.Create(t.Context(), wire.CreateSessionRequest{
		ProjectID: testdbseed.DefaultProjectID,
		Posture:   wire.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testdbseed.BindSessionWorkspace(t, sqlDB, sess.ID, dir)
	testutil.FailErr(t, "SetAgentType", st.Sessions.UpdateSession(t.Context(), sess.ID, func(s *wire.Session) { s.AgentType = orchestration.ProfileCoordinator }))
	sess.AgentType = orchestration.ProfileCoordinator
	testdbseed.InsertWorkflowRun(t, sqlDB, "run-"+sess.ID, sess.ID, testdbseed.DefaultProjectID)
	return fittedSessionHarness{mgr: mgr, store: st, prog: prog, sess: sess, llm: client, jobs: newSettledRounds(mgr)}
}

type fittedMetrics struct {
	toolUse          modelcall.ToolUse
	toolNames        []string
	proseBytes       int
	guidanceBytes    int
	evidenceBytes    int
	schemaBytes      int
	totalWire        int
	estTokens        int
	availTokens      int
	standingIdx      int
	historyIdx       int
	cueIdx           int
	boardIdx         int
	cueCode          string
	liveSysParts     int
	histNoneParts    int
	retainedOvHandle bool
	blocks           []string
}

func inspectFittedRequest(t *testing.T, branch string, req modelcall.CompletionRequest) fittedMetrics {
	t.Helper()
	var bps []providerwire.PromptCacheBreakpoint
	m := fittedMetrics{
		toolUse:     req.ToolUse,
		standingIdx: -1,
		historyIdx:  -1,
		cueIdx:      -1,
		boardIdx:    -1,
	}
	for i, msg := range req.Messages {
		if msg.PromptCacheBreakpoint != wire.PromptCacheTierNone {
			bps = append(bps, providerwire.PromptCacheBreakpoint{Index: i, Tier: msg.PromptCacheBreakpoint})
			if msg.PromptCacheBreakpoint == wire.PromptCacheTierStanding {
				m.standingIdx = i
			}
			if msg.PromptCacheBreakpoint == wire.PromptCacheTierHistory {
				m.historyIdx = i
			}
		}
		if msg.ID == "host-plan-completion-cue" {
			m.cueIdx = i
			m.cueCode = msg.HostSignalID
		}
		if msg.ID == "host-pack-board" || (msg.Role == wire.MessageRoleSystem && strings.Contains(msg.Content, "## Pack board (host)")) {
			m.boardIdx = i
		}
		for _, p := range msg.ContentParts {
			if p.Source == "kick_instruction" && p.Authority == wire.ContentAuthoritySystem {
				m.liveSysParts++
			}
			if p.Source == "worker_result_data" && p.Authority == wire.ContentAuthorityNone {
				m.histNoneParts++
			}
		}
	}
	for i, msg := range req.Messages {
		if m.standingIdx >= 0 && i <= m.standingIdx {
			m.proseBytes += len(msg.Content)
			continue
		}
		m.blocks = append(m.blocks, fmt.Sprintf("%d:%s/%s/%s=%dB", i, msg.Role, msg.Kind, msg.Authority, len(msg.Content)))
		if len(msg.ContentParts) > 0 {
			for _, p := range msg.ContentParts {
				if p.Authority == wire.ContentAuthoritySystem {
					m.guidanceBytes += len(p.Content)
				} else {
					m.evidenceBytes += len(p.Content)
				}
			}
			continue
		}
		if msg.Authority == wire.ContentAuthoritySystem {
			m.guidanceBytes += len(msg.Content)
		} else {
			m.evidenceBytes += len(msg.Content)
		}
	}
	sysBlocks, wireMsgs := anthropic.ProjectMessagesWith(nil, req.Messages, bps, false, "sess-fitted", "anthropic", "claude-sonnet-4-5")
	wireTools := anthropic.ProjectTools(req.Tools)
	schemaJSON, err := json.Marshal(wireTools)
	testutil.FailErr(t, "marshal wire tools", err)
	fullJSON, err := json.Marshal(map[string]any{"system": sysBlocks, "messages": wireMsgs, "tools": wireTools})
	testutil.FailErr(t, "marshal full wire", err)
	m.schemaBytes = len(schemaJSON)
	m.totalWire = len(fullJSON)
	m.toolNames = make([]string, 0, len(req.Tools))
	for _, tm := range req.Tools {
		m.toolNames = append(m.toolNames, tm.Name)
	}
	m.estTokens = compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(req.Messages)) + len(schemaJSON)/4
	m.availTokens = fittedSessionHardContextTokens - m.estTokens

	t.Logf("SESSION_FITTED branch=%s tool_use=%v tools=%d tool_names=%v prose=%d guidance=%d evidence=%d schema=%d total_wire=%d est_tokens=%d avail_tokens=%d standing_idx=%d history_idx=%d cue_idx=%d board_idx=%d cue=%q live_sys=%d hist_none=%d msgs=%d",
		branch, m.toolUse, len(req.Tools), m.toolNames, m.proseBytes, m.guidanceBytes, m.evidenceBytes, m.schemaBytes, m.totalWire, m.estTokens, m.availTokens, m.standingIdx, m.historyIdx, m.cueIdx, m.boardIdx, m.cueCode, m.liveSysParts, m.histNoneParts, len(req.Messages))
	if branch == "real_compaction" {
		t.Logf("COMPACTION_BLOCKS %s", strings.Join(m.blocks, " | "))
	}
	if branch == "ordinary_no_tools" && (len(req.Tools) != 0 || m.schemaBytes != 2) {
		t.Fatalf("ordinary_no_tools expected 0 tools and 2B schema, got tools=%d schema=%d", len(req.Tools), m.schemaBytes)
	}
	if branch == "forced_closeout" && req.ToolUse != modelcall.ToolUseForbidden {
		t.Fatalf("forced_closeout expected ToolUseForbidden, got %v", req.ToolUse)
	}
	return m
}

func seedArgs(labels ...string) map[string]any {
	rows := make([]any, 0, len(labels))
	for _, l := range labels {
		rows = append(rows, map[string]any{"label": l})
	}
	return map[string]any{"replace": rows}
}

// deliverRealWorkerKick finishes a worker, gives its result to the coordinator
// and returns the result's handle. Until the outcome is marked delivered, no
// turn may end on it.
func deliverRealWorkerKick(t *testing.T, h fittedSessionHarness, jobID, digest string, vars map[string]any) string {
	t.Helper()
	q := worker.NewSQLServices(h.store.DB(), 1).Queue
	_, err := q.Enqueue(t.Context(), wire.WorkerTask{
		ID: jobID, ProjectID: h.sess.ProjectID, ParentSessionID: h.sess.ID, AgentType: "implementer",
		Prompt: "prompt", Brief: "brief", ExecutionTarget: wire.ExecutionTargetLocal, Scope: &wire.TaskScope{Mode: wire.TaskScopeModeRead},
	})
	testutil.FailErr(t, "enqueue "+jobID, err)
	claimed, err := q.ClaimNext(t.Context(), worker.ClaimRequest{ClaimedBy: "test", ExecutionTarget: wire.ExecutionTargetLocal})
	testutil.FailErr(t, "claim "+jobID, err)
	if won, err := q.Complete(t.Context(), claimed, wire.WorkerResult{Status: "complete", Summary: digest}); err != nil || !won {
		t.Fatalf("complete %s: won=%v err=%v", jobID, won, err)
	}
	var resultID string
	testutil.FailErr(t, "read result of "+jobID, h.store.DB().QueryRowContext(t.Context(), `SELECT id FROM worker_results WHERE worker_job_id = ?`, jobID).Scan(&resultID))
	if notice, ok := vars["worker_result"].(map[string]any); ok {
		notice["result_handle"] = resultID
	}
	h.jobs.deliver(t, h.mgr, h.sess.ID, jobID, digest, vars)
	testutil.FailErr(t, "mark outcome delivered "+jobID, q.MarkOutcomeDelivered(t.Context(), jobID))
	return resultID
}

// settledAttempt is the job claim each delivered worker result settles.
const settledAttempt = 1

// settledRounds reports each delivered worker's settled round to its
// coordinator, as the worker roster does, so worker guidance can tie a result
// to the live claim.
type settledRounds struct {
	mu      sync.Mutex
	notices map[string]map[string]any
}

func newSettledRounds(mgr *session.Host) *settledRounds {
	r := &settledRounds{notices: map[string]map[string]any{}}
	mgr.SetWorkerResultNotices(r.notice)
	return r
}

func (r *settledRounds) notice(_ context.Context, jobID string) (map[string]any, int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	notice, ok := r.notices[jobID]
	if !ok {
		return nil, 0, nil
	}
	return maps.Clone(notice), settledAttempt, nil
}

// deliver settles the job's round and delivers its result under that claim.
// Without a worker_result fact the round settles unacknowledged.
func (r *settledRounds) deliver(t *testing.T, mgr *session.Host, sessionID, jobID, digest string, vars map[string]any) {
	t.Helper()
	notice := map[string]any{"worker": "implementer", "leg_status": "complete", "disposition": "none", "acknowledged": false}
	if result, ok := vars["worker_result"].(map[string]any); ok {
		notice = result
	}
	r.mu.Lock()
	r.notices[jobID] = maps.Clone(notice)
	r.mu.Unlock()
	mgr.Coordinator.Guidance.Emit(t.Context(), sessionID, anchor.WorkerTaskFinished, anchor.Envelope{
		Subject:       jobID,
		WorkerDigest:  digest,
		WorkerAttempt: settledAttempt,
		Vars:          vars,
	})
	testutil.FailErr(t, "DeliverPending", mgr.Coordinator.Guidance.DeliverPending(t.Context(), sessionID))
}

func appendResolvedWake(t *testing.T, h fittedSessionHarness) {
	t.Helper()
	err := h.store.Transcript.AppendMessages(t.Context(), h.sess.ID, wire.Message{
		ID: "wake-1", Role: wire.MessageRoleUser, Origin: wire.MessageOriginHost,
		Authority: wire.ContentAuthoritySystem, TrustTier: wire.ContentTrustTierTrusted,
		Kind: wire.MessageKindHostLoopWake, HostSignalID: "loop.wake", Visibility: wire.MessageVisibilityInternal,
		Content: "Wait ended: all_workers_idle (satisfied)",
	})
	testutil.FailErr(t, "append wake", err)
}

func assertProgressLive(t *testing.T, h fittedSessionHarness, req modelcall.CompletionRequest, m fittedMetrics, wantPending int) {
	t.Helper()
	if !slices.Contains(m.toolNames, "update_progress") || !slices.Contains(m.toolNames, "summarize") {
		t.Fatalf("expected update_progress and summarize in offered tools, got %v", m.toolNames)
	}
	sawProgressReceipt := false
	for _, msg := range req.Messages {
		if msg.Role == wire.MessageRoleTool && msg.ToolResult != nil && msg.ToolResult.Tool == "update_progress" {
			sawProgressReceipt = true
			if msg.ToolResult.Outcome == wire.ToolResultOutcomeRejected {
				t.Fatalf("update_progress tool receipt rejected: %q", msg.ToolResult.Content)
			}
		}
	}
	if !sawProgressReceipt {
		t.Fatal("expected at least one update_progress tool receipt in fitted request")
	}
	snap, err := h.prog.Snapshot(t.Context(), h.sess.ID)
	testutil.FailErr(t, "progress.Snapshot", err)
	pending := 0
	for _, row := range snap.Rows {
		if row.State != "done" {
			pending++
		}
	}
	if pending != wantPending {
		t.Fatalf("pending progress items = %d, want %d (rows=%+v)", pending, wantPending, snap.Rows)
	}
	if m.boardIdx < 0 {
		t.Fatalf("expected live host-pack-board in fitted request, got board_idx=%d blocks=%v last=%q", m.boardIdx, m.blocks, req.Messages[len(req.Messages)-1].Content[:min(140, len(req.Messages[len(req.Messages)-1].Content))])
	}
}

func runHostContinuation(t *testing.T, h fittedSessionHarness) modelcall.CompletionRequest {
	t.Helper()
	before := h.llm.reqCount()
	_, err := h.mgr.Submissions.LoopWake(t.Context(), h.sess.ID)
	testutil.FailErr(t, "loop wake", err)
	if after := h.llm.reqCount(); after <= before {
		t.Fatalf("expected host continuation request (before=%d after=%d)", before, after)
	}
	return h.llm.reqAt(before)
}

func runFittedProgressBranches(t *testing.T, defLimits settings.SessionLimits) map[string]fittedMetrics {
	t.Helper()
	ctx := t.Context()
	out := map[string]fittedMetrics{}
	run := func(name string, steps []modelcall.StreamChunk, prompt string, wantPending int, captureIdx int) {
		h := newFittedSessionHarness(t, defLimits, steps, true)
		_, err := h.mgr.Submissions.Prompt(ctx, h.sess.ID, prompt)
		testutil.FailErr(t, "Prompt "+name, err)
		idx := captureIdx
		count := h.llm.reqCount()
		if idx < 0 || idx >= count {
			idx = count - 1
		}
		req := h.llm.reqAt(idx)
		m := inspectFittedRequest(t, name, req)
		assertProgressLive(t, h, req, m, wantPending)
		out[name] = m
	}

	run("zero_pending", []modelcall.StreamChunk{
		{ToolCalls: []wire.ToolCall{{ID: "c1", Name: "update_progress", Args: seedArgs("P1")}}},
		{ToolCalls: []wire.ToolCall{{ID: "c2", Name: "update_progress", Args: map[string]any{"update": []any{map[string]any{"id": "p1", "state": "done"}}}}}},
		{Content: "Settled."},
	}, "Complete single card.", 0, 2)

	run("one_pending", []modelcall.StreamChunk{
		{ToolCalls: []wire.ToolCall{{ID: "c1", Name: "update_progress", Args: seedArgs("P1", "P2")}}},
		{ToolCalls: []wire.ToolCall{{ID: "c2", Name: "update_progress", Args: map[string]any{"update": []any{map[string]any{"id": "p1", "state": "done"}}}}}},
		{Content: "Continuing."},
	}, "Complete two cards.", 1, 2)

	run("many_pending", []modelcall.StreamChunk{
		{ToolCalls: []wire.ToolCall{{ID: "c1", Name: "update_progress", Args: seedArgs("P1", "P2", "P3", "P4")}}},
		{ToolCalls: []wire.ToolCall{{ID: "c2", Name: "update_progress", Args: map[string]any{"update": []any{map[string]any{"id": "p1", "state": "done"}}}}}},
		{Content: "Continuing."},
	}, "Complete four cards.", 3, 2)

	run("plain_acknowledgement", []modelcall.StreamChunk{
		{ToolCalls: []wire.ToolCall{{ID: "c1", Name: "update_progress", Args: seedArgs("P1", "P2")}}},
		{ToolCalls: []wire.ToolCall{{ID: "c2", Name: "summarize", Args: map[string]any{"text": "ack 1"}}}},
		{ToolCalls: []wire.ToolCall{{ID: "c3", Name: "summarize", Args: map[string]any{"text": "ack 2"}}}},
		{ToolCalls: []wire.ToolCall{{ID: "c4", Name: "summarize", Args: map[string]any{"text": "ack 3"}}}},
		{ToolCalls: []wire.ToolCall{{ID: "c5", Name: "summarize", Args: map[string]any{"text": "ack 4"}}}},
		{ToolCalls: []wire.ToolCall{{ID: "c6", Name: "summarize", Args: map[string]any{"text": "ack 5"}}}},
		{ToolCalls: []wire.ToolCall{{ID: "c7", Name: "summarize", Args: map[string]any{"text": "ack 6"}}}},
		{Content: "Acknowledged."},
	}, "Acknowledge without closing p1.", 2, 7)
	return out
}

func runFittedKickBranches(t *testing.T, defLimits settings.SessionLimits) map[string]fittedMetrics {
	t.Helper()
	ctx := t.Context()
	out := map[string]fittedMetrics{}

	// Fresh kick during open (unsettled) work with a pending overlay handle.
	{
		h := newFittedSessionHarness(t, defLimits, []modelcall.StreamChunk{
			{ToolCalls: []wire.ToolCall{{ID: "c1", Name: "update_progress", Args: seedArgs("P1")}}},
			{Content: "Waiting for worker."},
			{Content: "Acting on fresh worker result."},
		}, true)
		_, err := h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Open work and wait for worker.")
		testutil.FailErr(t, "fresh init", err)
		appendResolvedWake(t, h)
		freshResult := deliverRealWorkerKick(t, h, "job-fresh", "Host worker digest: partial findings in src/a.go.", map[string]any{
			"worker_result": map[string]any{
				"worker": "fixer", "leg_status": "partial",
				"disposition": "pending", "changed": []string{"src/a.go"},
			},
		})
		req := runHostContinuation(t, h)
		if findMessageContaining(req, freshResult) == "" || findMessageContaining(req, "src/a.go") == "" {
			t.Fatal("fresh_kick missing the result handle or src/a.go path")
		}
		snap, err := h.prog.Snapshot(ctx, h.sess.ID)
		testutil.FailErr(t, "fresh progress snapshot", err)
		if len(snap.Rows) != 1 || snap.Rows[0].State == "done" {
			t.Fatalf("fresh_kick expected 1 open progress row, got %+v", snap.Rows)
		}
		out["fresh_kick"] = inspectFittedRequest(t, "fresh_kick", req)
	}

	// Late result arriving AFTER the coordinator settled progress (0 pending) and answered.
	{
		h := newFittedSessionHarness(t, defLimits, []modelcall.StreamChunk{
			{ToolCalls: []wire.ToolCall{{ID: "c1", Name: "update_progress", Args: seedArgs("P1")}}},
			{ToolCalls: []wire.ToolCall{{ID: "c2", Name: "update_progress", Args: map[string]any{"update": []any{map[string]any{"id": "p1", "state": "done"}}}}}},
			{Content: "All planned work is settled."},
			{Content: "Accounting for late worker result."},
		}, true)
		_, err := h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Complete work and settle.")
		testutil.FailErr(t, "late init", err)
		snap, err := h.prog.Snapshot(ctx, h.sess.ID)
		testutil.FailErr(t, "late progress snapshot", err)
		if len(snap.Rows) != 1 || snap.Rows[0].State != "done" {
			t.Fatalf("late_result expected settled progress before late arrival, got %+v", snap.Rows)
		}
		lateResult := deliverRealWorkerKick(t, h, "job-late", "Host worker digest: late audit after settlement.", map[string]any{
			"worker_result": map[string]any{
				"worker": "verifier", "leg_status": "complete",
				"disposition": "none", "acknowledged": false,
			},
		})
		req := runHostContinuation(t, h)
		hasSettledAssistant := false
		for _, msg := range req.Messages {
			if msg.Role == wire.MessageRoleAssistant && strings.Contains(msg.Content, "All planned work is settled.") {
				hasSettledAssistant = true
				break
			}
		}
		if !hasSettledAssistant {
			t.Fatal("late_result missing prior settled assistant message")
		}
		if findMessageContaining(req, lateResult) == "" {
			t.Fatal("late_result missing the result handle")
		}
		out["late_result"] = inspectFittedRequest(t, "late_result", req)
	}

	// Historical kick: user intent -> kick -> host turn -> next user prompt.
	{
		h := newFittedSessionHarness(t, defLimits, []modelcall.StreamChunk{
			{Content: "Waiting."},
			{Content: "Acted on job-1."},
			{Content: "Next turn."},
		}, true)
		_, err := h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Delegate work.")
		testutil.FailErr(t, "hist init", err)
		appendResolvedWake(t, h)
		deliverRealWorkerKick(t, h, "job-1", "Host worker digest: first wave.", nil)
		runHostContinuation(t, h)
		_, err = h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Continue after historical kick.")
		testutil.FailErr(t, "hist next", err)
		out["historical_kick"] = inspectFittedRequest(t, "historical_kick", h.llm.lastReq())
	}

	// Mixed historical + live kick: job-1 handled, then job-2 delivered live after assistant turn.
	{
		h := newFittedSessionHarness(t, defLimits, []modelcall.StreamChunk{
			{Content: "Waiting."},
			{Content: "Acted on job-1."},
			{Content: "Acting on job-2."},
		}, true)
		_, err := h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Delegate two waves.")
		testutil.FailErr(t, "mixed init", err)
		appendResolvedWake(t, h)
		deliverRealWorkerKick(t, h, "job-1", "Host worker digest: first wave.", nil)
		runHostContinuation(t, h)
		deliverRealWorkerKick(t, h, "job-2", "Host worker digest: second wave.", nil)
		runHostContinuation(t, h)
		out["mixed_hist_live_kick"] = inspectFittedRequest(t, "mixed_hist_live_kick", h.llm.lastReq())
	}

	out["older_unresolved_overlay"] = runFittedOverlayKickBranch(t, defLimits)
	return out
}

func runFittedOverlayKickBranch(t *testing.T, defLimits settings.SessionLimits) fittedMetrics {
	t.Helper()
	ctx := t.Context()
	// Older result with unhandled write overlay in ledger followed by a newer live result.
	h := newFittedSessionHarness(t, defLimits, []modelcall.StreamChunk{
		{Content: "Waiting."},
		{Content: "Deferred overlay."},
		{Content: "Reviewing overlay and job-2."},
	}, true)
	ovDir := filepath.Join(t.TempDir(), "ov")
	ovTask := wire.WorkerTask{
		ID:              "job-ov",
		ProjectID:       testdbseed.DefaultProjectID,
		ParentSessionID: h.sess.ID,
		AgentType:       "fixer",
		Status:          wire.WorkerStatusComplete,
		Scope:           &wire.TaskScope{Mode: wire.TaskScopeModeWrite},
		WorkerFolders:   wire.WorkerFolders{WorkspaceRoot: ovDir},
		WorkspacePath:   ovDir,
		MergeStatus:     wire.WorkerMergeStatusPending,
		Result: &wire.WorkerResult{
			Status:  "complete",
			Summary: "Patch ready in src/ov.go.",
		},
	}
	job2Task := wire.WorkerTask{
		ID:              "job-2",
		ProjectID:       testdbseed.DefaultProjectID,
		ParentSessionID: h.sess.ID,
		AgentType:       "reviewer",
		Status:          wire.WorkerStatusComplete,
		Result: &wire.WorkerResult{
			Status:  "complete",
			Summary: "Second worker finished.",
		},
	}
	ledger := &fittedCycleLedger{
		tasks:   []wire.WorkerTask{ovTask, job2Task},
		pending: []wire.WorkerTask{ovTask},
	}
	h.mgr.Workers.State.SetWorkers(ledger)
	h.mgr.Coordinator.Guidance.SetWorkers(ledger)
	_, err := h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Coordinate overlay worker.")
	testutil.FailErr(t, "overlay init", err)
	overlayResult := deliverRealWorkerKick(t, h, "job-ov", "Host worker digest: patch ready in overlay.", map[string]any{
		"worker_result": map[string]any{
			"worker": "fixer", "leg_status": "complete",
			"disposition": "pending", "changed": []string{"src/ov.go"},
		},
	})
	runHostContinuation(t, h)
	secondResult := deliverRealWorkerKick(t, h, "job-2", "Host worker digest: second worker finished.", map[string]any{
		"worker_result": map[string]any{
			"worker": "reviewer", "leg_status": "complete",
			"disposition": "none", "acknowledged": false,
		},
	})
	req := runHostContinuation(t, h)
	ws := h.mgr.Workers.State.ForSession(ctx, h.sess)
	if !slices.Contains(ws.PendingOverlayIDs, "job-ov") {
		t.Fatalf("older_unresolved_overlay expected job-ov still outstanding in worker state, got %v", ws.PendingOverlayIDs)
	}
	if findMessageContaining(req, secondResult) == "" {
		t.Fatal("older_unresolved_overlay missing the live result handle")
	}
	m := inspectFittedRequest(t, "older_unresolved_overlay", req)
	if !slices.Contains(m.toolNames, "promote_overlay") {
		t.Fatalf("older_unresolved_overlay expected promote_overlay permitted in offered tools, got %v", m.toolNames)
	}
	m.retainedOvHandle = findMessageContaining(req, overlayResult) != "" && findMessageContaining(req, "src/ov.go") != ""
	return m
}

func runFittedVerificationBranches(t *testing.T, defLimits settings.SessionLimits) map[string]fittedMetrics {
	t.Helper()
	ctx := t.Context()
	out := map[string]fittedMetrics{}

	base := time.Date(2026, 12, 12, 20, 48, 0, 0, time.UTC)
	at := func(sec int) time.Time { return base.Add(time.Duration(sec) * time.Second) }

	runCheck := func(name, passCall string, passStarted, passSettled time.Time) modelcall.CompletionRequest {
		h := newFittedSessionHarness(t, defLimits, []modelcall.StreamChunk{
			{Content: "Checked verification state."},
		}, true)
		err := h.store.Transcript.AppendMessages(ctx, h.sess.ID,
			wire.Message{ID: "u-chk", Role: wire.MessageRoleUser, Content: "Verify after edit."},
			wire.Message{
				ID: "a-chk", Role: wire.MessageRoleAssistant,
				ToolCalls: []wire.ToolCall{
					{ID: "failing", Name: "verify", Args: map[string]any{"command": "project-check", "cwd": "."}},
					{ID: "edit-1", Name: "write", Args: map[string]any{"path": "a.go"}},
					{ID: passCall, Name: "verify", Args: map[string]any{"command": "project-check", "cwd": "."}},
				},
			},
			fittedExecutionReceipt("a-chk", "failing", "verify", "d-fail", wire.SourceVerdictFailed, "boot:1", "root",
				map[string]any{"command": "project-check", "cwd": "."}, at(1), at(2)),
			fittedExecutionReceipt("a-chk", "edit-1", "write", "d-edit", "", "boot:2", "root",
				map[string]any{"path": "a.go"}, at(3), at(6)),
			fittedExecutionReceipt("a-chk", passCall, "verify", "d-pass", wire.SourceVerdictPassed, "boot:2", "root",
				map[string]any{"command": "project-check", "cwd": "."}, passStarted, passSettled),
		)
		testutil.FailErr(t, "append check receipts "+name, err)
		req := runHostContinuation(t, h)
		out[name] = inspectFittedRequest(t, name, req)
		return req
	}

	execStateParts := func(req modelcall.CompletionRequest) []wire.MessageContentPart {
		var parts []wire.MessageContentPart
		for _, msg := range req.Messages {
			for _, p := range msg.ContentParts {
				if p.Source == "execution_state" {
					parts = append(parts, p)
				}
			}
		}
		return parts
	}
	formatExecStateParts := func(parts []wire.MessageContentPart) string {
		lines := make([]string, len(parts))
		for i, p := range parts {
			lines[i] = fmt.Sprintf("[%d authority=%s content=%q]", i, p.Authority, p.Content)
		}
		return strings.Join(lines, "; ")
	}

	curReq := runCheck("current_check", "pass-cur", at(7), at(8))
	if parts := execStateParts(curReq); len(parts) != 0 {
		t.Fatalf("current_check should emit 0 execution_state reminder parts after settled edit and pass, got %d: %s", len(parts), formatExecStateParts(parts))
	}
	hasPassCur := false
	for _, msg := range curReq.Messages {
		if msg.ToolResult != nil && msg.ToolResult.Invocation != nil &&
			msg.ToolResult.ToolCallID == "pass-cur" &&
			msg.ToolResult.Invocation.SourceVerdict == wire.SourceVerdictPassed &&
			msg.ToolResult.Invocation.SourceRevision == "boot:2" {
			hasPassCur = true
		}
	}
	if !hasPassCur {
		t.Fatal("current_check missing retained typed boot:2 passing receipt in history")
	}

	staleReq := runCheck("stale_check", "pass-stale", at(4), at(7))
	staleParts := execStateParts(staleReq)
	if len(staleParts) < 2 {
		t.Fatalf("stale_check expected typed execution_state parts (system + none), got %d: %s", len(staleParts), formatExecStateParts(staleParts))
	}
	staleObs := ""
	for _, p := range staleParts {
		if p.Authority == wire.ContentAuthorityNone {
			staleObs += p.Content
		}
	}
	if !strings.Contains(staleObs, "failing") || !strings.Contains(staleObs, "boot:1") {
		t.Fatalf("stale_check execution_state data part missing unresolved call failing / boot:1: %q", staleObs)
	}
	return out
}

func runFittedLifecycleBranches(t *testing.T, defLimits settings.SessionLimits) map[string]fittedMetrics {
	t.Helper()
	ctx := t.Context()
	out := map[string]fittedMetrics{}

	// Ordinary no-tools vs forced closeout.
	{
		h := newFittedSessionHarness(t, defLimits, []modelcall.StreamChunk{{Content: "Summary."}}, false)
		_, err := h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Summarize state.")
		testutil.FailErr(t, "ordinary_no_tools", err)
		out["ordinary_no_tools"] = inspectFittedRequest(t, "ordinary_no_tools", h.llm.lastReq())
	}
	{
		forcedLimits := defLimits
		forcedLimits.MaxIterations = 2
		h := newFittedSessionHarness(t, forcedLimits, []modelcall.StreamChunk{
			{ToolCalls: []wire.ToolCall{{ID: "c1", Name: "update_progress", Args: seedArgs("P1", "P2", "P3")}}},
			{ToolCalls: []wire.ToolCall{{ID: "c2", Name: "update_progress", Args: map[string]any{"update": []any{map[string]any{"id": "p1", "state": "done"}}}}}},
			{Content: "Forced closeout."},
		}, true)
		_, err := h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Run until forced closeout.")
		testutil.FailErr(t, "forced_closeout", err)
		out["forced_closeout"] = inspectFittedRequest(t, "forced_closeout", h.llm.lastReq())
	}

	// Real ForceCompact + History.Load + FitRequest.
	{
		h := newFittedSessionHarness(t, defLimits, []modelcall.StreamChunk{
			{Content: strings.Repeat("Detailed exploration log line.\n", 200)},
			{Content: "After compaction."},
		}, true)
		_, err := h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Initial exploration.")
		testutil.FailErr(t, "pre-compact prompt", err)
		appendResolvedWake(t, h)
		deliverRealWorkerKick(t, h, "job-1", "Host worker digest: long exploration findings.", nil)
		_, err = h.mgr.Runner.History.ForceCompact(ctx, h.sess.ID)
		testutil.FailErr(t, "ForceCompact", err)
		_, err = h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Continue after compaction.")
		testutil.FailErr(t, "post-compact prompt", err)
		out["real_compaction"] = inspectFittedRequest(t, "real_compaction", h.llm.lastReq())
	}

	// Reconstructed retry (unoffered tool call -> TOOL_NOT_OFFERED -> retry turn).
	{
		h := newFittedSessionHarness(t, defLimits, []modelcall.StreamChunk{
			{ToolCalls: []wire.ToolCall{{ID: "c-bad", Name: "unoffered_tool_probe", Args: map[string]any{}}}},
			{Content: "Recovered after rejection."},
		}, true)
		_, err := h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Attempt unavailable tool then recover.")
		testutil.FailErr(t, "reconstructed_retry", err)
		out["reconstructed_retry"] = inspectFittedRequest(t, "reconstructed_retry", h.llm.lastReq())
	}

	// Tool+text note.
	{
		h := newFittedSessionHarness(t, defLimits, []modelcall.StreamChunk{
			{Content: "Progress note beside tool call.", ToolCalls: []wire.ToolCall{{ID: "c1", Name: "summarize", Args: map[string]any{"text": "note"}}}},
			{Content: "Done."},
		}, true)
		_, err := h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Run tool with status note.")
		testutil.FailErr(t, "tool_and_text_note", err)
		out["tool_and_text_note"] = inspectFittedRequest(t, "tool_and_text_note", h.llm.lastReq())
	}
	return out
}

// TestSessionFittedProviderCapture exercises the real production session
// pipeline (AssemblyEngine + promptsource.Model.Build + History.FitRequest +
// ForceCompact + DeliverPending + real bundled tool schemas + Anthropic wire
// serialization) with zero hand-assigned cache markers or mock FitRequest.
func TestSessionFittedProviderCapture(t *testing.T) {
	defLimits := settings.DefaultSessionLimits()
	prog := runFittedProgressBranches(t, defLimits)
	if prog["one_pending"].cueIdx < 0 || prog["many_pending"].cueIdx < 0 {
		t.Fatalf("expected live completion cues on one_pending (%d) and many_pending (%d)",
			prog["one_pending"].cueIdx, prog["many_pending"].cueIdx)
	}
	if prog["zero_pending"].cueIdx >= 0 || prog["plain_acknowledgement"].cueIdx >= 0 {
		t.Fatalf("expected no completion cue on zero_pending (%d) or plain_acknowledgement (%d)",
			prog["zero_pending"].cueIdx, prog["plain_acknowledgement"].cueIdx)
	}
	_ = runFittedKickBranches(t, defLimits)
	_ = runFittedVerificationBranches(t, defLimits)
	_ = runFittedLifecycleBranches(t, defLimits)
}

// TestSessionHeadInvariants asserts the head-specific session-level
// invariants: completion cue before board, live kick system instruction part,
// and historical kick demotion to none-authority evidence.
func TestSessionHeadInvariants(t *testing.T) {
	defLimits := settings.DefaultSessionLimits()
	prog := runFittedProgressBranches(t, defLimits)
	for _, name := range []string{"one_pending", "many_pending"} {
		m := prog[name]
		if m.cueIdx < 0 || m.boardIdx < 0 || m.cueIdx >= m.boardIdx {
			t.Fatalf("%s: expected cue_idx < board_idx, got cue_idx=%d board_idx=%d", name, m.cueIdx, m.boardIdx)
		}
	}
	kicks := runFittedKickBranches(t, defLimits)
	if kicks["fresh_kick"].liveSysParts == 0 || kicks["fresh_kick"].histNoneParts == 0 {
		t.Fatalf("fresh_kick expected live system instruction + worker evidence parts, got live_sys=%d hist_none=%d",
			kicks["fresh_kick"].liveSysParts, kicks["fresh_kick"].histNoneParts)
	}
	if kicks["historical_kick"].liveSysParts != 0 || kicks["historical_kick"].histNoneParts == 0 {
		t.Fatalf("historical_kick expected 0 live system instruction parts and >=1 evidence part, got live_sys=%d hist_none=%d",
			kicks["historical_kick"].liveSysParts, kicks["historical_kick"].histNoneParts)
	}
	if kicks["mixed_hist_live_kick"].liveSysParts != 1 || kicks["mixed_hist_live_kick"].histNoneParts < 2 {
		t.Fatalf("mixed_hist_live_kick expected 1 live instruction + >=2 evidence parts, got live_sys=%d hist_none=%d",
			kicks["mixed_hist_live_kick"].liveSysParts, kicks["mixed_hist_live_kick"].histNoneParts)
	}
	if !kicks["older_unresolved_overlay"].retainedOvHandle {
		t.Fatal("older_unresolved_overlay expected retained prior overlay handle and src/ov.go on head")
	}
}

// TestLateResultSurvivesBackgroundChunkCompaction forces background chunk
// compaction between late kick delivery and host execution, verifying the live
// instruction and handle survive first decision and expire after reply.
func TestLateResultSurvivesBackgroundChunkCompaction(t *testing.T) {
	ctx := t.Context()
	h := newFittedSessionHarness(t, settings.DefaultSessionLimits(), []modelcall.StreamChunk{
		{ToolCalls: []wire.ToolCall{{ID: "c1", Name: "update_progress", Args: seedArgs("P1")}}},
		{ToolCalls: []wire.ToolCall{{ID: "c2", Name: "update_progress", Args: map[string]any{"update": []any{map[string]any{"id": "p1", "state": "done"}}}}}},
		{Content: "All planned work is settled."},
		{Content: "Accounting for late worker result."},
	}, true)
	_, err := h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Complete work and settle.")
	testutil.FailErr(t, "late init", err)

	lateResult := deliverRealWorkerKick(t, h, "job-late", "Host worker digest: late audit after settlement.", map[string]any{
		"worker_result": map[string]any{"worker": "verifier", "leg_status": "complete", "disposition": "none", "acknowledged": false},
	})
	testutil.FailErr(t, "ScheduleChunks", h.mgr.Runner.History.ScheduleChunks(ctx, h.sess))
	testutil.FailErr(t, "wait for compaction", h.mgr.Runner.History.Runner.WaitContext(t.Context()))

	req := runHostContinuation(t, h)
	var kickRowID string
	var hasLiveInst bool
	for _, msg := range req.Messages {
		if msg.Kind != wire.MessageKindHostKick {
			continue
		}
		for _, p := range msg.ContentParts {
			if p.Source == wire.ContentSourceKickInstruction && p.Authority == wire.ContentAuthoritySystem {
				hasLiveInst = true
			}
			if p.Source == wire.ContentSourceWorkerResultData && p.Authority == wire.ContentAuthorityNone && strings.Contains(p.Content, lateResult) {
				kickRowID = msg.ID
			}
		}
	}
	if !hasLiveInst || kickRowID == "" {
		t.Fatalf("background chunk compaction stripped live kick instruction (hasLiveInst=%v) or the late result data (kickRowID=%q) before first decision", hasLiveInst, kickRowID)
	}
	var savedWorkerJobID string
	testutil.FailErr(t, "query kick worker_job_id", h.store.DB().QueryRowContext(ctx, `SELECT COALESCE(worker_job_id, '') FROM messages WHERE id = ?`, kickRowID).Scan(&savedWorkerJobID))
	if savedWorkerJobID != "job-late" {
		t.Fatalf("saved kick message %s worker_job_id = %q, want %q", kickRowID, savedWorkerJobID, "job-late")
	}

	// Join post-reply background compaction before the follow-up turn.
	testutil.FailErr(t, "post-reply ScheduleChunks", h.mgr.Runner.History.ScheduleChunks(ctx, h.sess))
	testutil.FailErr(t, "wait for compaction", h.mgr.Runner.History.Runner.WaitContext(t.Context()))

	beforeFollowup := h.llm.reqCount()
	_, err = h.mgr.Submissions.Prompt(ctx, h.sess.ID, "Follow up after late result.")
	testutil.FailErr(t, "post-decision follow-up", err)
	if h.llm.reqCount() <= beforeFollowup {
		t.Fatalf("expected follow-up request (before=%d after=%d)", beforeFollowup, h.llm.reqCount())
	}
	postReq := h.llm.reqAt(beforeFollowup)
	if post := inspectFittedRequest(t, "late_result_post_decision", postReq); post.liveSysParts != 0 {
		t.Fatalf("post-decision follow-up must expire live kick instructions, got live_sys=%d", post.liveSysParts)
	}
	var postKick *wire.Message
	for i := range postReq.Messages {
		if postReq.Messages[i].ID == kickRowID {
			postKick = &postReq.Messages[i]
			break
		}
	}
	if postKick == nil || postKick.Authority != wire.ContentAuthorityNone {
		t.Fatalf("post-decision kick row missing or elevated: %+v", postKick)
	}
	var foundDataPart bool
	for _, p := range postKick.ContentParts {
		if p.Source == wire.ContentSourceKickInstruction || p.Authority != wire.ContentAuthorityNone {
			t.Fatalf("post-decision kick row retained instruction or authority: %+v", p)
		}
		foundDataPart = foundDataPart || (p.Source == wire.ContentSourceWorkerResultData && strings.Contains(p.Content, lateResult))
	}
	// Intentional post-decision chunk compaction may shrink the aged row; if uncompacted, data stays intact.
	if postKick.CompactedChunk == nil && !foundDataPart {
		t.Fatalf("uncompacted post-decision kick row lost the late result data part: %+v", postKick.ContentParts)
	}
}
