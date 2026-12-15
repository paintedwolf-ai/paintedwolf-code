package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/app/security"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/history"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type ci06A10BodyRecorder struct {
	srv    *httptest.Server
	mu     sync.Mutex
	bodies []string
}

func startCI06A10AnthropicRecorder(t *testing.T, onFirstOverflow func()) *ci06A10BodyRecorder {
	t.Helper()
	rec := &ci06A10BodyRecorder{}
	var reqNum atomic.Int64
	rec.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error("incomplete recorder request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		body := string(bodyBytes)
		rec.mu.Lock()
		rec.bodies = append(rec.bodies, body)
		rec.mu.Unlock()
		if onFirstOverflow != nil && reqNum.Add(1) == 1 {
			onFirstOverflow()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 210000 tokens > 200000 maximum"}}`))
			return
		}
		if strings.Contains(body, `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_a10\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-4-7\",\"content\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":0}}}\n\n" +
					"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
					"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"A10 acknowledged.\"}}\n\n" +
					"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
					"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n" +
					"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_a10_json","type":"message","role":"assistant","model":"claude-opus-4-7","content":[{"type":"text","text":"A10 title."}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":4}}`))
	}))
	t.Cleanup(rec.srv.Close)
	return rec
}

func (r *ci06A10BodyRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.bodies...)
}

func buildCI06A10ScreenedRegistry(
	t *testing.T,
	endpoints map[string]string,
	files *credentialFiles,
	ask secretmatch.AskFunc,
) *llm.Registry {
	t.Helper()
	t.Setenv("LYCAON_LLM_MOCK", "0")
	t.Setenv("LYCAON_LLM_MANUAL", "0")
	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
	testutil.FailErr(t, "build matcher", err)
	rt := &security.Runtime{CredentialFiles: files}
	_, err = rt.LoadMatcher(t.Context(), matcher)
	testutil.FailErr(t, "load matcher", err)
	t.Cleanup(rt.ReleaseRedactors)
	matcher.SetFingerprinter(files.fp)
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		var values []secretmatch.HarvestedValue
		for _, value := range files.harvest.FileValues("proj-1") {
			values = append(values, secretmatch.HarvestedValue{
				Secret: value.Secret(), Name: value.Name, RuleID: value.RuleID, Source: value.Source,
			})
		}
		return values
	})
	if ask == nil {
		ask = func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
			return secretmatch.Resolution{Decision: secretmatch.SendRedacted}, nil
		}
	}
	screen := llm.NewModelSecretScreen(matcher, ask)
	screen.SetManagedSecretEvidence(func(ctx context.Context, projectID, rootSessionID string) ([]secretmatch.Remembered, error) {
		return rt.ModelScreeningValuesForWait(ctx, tools.CredentialWait{
			ProjectID: projectID, SessionID: rootSessionID, ObserveRootWait: llm.CredentialRootWaitRecorder(ctx),
		})
	})
	catalog, err := llm.NewProviderCatalogAt(filepath.Join(t.TempDir(), "providers.json"))
	testutil.FailErr(t, "open catalog", err)
	reg, err := llm.NewRegistry(t.Context(), catalog, nil, nil)
	testutil.FailErr(t, "build registry", err)
	reg.SetOutboundSecretScreen(screen)
	for id, url := range endpoints {
		raw := anthropic.New(id, url+"/v1", "test-key", []modelinfo.Entry{{
			ID: "claude-opus-4-7", ContextLength: 200000, MaxTokens: 4096,
		}})
		raw.WithPromptCache(providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheNone})
		testutil.FailErr(t, "register "+id, reg.Register(raw))
	}
	return reg
}

func assertCI06A10BodyScreened(t *testing.T, label, body, allowSentinel string, denySecrets ...string) {
	t.Helper()
	if !strings.Contains(body, allowSentinel) {
		t.Fatalf("%s missing allow sentinel %q (body_len=%d)", label, allowSentinel, len(body))
	}
	if strings.Contains(body, `"cache_control"`) {
		t.Fatalf("%s emitted cache_control with cache disabled (body_len=%d)", label, len(body))
	}
	for _, secret := range denySecrets {
		if strings.Contains(body, secret) {
			t.Fatalf("%s leaked secret in serialized body (body_len=%d)", label, len(body))
		}
	}
}

func rotateCI06A10Candidate(t *testing.T, root, relPath, secret string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(relPath))
	testutil.FailErr(t, "rotate "+relPath, os.WriteFile(abs, []byte("TOKEN="+secret+"\n"), 0o600))
	repochange.NotifyCredential(t.Context(), repochange.Event{
		ProjectDir: root, Kind: repochange.WorktreeChanged, Source: repochange.SourceWatcher,
		Paths:   []string{relPath},
		Changes: []repochange.WorktreeChange{{Path: relPath, Kind: repochange.WorktreeChangeContent}},
	})
}

// ci06OverflowClient forwards both attempts through the real screened Anthropic
// provider and injects the typed ProviderContextTooSmallError boundary when
// attempt 1 receives HTTP 400 overflow, since anthropic.Provider does not
// itself classify HTTP 400 bodies into ProviderContextTooSmallError.
type ci06OverflowClient struct {
	provider     modelcall.Provider
	model        string
	injectedOnce atomic.Bool
}

func (c *ci06OverflowClient) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	req.Model = c.model
	return c.provider.Complete(ctx, req)
}

func (c *ci06OverflowClient) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	req.Model = c.model
	ch, err := c.provider.Stream(ctx, req)
	if err != nil {
		if c.injectedOnce.CompareAndSwap(false, true) {
			return nil, &failure.ProviderContextTooSmallError{
				ProviderID: c.provider.ID(), Model: c.model, PromptTokens: 210000, MaxContext: 200000, Source: "injected-overflow-boundary",
			}
		}
		return nil, err
	}
	out := make(chan modelcall.StreamChunk, 8)
	go func() {
		defer close(out)
		for chunk := range ch {
			if chunk.Err != nil && c.injectedOnce.CompareAndSwap(false, true) {
				chunk.Err = &failure.ProviderContextTooSmallError{
					ProviderID: c.provider.ID(), Model: c.model, PromptTokens: 210000, MaxContext: 200000, Source: "injected-overflow-boundary",
				}
			}
			out <- chunk
		}
	}()
	return out, nil
}

func runCI06A10OverflowRetryControl(
	t *testing.T,
	files *credentialFiles,
	root string,
	sess *api.Session,
	scanCalls *atomic.Int64,
) {
	t.Helper()
	var rotErrMu sync.Mutex
	var rotErr error
	overflowRec := startCI06A10AnthropicRecorder(t, func() {
		// Between attempt 1 (HTTP 400 overflow) and attempt 2 (post-refit retry),
		// rotate an existing nested candidate and propagate any write error to the test goroutine.
		abs := filepath.Join(root, "worktrees", "a", "deep", ".env")
		err := os.WriteFile(abs, []byte("TOKEN=a10-retry-rot-3344\n"), 0o600)
		rotErrMu.Lock()
		rotErr = err
		rotErrMu.Unlock()
		if err == nil {
			repochange.NotifyCredential(context.Background(), repochange.Event{
				ProjectDir: root, Kind: repochange.WorktreeChanged, Source: repochange.SourceWatcher,
				Paths:   []string{"worktrees/a/deep/.env"},
				Changes: []repochange.WorktreeChange{{Path: "worktrees/a/deep/.env", Kind: repochange.WorktreeChangeContent}},
			})
		}
	})
	reg := buildCI06A10ScreenedRegistry(t, map[string]string{"anthropic-overflow": overflowRec.srv.URL}, files, nil)
	prov, err := reg.Get("anthropic-overflow")
	testutil.FailErr(t, "get overflow provider", err)

	deps := buildCI06PromptLoopDeps(prov)
	deps.Model.LLM = &ci06OverflowClient{provider: prov, model: "claude-opus-4-7"}
	histSvc := history.New(nil, nil, nil, nil, nil, nil, nil, nil)
	var fitCalls atomic.Int64
	var fit2InHadDroppable, fit2OutHadDroppable atomic.Bool
	hasMarker := func(msgs []api.Message, marker string) bool {
		for _, m := range msgs {
			if strings.Contains(m.Content, marker) {
				return true
			}
		}
		return false
	}
	deps.Model.FitRequest = func(ctx context.Context, s *api.Session, h []api.Message, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
		call := fitCalls.Add(1)
		window := 6000
		if call > 1 {
			// Smaller retry window (1200): even with minimum output reserve, the
			// ~1100-token surviving droppable history (u-old-2) exceeds available
			// input capacity while both history entries fit in the 6000-token window
			// on attempt 1 and u-old-2 survives recoverFromContextOverflow.
			window = 1200
			if hasMarker(req.Messages, "a10-droppable-history-marker-2026") || hasMarker(h, "a10-droppable-history-marker-2026") {
				fit2InHadDroppable.Store(true)
			}
		}
		fitted, fitErr := histSvc.FitRequest(ctx, s, h, req, ci01BudgetFunc(func(_ context.Context, _ string, candidate modelcall.CompletionRequest) modelcall.RequestBudget {
			inputTokens := 16
			for _, m := range candidate.Messages {
				inputTokens += max(1, len(m.Content)/4)
			}
			return modelcall.RequestBudget{Window: window, Input: inputTokens, Output: 1024, Headroom: 512}
		}), nil)
		if call > 1 && fitErr == nil && hasMarker(fitted.Messages, "a10-droppable-history-marker-2026") {
			fit2OutHadDroppable.Store(true)
		}
		return fitted, fitErr
	}

	beforeWarm := scanCalls.Load()
	// Two-tier history: u-old-1 (~1920 tokens) is compacted by recoverFromContextOverflow
	// (maxTokens ≈ beforeTokens/2 ≈ 1530), leaving u-old-2 (~1100 tokens) to enter
	// FitRequest call #2 where Window 1200 forces FitRequest itself to drop it.
	compactedOld := "a10-compacted-history-marker-2026 " + strings.Repeat("older-compacted-context ", 320)
	droppable := "a10-droppable-history-marker-2026 " + strings.Repeat("padding-context-entry ", 200)
	_, err = promptloop.NewPromptLoop(deps).Run(t.Context(), promptloop.PromptRunInput{
		SessionID: sess.ID, Session: sess, TurnID: "turn-a10-overflow-retry", AttemptID: "att-1",
		History: []api.Message{
			{ID: "u-old-1", Role: api.MessageRoleUser, Content: compactedOld},
			{ID: "a-old-1", Role: api.MessageRoleAssistant, Content: "Earlier assistant acknowledgement one."},
			{ID: "u-old-2", Role: api.MessageRoleUser, Content: droppable},
			{ID: "a-old-2", Role: api.MessageRoleAssistant, Content: "Earlier assistant acknowledgement two."},
			{ID: "u-ovf", Role: api.MessageRoleUser, Content: "a10-allow-retry-2026 synthetic-value-a-9901 a10-retry-rot-3344"},
		},
		ProfileID: "explore_readonly",
		ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: sess.ID}},
	})
	testutil.FailErr(t, "post-fit provider overflow retry turn", err)
	rotErrMu.Lock()
	gotRotErr := rotErr
	rotErrMu.Unlock()
	testutil.FailErr(t, "rotate nested candidate between overflow attempts", gotRotErr)
	if fitCalls.Load() != 2 {
		t.Fatalf("expected 2 FitRequest calls across overflow retry, got %d", fitCalls.Load())
	}
	if !fit2InHadDroppable.Load() || fit2OutHadDroppable.Load() {
		t.Fatalf("second FitRequest did not drop the old history marker: inHad=%v outHad=%v", fit2InHadDroppable.Load(), fit2OutHadDroppable.Load())
	}
	bodies := overflowRec.snapshot()
	if len(bodies) != 2 {
		t.Fatalf("overflow recorder received %d attempts, want 2", len(bodies))
	}
	// Attempt 1 predates rotation: droppable history AND prospective secret MUST be visible,
	// while the already-active secret is redacted.
	assertCI06A10BodyScreened(t, "overflow-attempt-1", bodies[0], "a10-allow-retry-2026", "synthetic-value-a-9901")
	if !strings.Contains(bodies[0], "a10-droppable-history-marker-2026") {
		t.Fatalf("overflow-attempt-1 missing droppable history marker before refit (body_len=%d)", len(bodies[0]))
	}
	if !strings.Contains(bodies[0], "a10-retry-rot-3344") {
		t.Fatalf("overflow-attempt-1 missing prospective secret before rotation (body_len=%d)", len(bodies[0]))
	}
	// Attempt 2 post-refit & post-rotation: droppable history MUST be absent, retained user marker
	// MUST survive, and the newly rotated secret MUST now be redacted.
	assertCI06A10BodyScreened(t, "overflow-attempt-2", bodies[1], "a10-allow-retry-2026", "a10-retry-rot-3344")
	if strings.Contains(bodies[1], "a10-droppable-history-marker-2026") {
		t.Fatalf("overflow-attempt-2 retained droppable history marker after smaller-window refit (body_len=%d)", len(bodies[1]))
	}
	if scanCalls.Load() <= beforeWarm {
		t.Fatalf("expected rotated candidate scan between overflow attempts, scans stayed at %d", scanCalls.Load())
	}
}

func runCI06A10FallbackWorkerAndTitleControls(
	t *testing.T,
	files *credentialFiles,
	root string,
	sess *api.Session,
	scanCalls *atomic.Int64,
) {
	t.Helper()
	primaryRec := startCI06A10AnthropicRecorder(t, nil)
	fallbackRec := startCI06A10AnthropicRecorder(t, nil)
	titleRec := startCI06A10AnthropicRecorder(t, nil)
	endpoints := map[string]string{
		"anthropic-primary":  primaryRec.srv.URL,
		"anthropic-fallback": fallbackRec.srv.URL,
		"anthropic-title":    titleRec.srv.URL,
	}
	reg := buildCI06A10ScreenedRegistry(t, endpoints, files, nil)
	var denials atomic.Int64
	withholdReg := buildCI06A10ScreenedRegistry(t, endpoints, files, func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
		denials.Add(1)
		return secretmatch.Resolution{Decision: secretmatch.Withhold}, nil
	})

	// 1. Dynamic RoutingClient transition: attempt 1 -> primary, then rotate and transition -> fallback.
	var routeFallback atomic.Bool
	dynClient := llm.NewRoutingClient(reg, nil, nil, nil, nil, nil, func(context.Context) (*llm.ModelSelection, error) {
		if routeFallback.Load() {
			return &llm.ModelSelection{ProviderID: "anthropic-fallback", Model: "claude-opus-4-7", Fallback: true}, nil
		}
		return &llm.ModelSelection{ProviderID: "anthropic-primary", Model: "claude-opus-4-7", Fallback: false}, nil
	})
	beforeWarm := scanCalls.Load()
	c1, err := dynClient.Complete(t.Context(), modelcall.CompletionRequest{
		Model:    "claude-opus-4-7",
		Debug:    modelcall.RequestDebug{ProjectID: "proj-1", SessionID: sess.ID, RootSessionID: sess.ID, Purpose: "coordinator_primary"},
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "a10-allow-primary-2026 synthetic-value-b-9901"}},
	})
	testutil.FailErr(t, "primary complete", err)
	if c1.Fallback || len(primaryRec.snapshot()) != 1 || len(fallbackRec.snapshot()) != 0 {
		t.Fatalf("unexpected primary routing: fallback=%v primary=%d fallbackRec=%d", c1.Fallback, len(primaryRec.snapshot()), len(fallbackRec.snapshot()))
	}
	if scanCalls.Load() != beforeWarm {
		t.Fatalf("warm primary send added discovery walks: %d -> %d", beforeWarm, scanCalls.Load())
	}
	assertCI06A10BodyScreened(t, "primary-warm", primaryRec.snapshot()[0], "a10-allow-primary-2026", "synthetic-value-b-9901")

	rotateCI06A10Candidate(t, root, "worktrees/b/deep/.env", "a10-fallback-rot-4455")
	routeFallback.Store(true)
	c2, err := dynClient.Complete(t.Context(), modelcall.CompletionRequest{
		Model:    "claude-opus-4-7",
		Debug:    modelcall.RequestDebug{ProjectID: "proj-1", SessionID: sess.ID, RootSessionID: sess.ID, Purpose: "coordinator_fallback"},
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "a10-allow-fallback-2026 a10-fallback-rot-4455"}},
	})
	testutil.FailErr(t, "fallback complete", err)
	if !c2.Fallback || len(primaryRec.snapshot()) != 1 || len(fallbackRec.snapshot()) != 1 {
		t.Fatalf("recipient transition failed: fallback=%v primary=%d fallbackRec=%d", c2.Fallback, len(primaryRec.snapshot()), len(fallbackRec.snapshot()))
	}
	assertCI06A10BodyScreened(t, "recipient-fallback", fallbackRec.snapshot()[0], "a10-allow-fallback-2026", "a10-fallback-rot-4455")

	fbWithhold := llm.NewRoutingClient(withholdReg, nil, nil, nil, nil, nil, func(context.Context) (*llm.ModelSelection, error) {
		return &llm.ModelSelection{ProviderID: "anthropic-fallback", Model: "claude-opus-4-7", Fallback: true}, nil
	})
	if _, err := fbWithhold.Complete(t.Context(), modelcall.CompletionRequest{
		Model:    "claude-opus-4-7",
		Debug:    modelcall.RequestDebug{ProjectID: "proj-1", SessionID: sess.ID, RootSessionID: sess.ID, Purpose: "coordinator_fallback_withhold"},
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "a10-fallback-rot-4455"}},
	}); !errors.Is(err, llm.ErrModelRequestSecretWithheld) || len(fallbackRec.snapshot()) != 1 || len(primaryRec.snapshot()) != 1 {
		t.Fatalf("fallback withhold failed to block dispatch: error type=%T count=%d", err, len(fallbackRec.snapshot()))
	}

	// 2. Production worker session through PromptLoop (ParentSessionID != "").
	workerProv, err := reg.Get("anthropic-fallback")
	testutil.FailErr(t, "get worker provider", err)
	workerSess := &api.Session{
		ID: "sess-a10-worker", ParentSessionID: sess.ID, ProjectID: "proj-1",
		WorkspacePath: root, WorkspaceRootID: "r1", Posture: api.SessionPostureBuild,
	}
	beforeWorkerWarm := scanCalls.Load()
	_, err = promptloop.NewPromptLoop(buildCI06PromptLoopDeps(workerProv)).Run(t.Context(), promptloop.PromptRunInput{
		SessionID: workerSess.ID, Session: workerSess, TurnID: "turn-a10-worker-warm", AttemptID: "att-w1",
		History:   []api.Message{{ID: "uw1", Role: api.MessageRoleUser, Content: "a10-allow-worker-warm-2026 a10-fallback-rot-4455"}},
		ProfileID: "explore_readonly",
		ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: workerSess.ID}},
	})
	testutil.FailErr(t, "warm worker turn", err)
	if scanCalls.Load() != beforeWorkerWarm {
		t.Fatalf("warm worker turn added discovery walks: %d -> %d", beforeWorkerWarm, scanCalls.Load())
	}
	fbBodies := fallbackRec.snapshot()
	if len(fbBodies) != 2 {
		t.Fatalf("fallback recorder count after warm worker = %d, want 2", len(fbBodies))
	}
	assertCI06A10BodyScreened(t, "worker-warm", fbBodies[1], "a10-allow-worker-warm-2026", "a10-fallback-rot-4455")

	rotateCI06A10Candidate(t, root, "worktrees/c/deep/.env", "a10-worker-rot-5566")
	_, err = promptloop.NewPromptLoop(buildCI06PromptLoopDeps(workerProv)).Run(t.Context(), promptloop.PromptRunInput{
		SessionID: workerSess.ID, Session: workerSess, TurnID: "turn-a10-worker-rot", AttemptID: "att-w2",
		History:   []api.Message{{ID: "uw2", Role: api.MessageRoleUser, Content: "a10-allow-worker-rot-2026 a10-worker-rot-5566"}},
		ProfileID: "explore_readonly",
		ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: workerSess.ID}},
	})
	testutil.FailErr(t, "rotated worker turn", err)
	fbBodies = fallbackRec.snapshot()
	if len(fbBodies) != 3 {
		t.Fatalf("fallback recorder count after rotated worker = %d, want 3", len(fbBodies))
	}
	assertCI06A10BodyScreened(t, "worker-rotated", fbBodies[2], "a10-allow-worker-rot-2026", "a10-worker-rot-5566")

	deniedWorker, err := withholdReg.Get("anthropic-fallback")
	testutil.FailErr(t, "get worker withhold provider", err)
	beforeDenials, beforeScans := denials.Load(), scanCalls.Load()
	result, err := promptloop.NewPromptLoop(buildCI06PromptLoopDeps(deniedWorker)).Run(t.Context(), promptloop.PromptRunInput{
		SessionID: workerSess.ID, Session: workerSess, TurnID: "turn-a10-worker-deny", AttemptID: "att-w3",
		History:   []api.Message{{ID: "uw3", Role: api.MessageRoleUser, Content: "a10-worker-rot-5566"}},
		ProfileID: "explore_readonly",
		ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: workerSess.ID}},
	})
	// The prompt loop retries a withheld turn once, then ends without an answer.
	if err != nil || result == nil || result.LastAssistantID != "" || denials.Load()-beforeDenials != 2 || len(fallbackRec.snapshot()) != 3 || scanCalls.Load() != beforeScans {
		t.Fatalf("worker refusal did not stop a warm retry cleanly: denials=%d writes=%d extra scans=%d error type=%T", denials.Load()-beforeDenials, len(fallbackRec.snapshot())-3, scanCalls.Load()-beforeScans, err)
	}

	// 3. Dedicated title utility with its own fresh rotation before admission + withhold control.
	rotateCI06A10Candidate(t, root, "build/.env", "a10-title-rot-6677")
	titleProv, err := reg.Get("anthropic-title")
	testutil.FailErr(t, "get title provider", err)
	titleCtx, titleID := observability.WithIndependentCall(t.Context(), observability.CallRoleUtility, "session_title", sess.ID)
	_, err = titleProv.Complete(titleCtx, modelcall.CompletionRequest{
		Model:    "claude-opus-4-7",
		Debug:    modelcall.RequestDebug{ProjectID: "proj-1", SessionID: sess.ID, RootSessionID: sess.ID, CallID: titleID.CallID, Purpose: "session_title"},
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "a10-allow-title-rot-2026 a10-title-rot-6677"}},
	})
	testutil.FailErr(t, "rotated title utility complete", err)
	titleBodies := titleRec.snapshot()
	if len(titleBodies) != 1 {
		t.Fatalf("title recorder count = %d, want 1", len(titleBodies))
	}
	assertCI06A10BodyScreened(t, "title-rotated", titleBodies[0], "a10-allow-title-rot-2026", "a10-title-rot-6677")

	titleWithhold, err := withholdReg.Get("anthropic-title")
	testutil.FailErr(t, "get title withhold provider", err)
	if _, err := titleWithhold.Complete(titleCtx, modelcall.CompletionRequest{
		Model:    "claude-opus-4-7",
		Debug:    modelcall.RequestDebug{ProjectID: "proj-1", SessionID: sess.ID, RootSessionID: sess.ID, CallID: titleID.CallID, Purpose: "session_title"},
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "a10-title-rot-6677"}},
	}); !errors.Is(err, llm.ErrModelRequestSecretWithheld) || len(titleRec.snapshot()) != 1 {
		t.Fatalf("title withhold failed to block dispatch: error type=%T count=%d", err, len(titleRec.snapshot()))
	}
}

func runCI06A10CommandAndTerminalControls(
	t *testing.T,
	files *credentialFiles,
	root string,
	scanCalls *atomic.Int64,
	setCoverage func(repochange.CredentialWatchCoverage),
) {
	t.Helper()
	var cmdRan, termRan atomic.Int64
	var entrySawRotated, commandSawRotated atomic.Bool
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register command tool", reg.Register("command", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		if activeCredentialSecrets(files, "proj-1")["a10-command-rot-8899"] {
			commandSawRotated.Store(true)
		}
		cmdRan.Add(1)
		return "command-ok", nil
	}))
	testutil.FailErr(t, "register terminal_open tool", reg.Register("terminal_open", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		if activeCredentialSecrets(files, "proj-1")["a10-term-rot-7788"] {
			entrySawRotated.Store(true)
		}
		termRan.Add(1)
		return "terminal-open-ok", nil
	}))
	exec := toolexecution.NewExecutor(nil, reg, "")
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "sess-a10-tools", ToolCallID: "tc-1"},
		Effects:  tools.InvocationEffects{CredentialFiles: files},
	}

	// Warm command and terminal_open on unchanged root add zero discovery walks.
	beforeWarm := scanCalls.Load()
	out, err := exec.Invoke(t.Context(), "command", map[string]any{"command": "echo ok"}, tc)
	testutil.FailErr(t, "warm command invoke", err)
	if out != "command-ok" || cmdRan.Load() != 1 {
		t.Fatalf("warm command invoke out=%q ran=%d", out, cmdRan.Load())
	}
	out, err = exec.Invoke(t.Context(), "terminal_open", map[string]any{"command": "sh"}, tc)
	testutil.FailErr(t, "warm terminal_open invoke", err)
	if out != "terminal-open-ok" || termRan.Load() != 1 {
		t.Fatalf("warm terminal_open invoke out=%q ran=%d", out, termRan.Load())
	}
	if got := scanCalls.Load(); got != beforeWarm {
		t.Fatalf("warm command/terminal_open added discovery walks: %d -> %d", beforeWarm, got)
	}

	rotateCI06A10Candidate(t, root, "build/.env", "a10-command-rot-8899")
	out, err = exec.Invoke(t.Context(), "command", map[string]any{"command": "echo ok"}, tc)
	testutil.FailErr(t, "post-rotation command", err)
	if out != "command-ok" || cmdRan.Load() != 2 || !commandSawRotated.Load() {
		t.Fatal("command handler entered without the new evidence")
	}

	// Rotated build/.env MUST be active AT terminal_open handler entry.
	rotateCI06A10Candidate(t, root, "build/.env", "a10-term-rot-7788")
	out, err = exec.Invoke(t.Context(), "terminal_open", map[string]any{"command": "sh"}, tc)
	testutil.FailErr(t, "post-rotation terminal_open invoke", err)
	if out != "terminal-open-ok" || termRan.Load() != 2 || !entrySawRotated.Load() {
		t.Fatalf("terminal_open entered before rotated evidence settled: out=%q ran=%d sawRotated=%v", out, termRan.Load(), entrySawRotated.Load())
	}

	// Definite unresolved coverage failure fails closed with OutboundSecretScreenFailedCode and zero handler entries.
	setCoverage(repochange.CredentialWatchCoverage{
		Root: root, Watching: false, Registered: false, Complete: false, RegistrationFailed: true, LossEpoch: 5, Incarnation: 99,
	})
	for _, call := range []struct {
		name string
		args map[string]any
	}{
		{name: "command", args: map[string]any{"command": "echo blocked"}},
		{name: "terminal_open", args: map[string]any{"command": "sh"}},
	} {
		_, err := exec.Invoke(t.Context(), call.name, call.args, tc)
		var rej *toolrejection.ToolReject
		if !errors.As(err, &rej) || rej.Code != toolrejection.OutboundSecretScreenFailedCode {
			t.Fatalf("%s did not reject with %s: err=%v", call.name, toolrejection.OutboundSecretScreenFailedCode, err)
		}
	}
	if cmdRan.Load() != 2 || termRan.Load() != 2 {
		t.Fatalf("refused tool entered handler despite failed admission: cmd=%d term=%d", cmdRan.Load(), termRan.Load())
	}
}

func assertCI06A10NoLeakage(t *testing.T, logs *ci01LogCapture, steps []credentialStepRecord, forbidden ...string) {
	t.Helper()
	recs := logs.records(t)
	if len(recs) == 0 || len(steps) == 0 {
		t.Fatalf("expected non-empty telemetry before leakage check: logs=%d steps=%d", len(recs), len(steps))
	}
	for _, rec := range recs {
		raw, err := json.Marshal(rec)
		testutil.FailErr(t, "serialize structured log", err)
		s := string(raw)
		for _, bad := range forbidden {
			if strings.Contains(s, bad) {
				t.Fatalf("structured log leaked forbidden value (len=%d)", len(s))
			}
		}
	}
	for _, step := range steps {
		raw, err := json.Marshal(step)
		testutil.FailErr(t, "serialize step telemetry", err)
		s := string(raw)
		for _, bad := range forbidden {
			if strings.Contains(s, bad) {
				t.Fatalf("step telemetry record leaked forbidden value (len=%d)", len(s))
			}
		}
	}
}

func TestCI06A10RetryFallbackWorkerTitleAndTerminalConsumers(t *testing.T) {
	repochangetest.Acquire(t)
	logs := captureRedactedLogs(t)
	files := credentialFilesFixture(t)
	files.index.register = func(context.Context, string) func() { return func() {} }
	root := gitrepo.CanonicalDir(attachCredentialRoot(t, files))
	buildEightDirFixture(t, root)
	// Seed build/.env before baseline so title and terminal controls rotate an existing fixture path.
	testutil.FailErr(t, "mkdir build", os.MkdirAll(filepath.Join(root, "build"), 0o755))
	testutil.FailErr(t, "seed build/.env", os.WriteFile(filepath.Join(root, "build", ".env"), []byte("TOKEN=a10-build-init-1122\n"), 0o600))

	var covMu sync.Mutex
	curCov := repochange.CredentialWatchCoverage{Root: root, Watching: true, Registered: true, Complete: true, Incarnation: 1}
	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		covMu.Lock()
		defer covMu.Unlock()
		return curCov
	}
	setCoverage := func(next repochange.CredentialWatchCoverage) {
		covMu.Lock()
		curCov = next
		covMu.Unlock()
	}

	var scanCalls atomic.Int64
	var stepMu sync.Mutex
	var stepRecords []credentialStepRecord
	files.index.onScan = func(_, _ string) { scanCalls.Add(1) }
	files.index.onStep = func(rec credentialStepRecord) {
		stepMu.Lock()
		stepRecords = append(stepRecords, rec)
		stepMu.Unlock()
	}
	files.startCredentialIndex()
	t.Cleanup(func() {
		testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background()))
	})

	testutil.FailErr(t, "initial warm await", awaitCredentials(t.Context(), files))
	sess := &api.Session{
		ID: "sess-a10-main", ProjectID: "proj-1", WorkspacePath: root, WorkspaceRootID: "r1", Posture: api.SessionPostureBuild,
	}

	runCI06A10OverflowRetryControl(t, files, root, sess, &scanCalls)

	// Start diagnostic capture after the intentionally visible pre-rotation
	// request. Every value below is protected by the time it is sent again.
	captureDir := t.TempDir()
	t.Setenv("LYCAON_LLM_DEBUG", "1")
	t.Setenv("LYCAON_LLM_DEBUG_FILE", filepath.Join(captureDir, "requests.jsonl"))
	observability.CloseLLMDebug()
	t.Cleanup(observability.CloseLLMDebug)
	runCI06A10FallbackWorkerAndTitleControls(t, files, root, sess, &scanCalls)
	runCI06A10CommandAndTerminalControls(t, files, root, &scanCalls, setCoverage)

	stepMu.Lock()
	gotSteps := append([]credentialStepRecord(nil), stepRecords...)
	stepMu.Unlock()
	forbidden := []string{
		"synthetic-value-a-9901", "synthetic-value-b-9901", "synthetic-value-c-9901", "a10-build-init-1122", "a10-command-rot-8899",
		"a10-retry-rot-3344", "a10-fallback-rot-4455", "a10-worker-rot-5566",
		"a10-title-rot-6677", "a10-term-rot-7788", root,
	}
	assertCI06A10NoLeakage(t, logs, gotSteps, forbidden...)
	observability.CloseLLMDebug()
	assertCI06A10Artifacts(t, captureDir, forbidden)
}

func assertCI06A10Artifacts(t *testing.T, dir string, forbidden []string) {
	t.Helper()
	files, err := os.ReadDir(dir)
	testutil.FailErr(t, "list diagnostic captures", err)
	required := map[string]bool{"requests.jsonl": true, "sessions.jsonl": true}
	for _, file := range files {
		data, err := os.ReadFile(filepath.Join(dir, file.Name()))
		testutil.FailErr(t, "read diagnostic capture", err)
		raw := string(data)
		for _, bad := range forbidden {
			if strings.Contains(raw, bad) {
				t.Fatal("diagnostic capture leaked credential or workspace identity")
			}
		}
		if required[file.Name()] {
			if strings.TrimSpace(raw) == "" {
				t.Fatal("diagnostic capture was empty")
			}
			for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
				if !json.Valid([]byte(line)) {
					t.Fatal("malformed diagnostic capture")
				}
			}
			delete(required, file.Name())
		}
		if file.Name() == "requests.jsonl" {
			for _, marker := range []string{"a10-allow-primary-2026", "a10-allow-fallback-2026", "a10-allow-worker-rot-2026", "a10-allow-title-rot-2026"} {
				if !strings.Contains(raw, marker) {
					t.Fatalf("missing allowed marker %q from provider capture", marker)
				}
			}
		}
	}
	if len(required) > 0 {
		t.Fatal("missing provider or session diagnostic capture")
	}
}
