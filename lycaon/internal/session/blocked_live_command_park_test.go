package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/enginepaths"
	hostexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostcmd"
	howlworkspace "github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	"github.com/lycaon/lycaon/internal/session/promptsource"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestParkBlockedLiveCommandsArmsExactProcessSubscription(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sleep fixture is unix-oriented")
	}
	ctx := context.Background()
	reg := bgprocess.NewRegistry(bgprocess.Config{}, bgprocess.Hooks{})
	t.Cleanup(func() {
		testutil.FailErr(t, "dispose process", reg.Lifecycle.DisposeSession(ctx, "session-1", bgprocess.TerminationChatDeleted))
	})
	mgr := NewHost(storetest.New(t, testdbseed.DefaultProjectID), Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	mgr.SetBackgroundRegistry(reg)
	handle, err := reg.StartPipeline(ctx, bgprocess.PipelineSpec{
		SessionID:  "session-1",
		ProjectID:  "project-1",
		Mode:       bgprocess.JobModeBackground,
		OriginTool: "command",
		Timeout:    5 * time.Second,
		Runner:     hostcmd.NewRunner(),
		Request: hostcmd.Request{
			Launch:     hostexec.HostLaunch("blocked live command park test"),
			ProjectDir: t.TempDir(),
			Stages:     []hostexec.Stage{{Name: "sleep", Args: []string{"2"}}},
		},
	})
	testutil.FailErr(t, "start process", err)

	if !(&promptsource.Control{Processes: mgr.Processes, Runtime: mgr.Coordinator.Runtime}).ParkBlockedLiveCommands(ctx, "session-1") {
		t.Fatal("running visible command was not parked")
	}
	loop := mgr.Coordinator.Runtime.CoordinatorLoop()
	if !loop.Waits.IsSleeping("session-1") {
		t.Fatal("coordinator loop is not sleeping")
	}
	triggers := loop.Waits.Triggers("session-1")
	if len(triggers) != 2 || triggers[0] != loopwake.WaitTriggerTimer || triggers[1] != loopwake.WaitTriggerProcessDone {
		t.Fatalf("wait triggers = %v want [timer process_done]", triggers)
	}
	handles := loop.Waits.ActiveProcessHandles("session-1")
	if len(handles) != 1 || handles[0] != handle {
		t.Fatalf("wait handles = %v want [%s]", handles, handle)
	}
}

func TestParkBlockedLiveCommandsDoesNothingWithoutVisibleJob(t *testing.T) {
	mgr := NewHost(storetest.New(t, testdbseed.DefaultProjectID), Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	mgr.SetBackgroundRegistry(bgprocess.NewRegistry(bgprocess.Config{}, bgprocess.Hooks{}))
	if (&promptsource.Control{Processes: mgr.Processes, Runtime: mgr.Coordinator.Runtime}).ParkBlockedLiveCommands(context.Background(), "session-1") {
		t.Fatal("empty process registry must not arm a wait")
	}
}

func TestBranchWorkspaceRejectsMissingMeta(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "project")
	testutil.FailErr(t, "mkdir project", os.MkdirAll(dir, 0o755))
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dir, "only.txt"), []byte("x"), 0o644))
	roots := []projectroot.RootRef{{ID: "p", Label: "root", Path: dir, IsPrimary: true}}
	mgr := workspace.NewManager(filepath.Join(base, "branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	binding, _, err := mgr.CreateWorkerBranch(context.Background(), roots, "p", "job-meta")
	testutil.FailErr(t, "CreateWorkerBranch", err)
	branch, err := newBranchWorkspace(binding.Root)
	testutil.FailErr(t, "open intact branch", err)
	testutil.FailErr(t, "validate intact branch", branch.ValidateMeta(t.Context()))
	testutil.FailErr(t, "remove meta", os.RemoveAll(enginepaths.MetaDirForBranchRoot(binding.Root)))

	state, err := workspace.BranchWorkspaceState(binding.Root)
	testutil.FailErr(t, "inspect surviving tree", err)
	if state.Availability != workspace.BranchUnknown || !state.NeedsRecovery() {
		t.Fatalf("surviving tree without metadata = %+v, want unknown pending recovery", state)
	}
	if err := branch.ValidateMeta(t.Context()); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("surviving tree validation = %v, want refusal without reporting absence", err)
	}

	missing := filepath.Join(base, "absent")
	absent, err := newBranchWorkspace(missing)
	testutil.FailErr(t, "open absent branch", err)
	state, err = workspace.BranchWorkspaceState(missing)
	testutil.FailErr(t, "inspect absent branch", err)
	if err := absent.ValidateMeta(t.Context()); state.Availability != workspace.BranchAbsent || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing tree and metadata = (%+v, %v), want absence", state, err)
	}
}

func TestBranchWorkspaceRejectsInvalidMultiRootPath(t *testing.T) {
	base := t.TempDir()
	primary := filepath.Join(base, "primary")
	secondary := filepath.Join(base, "secondary")
	testutil.FailErr(t, "mkdir primary", os.MkdirAll(primary, 0o755))
	testutil.FailErr(t, "mkdir secondary", os.MkdirAll(secondary, 0o755))
	roots := []projectroot.RootRef{
		{ID: "primary", Label: "app", Path: primary, IsPrimary: true},
		{ID: "secondary", Label: "docs", Path: secondary},
	}
	mgr := workspace.NewManager(filepath.Join(base, "branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	binding, _, err := mgr.CreateWorkerBranch(context.Background(), roots, "primary", "job-roots")
	testutil.FailErr(t, "create branch", err)
	branch, err := newBranchWorkspace(binding.Root)
	testutil.FailErr(t, "new branch workspace", err)

	if err := branch.EnsureParents(context.Background(), "../outside/file.txt"); err == nil {
		t.Fatal("EnsureParents accepted parent traversal")
	}
	if err := branch.EnsureParents(context.Background(), "unknown/file.txt"); err == nil {
		t.Fatal("EnsureParents accepted an unknown root")
	}
}

func TestEnsureWorkerBranchRestoresPrimaryReadDeniesFromMetadata(t *testing.T) {
	base := t.TempDir()
	primary := filepath.Join(base, "primary")
	testutil.FailErr(t, "mkdir primary", os.MkdirAll(primary, 0o755))
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(primary, "module.py"), []byte("value = 1\n"), 0o644))
	roots := []projectroot.RootRef{{ID: "primary", Label: "app", Path: primary, IsPrimary: true}}
	workspaceManager := workspace.NewManager(filepath.Join(base, "branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	binding, _, err := workspaceManager.CreateWorkerBranch(
		context.Background(), roots, "primary", "job-read-deny",
	)
	testutil.FailErr(t, "create branch", err)
	branch, err := newBranchWorkspace(binding.Root)
	testutil.FailErr(t, "new branch workspace", err)

	tctx, err := preparedWorkerService(t, workspaceManager).EnsureBranch(context.Background(), tools.ToolContext{Source: tools.InvocationSource{WorkerBranchRoot: binding.Root, BranchWorkspace: branch}})
	testutil.FailErr(t, "ensure existing branch", err)
	if len(tctx.Source.WorkerSourceRoots) != 1 || tctx.Source.WorkerSourceRoots[0] != primary {
		t.Fatalf("worker source roots = %v want [%s]", tctx.Source.WorkerSourceRoots, primary)
	}
}

// unboundWorkerTasks answers the reads a fake has nothing for: no project
// worker, no database assignment, no pending outcome or overlay, no change.
type unboundWorkerTasks struct{}

func (unboundWorkerTasks) List(context.Context, string, ...api.WorkerStatus) ([]api.WorkerTask, error) {
	return nil, nil
}

func (unboundWorkerTasks) DatabaseAssignment(context.Context, string, string, string) (string, int64, error) {
	return "", 0, howlworkspace.ErrUnavailable
}

func (unboundWorkerTasks) ListPendingOutcomesForParent(context.Context, string, string) ([]api.WorkerTask, error) {
	return nil, nil
}

func (unboundWorkerTasks) ListPendingOverlaysForParent(context.Context, string, string) ([]api.WorkerTask, error) {
	return nil, nil
}

func (unboundWorkerTasks) ParentGeneration(context.Context, string) (int64, error) { return 0, nil }

// jobLister serves fixed worker jobs for one parent session.
type jobLister struct {
	unboundWorkerTasks
	tasks []api.WorkerTask
}

func (j jobLister) ListBySession(_ context.Context, _, sessionID string, _ ...api.WorkerStatus) ([]api.WorkerTask, error) {
	var out []api.WorkerTask
	for _, task := range j.tasks {
		if task.ParentSessionID == sessionID {
			out = append(out, task)
		}
	}
	return out, nil
}
func (j jobLister) ListPendingOverlaysForParent(ctx context.Context, projectID, parentSessionID string) ([]api.WorkerTask, error) {
	return j.ListBySession(ctx, projectID, parentSessionID, api.WorkerStatusComplete)
}

func (q jobLister) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, found := q.Get(id)
	return task, found, nil
}

func (j jobLister) Get(id string) (*api.WorkerTask, bool) {
	for _, task := range j.tasks {
		if task.ID == id {
			return &task, true
		}
	}
	return nil, false
}

func TestCloseoutEvidenceListsDispatchedLegsSinceTheIntent(t *testing.T) {
	st := storetest.New(t, "project-1")
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	parent, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, "project-1")
	testutil.FailErr(t, "create parent", err)
	intent := time.Unix(1_000, 0).UTC()
	mgr.SetWorkerQueue(jobLister{tasks: []api.WorkerTask{
		{ID: "old", ParentSessionID: parent.ID, ChildSessionID: "child-old", CreatedAt: intent.Add(-time.Minute)},
		{ID: "leg", ParentSessionID: parent.ID, ChildSessionID: "child-leg", LegID: "execute/leg-1", CreatedAt: intent.Add(time.Minute)},
		{ID: "plain", ParentSessionID: parent.ID, ChildSessionID: "child-plain", CreatedAt: intent.Add(2 * time.Minute)},
		{ID: "pending", ParentSessionID: parent.ID, CreatedAt: intent.Add(3 * time.Minute)},
		{ID: "other", ParentSessionID: "someone-else", ChildSessionID: "child-other", CreatedAt: intent.Add(time.Minute)},
	}}, nil, nil)

	legs, err := mgr.Verification.Evidence.WorkerLegs(t.Context(), parent.ID, intent)
	testutil.FailErr(t, "worker legs", err)
	if len(legs) != 2 || legs[0].ChildSessionID != "child-leg" || legs[0].Namespace() != "execute/leg-1" ||
		legs[1].ChildSessionID != "child-plain" || legs[1].Namespace() != "child-plain" {
		t.Fatalf("legs = %+v, want the two legs dispatched since the intent", legs)
	}
	all, err := mgr.Verification.Evidence.WorkerLegs(t.Context(), parent.ID, time.Time{})
	testutil.FailErr(t, "every leg", err)
	if len(all) != 3 {
		t.Fatalf("legs without an intent = %+v, want every started leg", all)
	}
}

type evidenceWorkflowView struct {
	recordingWorkflowView
	run *api.WorkflowRun
}

func (v *evidenceWorkflowView) ActiveBySession(context.Context, string) (*api.WorkflowRun, error) {
	return v.run, nil
}

func TestWorkflowEvidenceSurvivesLaterUserMessagesAndCompaction(t *testing.T) {
	mgr, st := newTestManager(t)
	parent, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	child, err := st.Sessions.CreateChild(t.Context(), parent, api.SpawnChildRequest{AgentType: "skeptic", Prompt: "Review"})
	testutil.FailErr(t, "create reviewer", err)
	run := &api.WorkflowRun{ID: "review-run", CurrentPhase: "challenge"}
	mgr.SetWorkflowDomains(workflowDomainFixture(&evidenceWorkflowView{run: run}))
	before := time.Unix(100, 0)
	tasks := []api.WorkerTask{
		{ID: "original", ParentSessionID: parent.ID, ChildSessionID: child.ID, AgentType: "skeptic", Status: api.WorkerStatusComplete, Result: &api.WorkerResult{CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"}}, WorkflowRunID: run.ID, WorkflowPhase: run.CurrentPhase, CreatedAt: before},
		{ID: "unrelated", ParentSessionID: parent.ID, ChildSessionID: "other", AgentType: "skeptic", Status: api.WorkerStatusComplete, Result: &api.WorkerResult{CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"}}, WorkflowRunID: "another-run", CreatedAt: before.Add(time.Hour)},
	}
	mgr.SetWorkerQueue(jobLister{tasks: tasks}, nil, nil)
	legs, err := mgr.Verification.Evidence.WorkerLegs(t.Context(), parent.ID, before.Add(time.Minute))
	testutil.FailErr(t, "read run evidence", err)
	if len(legs) != 1 || legs[0].ChildSessionID != child.ID {
		t.Fatalf("run evidence = %+v", legs)
	}
	tasks = append(tasks, api.WorkerTask{ID: "previous-phase", ParentSessionID: parent.ID, ChildSessionID: "earlier-phase-child", AgentType: "skeptic", Status: api.WorkerStatusComplete, Result: &api.WorkerResult{CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"}}, WorkflowRunID: run.ID, WorkflowPhase: "claims", CreatedAt: before})
	mgr.SetWorkerQueue(jobLister{tasks: tasks}, nil, nil)
	reviewers, err := mgr.Coordinator.Closeout.ReviewerEvidence(t.Context(), parent.ID, []api.Message{{Role: api.MessageRoleUser, CreatedAt: before.Add(time.Minute)}}, []string{"skeptic"})
	testutil.FailErr(t, "read reviewers without summaries", err)
	if len(reviewers) != 1 || len(reviewers[0].LegIDs) != 1 || reviewers[0].LegIDs[0] != child.ID {
		t.Fatalf("reviewer membership = %+v", reviewers)
	}
}

type failedCompactionSummarizer struct{}

func (failedCompactionSummarizer) Summarize(context.Context, string, string, int) (string, error) {
	return "", errors.New("local summarizer unavailable")
}

type recoveryCaptureClient struct {
	modelcall.LLMClient
	requests []modelcall.CompletionRequest
}

func (c *recoveryCaptureClient) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	c.requests = append(c.requests, req)
	return c.LLMClient.Stream(ctx, req)
}

func assertFailedRecoveryBaseline(t *testing.T, sessionStore *store.Repositories, sessID string) (*store.CompactionView, map[string]int64, []api.Message) {
	t.Helper()
	got, err := sessionStore.Sessions.Get(t.Context(), sessID)
	testutil.FailErr(t, "get session after failure", err)
	if got.CompactionGeneration == 0 {
		t.Fatalf("failed synthesis lost its independent baseline: generation %d", got.CompactionGeneration)
	}
	failedView, ok, viewErr := sessionStore.Compaction.GetCompactionView(t.Context(), sessID)
	if viewErr != nil || !ok || failedView == nil || failedView.Continuation == nil {
		t.Fatalf("failed synthesis did not retain a view: ok=%v err=%v", ok, viewErr)
	}
	if failedView.Continuation.Reason != "references_only" || failedView.Continuation.ThroughOrd == 0 || failedView.Continuation.SummaryThroughOrd != 0 || failedView.CoveredThroughOrd <= failedView.Continuation.ThroughOrd {
		t.Fatalf("failed synthesis view = reason:%q through:%d summary_through:%d covered:%d, want references_only with through>0, summary_through==0, covered>through",
			failedView.Continuation.Reason, failedView.Continuation.ThroughOrd, failedView.Continuation.SummaryThroughOrd, failedView.CoveredThroughOrd)
	}
	canonicalAfterFailure, err := sessionStore.Transcript.GetMessages(t.Context(), sessID)
	testutil.FailErr(t, "list canonical history after failure", err)
	ordByID := make(map[string]int64, len(canonicalAfterFailure))
	for _, msg := range canonicalAfterFailure {
		ordByID[msg.ID] = msg.Ord
	}
	var retainedTail []api.Message
	checkpointCount := 0
	summaryCount := 0
	for _, msg := range failedView.Messages {
		if msg.CompactionCheckpoint {
			checkpointCount++
			continue
		}
		if messageview.IsCompactionSummary(msg.ContentParts) {
			summaryCount++
			continue
		}
		ord, exists := ordByID[msg.ID]
		if !exists || ord <= failedView.Continuation.ThroughOrd || ord > failedView.CoveredThroughOrd {
			t.Fatalf("failed synthesis retained row %q canonical_ord=%d (exists=%v checkpoint=%v) outside (%d, %d]", msg.ID, ord, exists, msg.CompactionCheckpoint, failedView.Continuation.ThroughOrd, failedView.CoveredThroughOrd)
		}
		retainedTail = append(retainedTail, msg)
	}
	if checkpointCount != 1 || summaryCount != 1 {
		t.Fatalf("failed synthesis synthetic rows = checkpoints:%d summaries:%d, want 1 checkpoint and 1 summary", checkpointCount, summaryCount)
	}
	if len(retainedTail) == 0 {
		t.Fatalf("failed synthesis view has no retained tail rows between through_ord=%d and covered_through_ord=%d", failedView.Continuation.ThroughOrd, failedView.CoveredThroughOrd)
	}
	lastRetained := retainedTail[len(retainedTail)-1]
	if lastOrd := ordByID[lastRetained.ID]; lastOrd != failedView.CoveredThroughOrd || (failedView.CoveredThroughID != "" && lastRetained.ID != failedView.CoveredThroughID) {
		t.Fatalf("failed synthesis last retained row = id:%q canonical_ord:%d, want id:%q covered_through_ord:%d", lastRetained.ID, lastOrd, failedView.CoveredThroughID, failedView.CoveredThroughOrd)
	}
	return failedView, ordByID, retainedTail
}

func assertImmediateRecoveryDeliveryAndBudget(
	t *testing.T,
	cfg compaction.CompactionConfig,
	retryReq modelcall.CompletionRequest,
	failedView *store.CompactionView,
	ordByID map[string]int64,
	retainedTail []api.Message,
) {
	t.Helper()
	summaryIdx := -1
	var summaryMsg api.Message
	for i, msg := range retryReq.Messages {
		if messageview.IsCompactionSummary(msg.ContentParts) {
			summaryIdx = i
			summaryMsg = msg
			break
		}
	}
	if summaryIdx < 0 {
		t.Fatalf("immediate retry request did not carry a compaction continuation message")
	}
	if strings.TrimSpace(summaryMsg.Content) == "" {
		t.Fatalf("immediate retry continuation message had empty content")
	}
	for i, msg := range retryReq.Messages {
		if msg.ID == "" || msg.CompactionCheckpoint || messageview.IsCompactionSummary(msg.ContentParts) {
			continue
		}
		if ord, exists := ordByID[msg.ID]; exists && ord <= failedView.Continuation.ThroughOrd {
			t.Fatalf("immediate retry request leaked compacted row %q canonical_ord=%d <= through_ord=%d (summary_idx=%d msg_idx=%d)",
				msg.ID, ord, failedView.Continuation.ThroughOrd, summaryIdx, i)
		}
	}
	searchFrom := summaryIdx + 1
	for _, wantTail := range retainedTail {
		foundIdx := -1
		for i := searchFrom; i < len(retryReq.Messages); i++ {
			gotMsg := retryReq.Messages[i]
			if gotMsg.ID == wantTail.ID && gotMsg.Role == wantTail.Role && gotMsg.Content == wantTail.Content {
				foundIdx = i
				break
			}
		}
		if foundIdx < 0 {
			t.Fatalf("immediate retry request missing retained tail row id=%q canonical_ord=%d (covered_through_ord=%d)", wantTail.ID, ordByID[wantTail.ID], failedView.CoveredThroughOrd)
		}
		searchFrom = foundIdx + 1
	}
	assembledInput := modelcall.EstimateRequestInput(retryReq)
	headroom := min(1024, max(0, cfg.ModelContextWindow/8))
	initialReserve := max(128, min(4096, cfg.ModelContextWindow/8))
	effectiveCeiling := min(cfg.HardCeilingTokens, cfg.ModelContextWindow-headroom-initialReserve)
	if assembledInput > effectiveCeiling {
		t.Fatalf("immediate retry whole-request input = %d tokens, exceeds effective ceiling %d (hard=%d, window=%d, headroom=%d, reserve=%d)",
			assembledInput, effectiveCeiling, cfg.HardCeilingTokens, cfg.ModelContextWindow, headroom, initialReserve)
	}
	t.Logf("recovery_retry_budget: window=%d hard_ceiling=%d headroom=%d initial_reserve=%d effective_ceiling=%d target=%d assembled_input=%d hard_margin=%d effective_margin=%d req_max_tokens=%d window_slack=%d",
		cfg.ModelContextWindow, cfg.HardCeilingTokens, headroom, initialReserve, effectiveCeiling, cfg.TargetTokens, assembledInput,
		cfg.HardCeilingTokens-assembledInput, effectiveCeiling-assembledInput, retryReq.MaxTokens, cfg.ModelContextWindow-headroom-retryReq.MaxTokens-assembledInput)
}

type recoveryFixture struct {
	cfg     compaction.CompactionConfig
	store   *store.Repositories
	mgr     *Host
	capture *recoveryCaptureClient
	sess    *api.Session
	block   string
	seed    []api.Message
}

func newFailedSynthesisRecoveryFixture(t *testing.T) recoveryFixture {
	t.Helper()
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	cfg := compaction.DefaultCompactionConfig()
	cfg.Enabled = true
	cfg.ChunkTokenThreshold = 1_000_000
	cfg.KeepRecentMessages = 2
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 2000, TriggerPct: 50})

	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(sessionStore, Models{Client: llm.NewMockProvider(testMockConfig(t)), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	t.Cleanup(func() {
		mgr.BeginEngineShutdown()
		testutil.FailErr(t, "drain session host", mgr.WaitForEngineShutdown(context.Background()))
	})
	capture := &recoveryCaptureClient{LLMClient: mgr.Coordinator.Model.LLM}
	mgr.Coordinator.Model.LLM = capture
	oartest.InstallCloseoutPolicy(t, mgr)
	mgr.Runner.History.SetCompactor(compaction.NewSimpleCompactor(cfg, failedCompactionSummarizer{}))
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	block := strings.Repeat("retained fact ", 120)
	seed := make([]api.Message, 0, 20)
	for i := 0; i < 20; i++ {
		role := api.MessageRoleUser
		if i%2 == 1 {
			role = api.MessageRoleAssistant
		}
		seed = append(seed, api.Message{ID: fmt.Sprintf("seed-%d", i), Role: role, Content: block})
	}
	if origTokens := compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(seed)); origTokens <= cfg.HardCeilingTokens {
		t.Fatalf("seed history tokens = %d, want > ceiling %d", origTokens, cfg.HardCeilingTokens)
	}
	testutil.FailErr(t, "append canonical history", sessionStore.Transcript.AppendMessages(t.Context(), sess.ID, seed...))
	mgr.Runner.History.ObserveTokens(sess.ID, sess.ProviderID, sess.Model, cfg.ModelContextWindow, cfg.ModelContextWindow)
	return recoveryFixture{cfg: cfg, store: sessionStore, mgr: mgr, capture: capture, sess: sess, block: block, seed: seed}
}

func TestFailedSynthesisKeepsPublishedRecoveryAndCanonicalHistory(t *testing.T) {
	f := newFailedSynthesisRecoveryFixture(t)
	cfg, sessionStore, mgr, capture, sess, block, seed := f.cfg, f.store, f.mgr, f.capture, f.sess, f.block, f.seed

	assertSeedIntact := func(phase string) {
		t.Helper()
		canonical, listErr := sessionStore.Transcript.GetMessages(t.Context(), sess.ID)
		testutil.FailErr(t, "list canonical history "+phase, listErr)
		if len(canonical) < len(seed) {
			t.Fatalf("canonical history %s shrank to %d messages, want at least %d", phase, len(canonical), len(seed))
		}
		for i := range seed {
			if canonical[i].ID != seed[i].ID || canonical[i].Role != seed[i].Role || canonical[i].Content != seed[i].Content {
				t.Fatalf("canonical message %d mutated %s: got id=%q role=%q len=%d", i, phase, canonical[i].ID, canonical[i].Role, len(canonical[i].Content))
			}
		}
	}

	// Phase 1: failed synthesis publishes a recoverable references_only baseline.
	_, err := mgr.Submissions.Prompt(t.Context(), sess.ID, "first attempt")
	testutil.FailErr(t, "first prompt", err)
	testutil.FailErr(t, "wait failed synthesis", mgr.Runner.History.Runner.WaitContext(t.Context()))
	failedView, ordByID, retainedTail := assertFailedRecoveryBaseline(t, sessionStore, sess.ID)
	assertSeedIntact("after failure")

	// Phase 2: immediate retry with no extra seed succeeds using the published
	// recovery view without lowering the durable compaction threshold.
	reqsBeforeRetry := len(capture.requests)
	mgr.Runner.History.SetCompactor(compaction.NewSimpleCompactor(cfg, llmtest.Summarizer{Structured: compaction.SummaryFormatRequested, Text: "validated continuation"}))
	_, err = mgr.Submissions.Prompt(t.Context(), sess.ID, "retry")
	testutil.FailErr(t, "immediate retry prompt", err)
	testutil.FailErr(t, "wait immediate retry compaction", mgr.Runner.History.Runner.WaitContext(t.Context()))
	if len(capture.requests) <= reqsBeforeRetry {
		t.Fatalf("immediate retry did not dispatch a provider request: before=%d after=%d", reqsBeforeRetry, len(capture.requests))
	}
	assertImmediateRecoveryDeliveryAndBudget(t, cfg, capture.requests[reqsBeforeRetry], failedView, ordByID, retainedTail)
	got, err := sessionStore.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "get session after immediate retry", err)
	if got.CompactionGeneration < failedView.Generation {
		t.Fatalf("immediate retry lost recovery generation: got %d, failed %d", got.CompactionGeneration, failedView.Generation)
	}
	if _, ok, viewErr := sessionStore.Compaction.GetCompactionView(t.Context(), sess.ID); viewErr != nil || !ok {
		t.Fatalf("immediate retry lost compaction view: ok=%v err=%v", ok, viewErr)
	}
	assertSeedIntact("after immediate retry")

	// Phase 3: later transcript pressure crosses the window-derived watermark
	// again and enriches the continuation over the new source range while
	// keeping both original and appended canonical messages intact.
	retrySeed := []api.Message{
		{ID: "retry-seed-0", Role: api.MessageRoleUser, Content: block},
		{ID: "retry-seed-1", Role: api.MessageRoleAssistant, Content: block},
		{ID: "retry-seed-2", Role: api.MessageRoleUser, Content: block},
		{ID: "retry-seed-3", Role: api.MessageRoleAssistant, Content: block},
	}
	testutil.FailErr(t, "append retry pressure", sessionStore.Transcript.AppendMessages(t.Context(), sess.ID, retrySeed...))
	mgr.Runner.History.ObserveTokens(sess.ID, sess.ProviderID, sess.Model, cfg.ModelContextWindow, cfg.ModelContextWindow)
	_, err = mgr.Submissions.Prompt(t.Context(), sess.ID, "enrich")
	testutil.FailErr(t, "enrichment prompt", err)
	testutil.FailErr(t, "wait continuation enrichment", mgr.Runner.History.Runner.WaitContext(t.Context()))
	got, err = sessionStore.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "get session after enrichment", err)
	if got.CompactionGeneration <= failedView.Generation {
		t.Fatalf("enrichment did not advance compaction generation: got %d, failed %d", got.CompactionGeneration, failedView.Generation)
	}
	retryView, ok, viewErr := sessionStore.Compaction.GetCompactionView(t.Context(), sess.ID)
	if viewErr != nil || !ok || retryView.Continuation == nil {
		t.Fatalf("enrichment view: ok=%v err=%v", ok, viewErr)
	}
	t.Logf("recovery_ordinal_boundaries: failed_through=%d failed_summary=%d failed_covered=%d enriched_through=%d enriched_summary=%d enriched_covered=%d",
		failedView.Continuation.ThroughOrd, failedView.Continuation.SummaryThroughOrd, failedView.CoveredThroughOrd,
		retryView.Continuation.ThroughOrd, retryView.Continuation.SummaryThroughOrd, retryView.CoveredThroughOrd)
	if retryView.Continuation.Reason == "references_only" ||
		retryView.Continuation.SummaryThroughOrd <= failedView.Continuation.SummaryThroughOrd ||
		retryView.Continuation.SummaryThroughOrd <= failedView.Continuation.ThroughOrd ||
		retryView.Continuation.ThroughOrd < retryView.Continuation.SummaryThroughOrd ||
		retryView.Continuation.ThroughOrd <= failedView.Continuation.ThroughOrd {
		t.Fatalf("enrichment did not advance summary coverage past failed continuation boundary: reason=%q summary_through=%d through=%d failed_summary=%d failed_through=%d",
			retryView.Continuation.Reason, retryView.Continuation.SummaryThroughOrd, retryView.Continuation.ThroughOrd,
			failedView.Continuation.SummaryThroughOrd, failedView.Continuation.ThroughOrd)
	}
	if retryView.CoveredThroughOrd <= failedView.CoveredThroughOrd || retryView.CoveredThroughOrd < retryView.Continuation.ThroughOrd {
		t.Fatalf("enrichment did not advance splice coverage past failed splice boundary: covered=%d through=%d failed_covered=%d",
			retryView.CoveredThroughOrd, retryView.Continuation.ThroughOrd, failedView.CoveredThroughOrd)
	}
	hasSummary := false
	for _, fact := range retryView.Continuation.Summary.Facts {
		if strings.Contains(fact.Text, "validated continuation") {
			hasSummary = true
			break
		}
	}
	if !hasSummary {
		t.Fatalf("enrichment continuation facts = %+v, want validated continuation", retryView.Continuation.Summary.Facts)
	}
	assertSeedIntact("after enrichment")
	allCanonical, err := sessionStore.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "list canonical history for retry additions", err)
	byID := make(map[string]api.Message, len(allCanonical))
	for _, msg := range allCanonical {
		byID[msg.ID] = msg
	}
	for _, added := range retrySeed {
		gotMsg, exists := byID[added.ID]
		if !exists || gotMsg.Role != added.Role || gotMsg.Content != added.Content {
			t.Fatalf("canonical retry addition %q mutated or missing: exists=%v role=%q len=%d", added.ID, exists, gotMsg.Role, len(gotMsg.Content))
		}
	}
}

type blockingContinuationSummarizer struct {
	once     sync.Once
	entered  chan struct{}
	release  chan struct{}
	delegate compaction.Summarizer
}

func (b *blockingContinuationSummarizer) Summarize(ctx context.Context, systemPrompt, content string, maxTokens int) (string, error) {
	b.once.Do(func() { close(b.entered) })
	select {
	case <-b.release:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return b.delegate.Summarize(ctx, systemPrompt, content, maxTokens)
}

func TestDelayedContinuationEnrichmentKeepsBaselineIndependentAndSettlesOnWaitContext(t *testing.T) {
	f := newFailedSynthesisRecoveryFixture(t)
	cfg, sessionStore, mgr, sess, block := f.cfg, f.store, f.mgr, f.sess, f.block

	_, err := mgr.Submissions.Prompt(t.Context(), sess.ID, "first attempt")
	testutil.FailErr(t, "first prompt", err)
	testutil.FailErr(t, "wait failed synthesis", mgr.Runner.History.Runner.WaitContext(t.Context()))
	failedView, _, _ := assertFailedRecoveryBaseline(t, sessionStore, sess.ID)

	delayed := &blockingContinuationSummarizer{
		entered:  make(chan struct{}),
		release:  make(chan struct{}),
		delegate: llmtest.Summarizer{Structured: compaction.SummaryFormatRequested, Text: "validated continuation"},
	}
	t.Cleanup(func() {
		select {
		case <-delayed.release:
		default:
			close(delayed.release)
		}
	})
	mgr.Runner.History.SetCompactor(compaction.NewSimpleCompactor(cfg, delayed))

	retrySeed := []api.Message{
		{ID: "retry-seed-0", Role: api.MessageRoleUser, Content: block},
		{ID: "retry-seed-1", Role: api.MessageRoleAssistant, Content: block},
		{ID: "retry-seed-2", Role: api.MessageRoleUser, Content: block},
		{ID: "retry-seed-3", Role: api.MessageRoleAssistant, Content: block},
	}
	testutil.FailErr(t, "append retry pressure", sessionStore.Transcript.AppendMessages(t.Context(), sess.ID, retrySeed...))
	mgr.Runner.History.ObserveTokens(sess.ID, sess.ProviderID, sess.Model, cfg.ModelContextWindow, cfg.ModelContextWindow)

	_, err = mgr.Submissions.Prompt(t.Context(), sess.ID, "enrich")
	testutil.FailErr(t, "enrichment prompt", err)

	// Synthesis starts from a published baseline, so the baseline is readable while it is blocked.
	testutil.AwaitClosed(t, "delayed enrichment starts", delayed.entered)

	baselineView, ok, viewErr := sessionStore.Compaction.GetCompactionView(t.Context(), sess.ID)
	if viewErr != nil || !ok || baselineView == nil || baselineView.Continuation == nil {
		t.Fatalf("baseline view while synthesis blocked: ok=%v err=%v", ok, viewErr)
	}
	if baselineView.Generation <= failedView.Generation ||
		baselineView.Continuation.Reason != "references_only" ||
		baselineView.Continuation.SummaryThroughOrd != 0 ||
		baselineView.Continuation.ThroughOrd <= failedView.Continuation.ThroughOrd {
		t.Fatalf("baseline view while synthesis blocked = gen:%d reason:%q summary_through:%d through:%d, want advanced references_only baseline",
			baselineView.Generation, baselineView.Continuation.Reason, baselineView.Continuation.SummaryThroughOrd, baselineView.Continuation.ThroughOrd)
	}

	close(delayed.release)
	testutil.FailErr(t, "wait delayed continuation enrichment", mgr.Runner.History.Runner.WaitContext(t.Context()))

	enrichedView, ok, viewErr := sessionStore.Compaction.GetCompactionView(t.Context(), sess.ID)
	if viewErr != nil || !ok || enrichedView == nil || enrichedView.Continuation == nil {
		t.Fatalf("enriched view after WaitContext: ok=%v err=%v", ok, viewErr)
	}
	if enrichedView.Generation <= baselineView.Generation ||
		enrichedView.Continuation.Reason == "references_only" ||
		enrichedView.Continuation.SummaryThroughOrd <= failedView.Continuation.ThroughOrd ||
		enrichedView.Continuation.ThroughOrd < enrichedView.Continuation.SummaryThroughOrd {
		t.Fatalf("enriched view = gen:%d reason:%q summary_through:%d through:%d, want enriched continuation past failed through=%d",
			enrichedView.Generation, enrichedView.Continuation.Reason, enrichedView.Continuation.SummaryThroughOrd, enrichedView.Continuation.ThroughOrd, failedView.Continuation.ThroughOrd)
	}
	hasSummary := false
	for _, fact := range enrichedView.Continuation.Summary.Facts {
		if strings.Contains(fact.Text, "validated continuation") {
			hasSummary = true
			break
		}
	}
	if !hasSummary {
		t.Fatalf("enriched continuation facts = %+v, want validated continuation", enrichedView.Continuation.Summary.Facts)
	}
}

func TestWorkerChildProjectDirIsDelegationNotOverlay(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	overlay := filepath.Join(dir, settingsoverlay.DirName(), "overlays", "job-write")

	store := storetest.New(t, testdbseed.DefaultProjectID)
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	child, err := store.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer", Prompt: "write leg"})
	testutil.FailErr(t, "create child", err)

	if child.WorkspacePath != parent.WorkspacePath {
		t.Fatalf("child ProjectDir = %q parent = %q", child.WorkspacePath, parent.WorkspacePath)
	}
	if child.WorkspacePath == overlay {
		t.Fatal("child ProjectDir must not be the overlay root")
	}
}

func TestRecentSiblingNotesExcludesPriorRunFindings(t *testing.T) {
	transcript := storetest.New(t, testdbseed.DefaultProjectID)
	parent, err := transcript.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	root := parent.ID
	testutil.FailErr(t, "record human intent", transcript.Transcript.AppendMessages(t.Context(), root, api.Message{ID: "intent", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, Content: "build modules", CreatedAt: time.Now().UTC().Add(-time.Hour)}))
	sqlDB := testdbfixture.Open(t, "findings.db")
	findingsStore := findings.NewSQLStore(sqlDB)
	testdbseed.InsertSession(t, sqlDB, root, testdbseed.DefaultProjectID)

	oldTime := time.Now().UTC().Add(-2 * time.Hour)
	_, err = sqlDB.ExecContext(t.Context(),
		`INSERT INTO findings (session_id, agent, summary, ref, created_at) VALUES (?, ?, ?, ?, ?)`,
		root, "old-job", "prior run finding", "old.go", oldTime.Format(time.RFC3339),
	)
	testutil.FailErr(t, "insert old finding", err)

	_, err = sqlDB.ExecContext(t.Context(), `INSERT INTO findings(session_id,agent,summary,ref,created_at) VALUES (?,?,?,?,?)`, root, "job-before", "contract before spawn", "module.go", time.Now().UTC().Add(-time.Minute).Format(time.RFC3339))
	testutil.FailErr(t, "insert current batch contract", err)
	spawnAt := time.Now().UTC()
	m := workeroutcomes.NewNotes(transcript.Sessions, transcript.Transcript, findingsStore, &stubSiblingTaskQueue{byChild: map[string]*api.WorkerTask{root: {ID: "job-b", CreatedAt: spawnAt}}}, nil)

	ctx := workercontext.WithJob(context.Background(), "job-b")
	notes, _, err := m.RecentSiblingNotes(ctx, root, 0, 5)
	testutil.FailErr(t, "load prior notes", err)
	if len(notes) != 1 || notes[0].Summary != "contract before spawn" {
		t.Fatalf("batch notes = %+v want pre-spawn contract only", notes)
	}

	_, err = findingsStore.Append(context.Background(), root, "job-a", "fresh sibling note", "fresh.go", "")
	testutil.FailErr(t, "append finding", err)
	notes2, _, err := m.RecentSiblingNotes(ctx, root, 0, 5)
	testutil.FailErr(t, "load fresh notes", err)
	if len(notes2) != 2 || notes2[1].Summary != "fresh sibling note" {
		t.Fatalf("post-spawn notes = %+v", notes2)
	}
}

type stubSiblingTaskQueue struct {
	byChild map[string]*api.WorkerTask
}

func (s *stubSiblingTaskQueue) ListBySession(context.Context, string, string, ...api.WorkerStatus) ([]api.WorkerTask, error) {
	return nil, nil
}

func (s *stubSiblingTaskQueue) Get(jobID string) (*api.WorkerTask, bool) {
	for _, task := range s.byChild {
		if task != nil && task.ID == jobID {
			return task, true
		}
	}
	return nil, false
}
