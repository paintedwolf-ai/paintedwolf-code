package promptcache

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/decide/decidetest"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

type sessionOwnerStub struct{ sess *api.Session }

func (s sessionOwnerStub) Get(context.Context, string) (*api.Session, error) { return s.sess, nil }

type registryPolicy struct {
	metas []tools.ToolMeta
}

func (p registryPolicy) ListForPrompt(context.Context, *api.Session, string) []tools.ToolMeta {
	return append([]tools.ToolMeta(nil), p.metas...)
}

type sequentialClient struct {
	mu          sync.Mutex
	completions []*modelcall.Completion
	requests    []modelcall.CompletionRequest
}

func (c *sequentialClient) Complete(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	idx := len(c.requests)
	c.requests = append(c.requests, req)
	if idx >= len(c.completions) {
		return &modelcall.Completion{Content: "unexpected"}, nil
	}
	return c.completions[idx], nil
}

func (c *sequentialClient) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	comp, err := c.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	ch := make(chan modelcall.StreamChunk, 2)
	if comp.Content != "" {
		ch <- modelcall.StreamChunk{Content: comp.Content}
	}
	ch <- modelcall.StreamChunk{ToolCalls: comp.ToolCalls, Done: true}
	close(ch)
	return ch, nil
}

type recordingEnrichmentSummarizer struct {
	calls atomic.Int64
	mu    sync.Mutex
	kinds []modelcall.SessionProducerKind
}

func (s *recordingEnrichmentSummarizer) Summarize(ctx context.Context, _, _ string, _ int) (string, error) {
	n := s.calls.Add(1)
	s.mu.Lock()
	s.kinds = append(s.kinds, modelcall.SessionProducerKindFromContext(ctx))
	s.mu.Unlock()
	return llmtest.SummaryJSON(fmt.Sprintf("Enriched reduction episode %d.", n))
}

func findImplementationLongSpec(t *testing.T) WorkloadScript {
	t.Helper()
	for _, w := range ScriptedWorkloads() {
		if w.ID == "implementation_long" {
			return w
		}
	}
	t.Fatal("implementation_long workload not found in ScriptedWorkloads()")
	return WorkloadScript{}
}

// TestRealHostLifecycleEpisodesAndSettlement pairs the declared
// implementation_long occurrence counts with real production host lifecycle
// settlement: real 8-wide tool execution + wire settlement, real loopwake
// park -> verification completion -> resume, and real history.Service
// 2 full reductions + 2 late enrichments publishing durable CompactionViews.
func TestRealHostLifecycleEpisodesAndSettlement(t *testing.T) {
	spec := findImplementationLongSpec(t)
	if spec.WideBatchToolCount != 8 || spec.FullReductionCount != 2 || spec.LateEnrichmentCount != 2 || spec.ParkedVerificationSteps != 1 {
		t.Fatalf("unexpected implementation_long spec: %+v", spec)
	}

	t.Run("real host 8-wide tool batch executes and settles on wire in order", func(t *testing.T) {
		verifyRealHostWideBatchSettlement(t, spec.WideBatchToolCount)
	})
	t.Run("real host parked verification parks on lease completes and resumes", func(t *testing.T) {
		verifyRealHostParkedVerificationSettlement(t, spec.ParkedVerificationSteps)
	})
	t.Run("real history service executes 2 full reductions and 2 late enrichments", func(t *testing.T) {
		verifyRealHostReductionAndEnrichmentSettlement(t, spec.FullReductionCount, spec.LateEnrichmentCount)
	})
}

func verifyRealHostWideBatchSettlement(t *testing.T, wideCount int) {
	t.Helper()
	var mu sync.Mutex
	coordTurns := 0
	var turn2Wire []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_, prod, _, _, _, _ := extractAnthropicPathCorrelation(r)
		w.Header().Set("Content-Type", "application/json")
		if prod != modelcall.ProducerCoordinator {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "chatcmpl_wb_util",
				"choices": []map[string]any{{
					"index": 0, "message": map[string]any{"role": "assistant", "content": "wide-batch session"}, "finish_reason": "stop",
				}},
				"usage": map[string]any{"prompt_tokens": 64, "completion_tokens": 8},
			})
			return
		}
		mu.Lock()
		coordTurns++
		turn := coordTurns
		if turn == 2 {
			turn2Wire = append([]byte(nil), raw...)
		}
		mu.Unlock()
		if turn == 1 {
			tcs := make([]map[string]any, 0, wideCount)
			for i := 1; i <= wideCount; i++ {
				tcs = append(tcs, map[string]any{
					"id":   fmt.Sprintf("call_wb_%02d", i),
					"type": "function",
					"function": map[string]any{
						"name":      "command",
						"arguments": fmt.Sprintf(`{"command":"cat pkg/mod%03d.go"}`, i),
					},
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "chatcmpl_wb_1",
				"choices": []map[string]any{{
					"index":         0,
					"message":       map[string]any{"role": "assistant", "content": "", "tool_calls": tcs},
					"finish_reason": "tool_calls",
				}},
				"usage": map[string]any{"prompt_tokens": 256, "completion_tokens": 64},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "chatcmpl_wb_2",
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": "WIDE_BATCH_8_SETTLED"},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 512, "completion_tokens": 16},
		})
	}))
	t.Cleanup(srv.Close)

	storeDir := t.TempDir()
	wiring.CleanupBundledRuntime(t, filepath.Join(storeDir, "config"))
	h := wiring.BuildForTestAt(t, storeDir,
		wiring.WithUtilityCallsPolicy(llm.UtilityCallsDisabled),
		wiring.WithDecider(&decidetest.Fake{}),
	)
	winSpec := host48WindowSpec{ID: "131k_auto", WindowTokens: 131072, WindowSource: "auto"}
	client := registerHost48Route(t, h, "automatic_prefix", srv.URL, "fixture-wb8-route", "gpt-5.4", "fixture-wb8", winSpec, 10)

	workspaceDir := t.TempDir()
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(workspaceDir, "pkg"), 0o700))
	for i := 1; i <= wideCount; i++ {
		body := fmt.Sprintf("package wbpkg\nconst sentinel%03d = \"ANCHOR_WB_%03d\"\n", i, i)
		testutil.FailErr(t, fmt.Sprintf("write mod%03d", i), os.WriteFile(filepath.Join(workspaceDir, "pkg", fmt.Sprintf("mod%03d.go", i)), []byte(body), 0o600))
	}
	askMode := api.SessionModeAsk
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{
		Mode:       &askMode,
		ProviderID: client.providerID,
		Model:      client.modelID,
	}, workspaceDir)
	testutil.FailErr(t, "create session", err)

	ctx, cancel := context.WithTimeout(h.OwnerCtx(t, context.Background()), 30*time.Second)
	defer cancel()
	_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Read all 8 modules in one parallel batch.")
	testutil.FailErr(t, "submit prompt", err)
	awaitSessionSettled(t, ctx, h, sess.ID, "WIDE_BATCH_8_SETTLED", func() int {
		mu.Lock()
		defer mu.Unlock()
		return coordTurns
	})

	mu.Lock()
	wire := append([]byte(nil), turn2Wire...)
	mu.Unlock()
	if len(wire) == 0 {
		t.Fatal("did not capture turn-2 wire JSON after 8-wide tool execution")
	}
	feats, err := inspectOpenAIWireBody(wire)
	testutil.FailErr(t, "inspect real host 8-wide wire", err)
	if len(feats.WireViolations) > 0 {
		t.Fatalf("real host 8-wide wire violations: %v", feats.WireViolations)
	}
	if feats.MaxAssistantToolBatch != wideCount || feats.MatchedOrderedResults != wideCount {
		t.Fatalf("real host wide-batch = %d calls / %d ordered results, want %d/%d",
			feats.MaxAssistantToolBatch, feats.MatchedOrderedResults, wideCount, wideCount)
	}
	wireStr := string(wire)
	for i := 1; i <= wideCount; i++ {
		want := fmt.Sprintf("ANCHOR_WB_%03d", i)
		if !strings.Contains(wireStr, want) {
			t.Fatalf("real host turn-2 wire missing settled tool result sentinel %q", want)
		}
	}
}

func verifyRealHostParkedVerificationSettlement(t *testing.T, wantEpisodes int) {
	t.Helper()
	completedLeases := make(map[string]bool)
	for ep := 1; ep <= wantEpisodes; ep++ {
		storage := storetest.New(t, testdbseed.DefaultProjectID)
		sess, err := storage.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)

		pf := programtest.New(t, programtest.Options{})
		testdbseed.InsertSession(t, pf.Database, sess.ID, testdbseed.DefaultProjectID)
		pf.Runtime.Sessions = sessionOwnerStub{sess: sess}
		pf.Session = sess.ID
		clock := programtest.NewManualClock()
		pf.Runtime.Clock = clock
		entered, release := make(chan struct{}), make(chan struct{})
		wantStdout := fmt.Sprintf("parked-verification-ep%d-ok\n", ep)
		pf.Runtime.Evaluate = func(_ context.Context, _ commandsurface.ProgramSnapshot, ports commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
			close(entered)
			<-release
			_, _ = fmt.Fprint(ports.Streams.Output, wantStdout)
			return commandprogram.ProgramOutcome{Status: 0}, nil
		}

		awaitStore := &awaitstore.Store{DB: pf.Database}
		wakes := loopwake.NewLoopEngine()
		resumed := make(chan loopwake.WaitDelivery, 1)
		wakes.SetDeps(loopwake.LoopDeps{
			GetSession: storage.Sessions.Get,
			// The host's reading for a session with no worker runtime.
			ParentWorkerReading: func(ctx context.Context, s *api.Session) (workeroutcomes.ParentReading, error) {
				return workeroutcomes.ReadParent(ctx, workeroutcomes.ReadParentRequest{ProjectID: s.ProjectID, CoordinatorSessionID: s.ID})
			},
			HostWakeActionable: func(context.Context, loopwake.HostWakeActionableInput) api.WakeReason { return "" },
			RunWaitResume: func(_ context.Context, _ string, delivery loopwake.WaitDelivery) (*promptresult.Result, error) {
				if err := delivery.Admitted(); err != nil {
					return nil, err
				}
				resumed <- delivery
				return &promptresult.Result{}, nil
			},
		})
		wakes.Subscriptions.SetWaitStore(awaitStore)
		t.Cleanup(func() { wakes.ForgetSession(context.Background(), sess.ID) })
		pf.Runtime.Parking = loopwake.ProgramParking{Subscriptions: wakes.Subscriptions}

		reg := tools.NewDefaultRegistry()
		testutil.FailErr(t, "register command", reg.Register("command", func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			pf.Configure = func(ptc *tools.ToolContext) {
				ptc.Effects.Out = tc.Effects.Out
				ptc.Identity.ToolCallID = tc.Identity.ToolCallID
			}
			return pf.CallArgs(t, ctx, args)
		}))

		client := &sequentialClient{completions: []*modelcall.Completion{
			{ToolCalls: []api.ToolCall{{ID: fmt.Sprintf("cmd-park-%d", ep), Name: "command", Args: map[string]any{"command": "verify-suite", "until_complete": true}}}},
			{Content: "unexpected intermediate model call while parked"},
		}}
		observedModes := &sync.Map{}
		deps := promptloop.PromptLoopDeps{
			Context: promptloop.ContextDeps{
				Tools:                reg,
				Policy:               registryPolicy{metas: reg.List()},
				ResolveEffectiveMode: storage.ResolveEffectiveMode,
				Limits:               func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
				BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
					return history, nil
				},
				HostFacts: func(_ context.Context, s *api.Session) (prompts.HostFacts, error) {
					profs, pErr := sandbox.LoadToolProfiles()
					if pErr != nil {
						return prompts.HostFacts{}, pErr
					}
					return prompts.HostFacts{SessionMode: string(api.SessionModeAgent), Profiles: profs, RootCount: 1, WebSearch: true}, nil
				},
				SwapObservedSessionMode: func(sessionID string, mode api.SessionMode) (api.SessionMode, bool) {
					prev, ok := observedModes.Swap(sessionID, mode)
					if !ok {
						return "", false
					}
					m, _ := prev.(api.SessionMode)
					return m, m != ""
				},
				ProjectRootCount: func(context.Context, *api.Session) int { return 1 },
			},
			Model: promptloop.ModelDeps{LLM: client},
			Projection: promptloop.ProjectionDeps{
				AppendMessages: storage.Transcript.AppendMessages,
				UpdateMessage: func(ctx context.Context, sessionID, messageID string, msg api.Message) error {
					_, uErr := storage.Transcript.UpdateMessage(ctx, sessionID, messageID, msg)
					return uErr
				},
				AppendDraftVersion:          storage.Transcript.AppendDraftVersion,
				CountDraftVersions:          storage.Transcript.CountDraftVersions,
				SettledModelOutputIteration: storage.Turns.SettledModelOutputIteration,
			},
		}
		pl := promptloop.NewPromptLoop(deps)

		done := make(chan error, 1)
		go func() {
			_, runErr := pl.Run(t.Context(), promptloop.PromptRunInput{
				SessionID: sess.ID, Session: sess, ProfileID: "implement",
				ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID, ProjectID: testdbseed.DefaultProjectID}},
				History: []api.Message{{ID: "u-1", Role: api.MessageRoleUser, Content: "run verification suite"}},
			})
			done <- runErr
		}()

		select {
		case <-entered:
		case earlyErr := <-done:
			t.Fatalf("episode %d exited before parked verification entered: %v", ep, earlyErr)
		}
		clock.Advance(toolcontract.ProgramInlineWait)
		testutil.FailErr(t, fmt.Sprintf("episode %d parked run", ep), <-done)
		if len(client.requests) != 1 {
			t.Fatalf("episode %d model dispatches = %d, want 1 (zero intermediate dispatches)", ep, len(client.requests))
		}
		if !wakes.Waits.IsSleeping(sess.ID) {
			t.Fatalf("episode %d session did not park on durable wait lease", ep)
		}

		close(release)
		delivery := <-resumed
		if strings.TrimSpace(delivery.LeaseID) == "" {
			t.Fatalf("episode %d resumed without durable LeaseID", ep)
		}
		if completedLeases[delivery.LeaseID] {
			t.Fatalf("episode %d observed duplicate lease ID %q", ep, delivery.LeaseID)
		}
		var outcome command.ProgramOutcome
		testutil.FailErr(t, "decode parked verification outcome", json.Unmarshal([]byte(delivery.Condition.Report), &outcome))
		if delivery.Condition.Outcome != "completed" || outcome.Status != 0 || outcome.Stdout != wantStdout {
			t.Fatalf("episode %d unexpected delivery %+v outcome %+v", ep, delivery, outcome)
		}
		completedLeases[delivery.LeaseID] = true
	}
	if len(completedLeases) != wantEpisodes {
		t.Fatalf("completed parked verification leases = %d, want %d", len(completedLeases), wantEpisodes)
	}
}

func verifyRealHostReductionAndEnrichmentSettlement(t *testing.T, wantReductions, wantEnrichments int) {
	t.Helper()
	h := wiring.BuildForTest(t)
	summarizer := &recordingEnrichmentSummarizer{}
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 2048, TriggerPct: 50, HardCeilingPct: 50, TargetPct: 12})
	cfg.SummaryInputTokens = 4096
	cfg.SummaryMessageTokens = 2048
	cfg.SessionMinSavingsTokens = 64
	cfg.MinSavingsPct = 5
	histSvc := h.Sessions.Manager.Runner.History
	histSvc.SetCompactor(compaction.NewSimpleCompactor(cfg, summarizer))

	workspaceDir := t.TempDir()
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, workspaceDir)
	testutil.FailErr(t, "create session", err)
	ctx := h.OwnerCtx(t, context.Background())

	var prevCoveredOrd int64
	var prevSummaryThroughOrd int64
	var prevViewGen int
	completedReductions := 0
	publishedEnrichments := 0
	exitZero := 0

	for ep := 1; ep <= wantReductions; ep++ {
		msgs := make([]api.Message, 0, 128)
		for i := 1; i <= 64; i++ {
			callID := fmt.Sprintf("fixture-ep%d-call-%d", ep, i)
			cmdText := fmt.Sprintf("cat pkg/ep%d_mod%02d.go", ep, i)
			msgs = append(msgs,
				api.Message{
					ID:        fmt.Sprintf("ep%d-asst-%d", ep, i),
					Role:      api.MessageRoleAssistant,
					Content:   fmt.Sprintf("Episode %d step %d notes: %s", ep, i, strings.Repeat("verified module boundary ", 160)),
					ToolCalls: []api.ToolCall{{ID: callID, Name: "command", Args: map[string]any{"command": cmdText}}},
				},
				api.Message{
					ID:              fmt.Sprintf("ep%d-tool-%d", ep, i),
					Role:            api.MessageRoleTool,
					EvidenceHandles: []string{fmt.Sprintf("command#ep%d-handle-%d", ep, i)},
					ToolResult: &api.ToolResult{
						ToolCallID:     callID,
						Tool:           "command",
						Outcome:        api.ToolResultOutcomeCompleted,
						Content:        fmt.Sprintf("Episode %d file %d body: %s", ep, i, strings.Repeat("package detail ", 240)),
						Invocation:     &api.InvocationReceipt{ID: fmt.Sprintf("ep%d-rcpt-%d", ep, i), ToolCallID: callID, Tool: "command", Invoked: true, Status: "completed", SourceVerdict: "passed"},
						CommandProgram: &api.CommandProgramReceipt{ID: fmt.Sprintf("ep%d-prog-%d", ep, i), ParentReceiptID: fmt.Sprintf("ep%d-rcpt-%d", ep, i), State: "completed", StatusCode: &exitZero},
					},
				},
			)
		}
		testutil.FailErr(t, fmt.Sprintf("append episode %d transcript", ep), h.Sessions.Store.Transcript.AppendMessages(ctx, sess.ID, msgs...))

		testutil.FailErr(t, "wait for compaction", histSvc.Runner.WaitContext(t.Context()))
		report, cErr := histSvc.ForceCompact(ctx, sess.ID)
		testutil.FailErr(t, fmt.Sprintf("ForceCompact episode %d", ep), cErr)
		if !report.SessionCompacted || report.CompactionGeneration <= prevViewGen {
			t.Fatalf("episode %d ForceCompact report: SessionCompacted=%v Generation=%d (prevViewGen=%d)",
				ep, report.SessionCompacted, report.CompactionGeneration, prevViewGen)
		}
		completedReductions++

		testutil.FailErr(t, "wait for compaction", histSvc.Runner.WaitContext(t.Context()))
		testutil.FailErr(t, fmt.Sprintf("wait synthesis episode %d", ep), histSvc.Runner.WaitContext(ctx))
		view, ok, vErr := h.Sessions.Store.Compaction.GetCompactionView(ctx, sess.ID)
		testutil.FailErr(t, fmt.Sprintf("GetCompactionView episode %d", ep), vErr)
		if !ok || view == nil || view.Continuation == nil {
			t.Fatalf("episode %d durable CompactionView missing: ok=%v view=%+v", ep, ok, view)
		}
		if view.Generation-report.CompactionGeneration != 1 {
			t.Fatalf("episode %d late enrichment publication delta = %d (viewGen=%d, baselineGen=%d), want 1",
				ep, view.Generation-report.CompactionGeneration, view.Generation, report.CompactionGeneration)
		}
		if view.CoveredThroughOrd <= prevCoveredOrd || view.Continuation.SummaryThroughOrd <= prevSummaryThroughOrd || len(view.Continuation.Summary.Facts) == 0 {
			t.Fatalf("episode %d late enrichment did not advance durable CompactionView: covered=%d summaryThrough=%d facts=%d",
				ep, view.CoveredThroughOrd, view.Continuation.SummaryThroughOrd, len(view.Continuation.Summary.Facts))
		}
		prevCoveredOrd = view.CoveredThroughOrd
		prevSummaryThroughOrd = view.Continuation.SummaryThroughOrd
		prevViewGen = view.Generation
		publishedEnrichments++
	}

	if completedReductions != wantReductions {
		t.Fatalf("completed real reductions = %d, want %d", completedReductions, wantReductions)
	}
	if publishedEnrichments != wantEnrichments {
		t.Fatalf("published real late enrichments = %d, want %d", publishedEnrichments, wantEnrichments)
	}
	summarizer.mu.Lock()
	gotKinds := append([]modelcall.SessionProducerKind(nil), summarizer.kinds...)
	summarizer.mu.Unlock()
	if len(gotKinds) < wantEnrichments {
		t.Fatalf("recorded enrichment summarizer dispatches = %d, want >= %d", len(gotKinds), wantEnrichments)
	}
	for i, k := range gotKinds {
		if k != modelcall.ProducerCompactionEnrichment {
			t.Fatalf("enrichment dispatch[%d] ProducerKind = %q, want %q", i, k, modelcall.ProducerCompactionEnrichment)
		}
	}
}

func (registryPolicy) EvaluateInvoke(context.Context, *api.Session, string, map[string]any) error {
	return nil
}
