package promptcache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
	"github.com/lycaon/lycaon/test/wiring"
	"gopkg.in/yaml.v3"
)

type yamlAllowanceFile struct {
	Cells map[string]yamlCellAllowance `yaml:"cells"`
}

type yamlCellAllowance struct {
	WorkloadID                string   `yaml:"workload_id"`
	WindowCellID              string   `yaml:"window_cell_id"`
	WindowSource              string   `yaml:"window_source"`
	PhysicalWindowTokens      int      `yaml:"physical_window_tokens"`
	EffectiveLiveBudgetTokens int      `yaml:"effective_live_budget_tokens"`
	AllowedRoutes             []string `yaml:"allowed_routes"`
	ExpectedCoordinatorSends  int      `yaml:"expected_coordinator_sends"`
	MaxInputTokensPerSend     int      `yaml:"max_input_tokens_per_send"`
	MinRecallHandles          int      `yaml:"min_recall_handles"`
	MinCacheReadTokens        int      `yaml:"min_cache_read_tokens"`
}

func loadYAMLCellAllowance(t *testing.T, cellKey string) yamlCellAllowance {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "allowances.yaml"))
	testutil.FailErr(t, "read testdata/allowances.yaml", err)
	var doc yamlAllowanceFile
	testutil.FailErr(t, "decode testdata/allowances.yaml", yaml.Unmarshal(raw, &doc))
	cell, ok := doc.Cells[cellKey]
	if !ok {
		t.Fatalf("cell %q missing from testdata/allowances.yaml", cellKey)
	}
	if cell.ExpectedCoordinatorSends <= 0 || cell.MaxInputTokensPerSend <= 0 || len(cell.AllowedRoutes) == 0 {
		t.Fatalf("cell %q has incomplete allowance definition: %+v", cellKey, cell)
	}
	return cell
}

type staticCompactionSource struct {
	cfg compaction.CompactionConfig
}

func (s staticCompactionSource) Config() compaction.CompactionConfig { return s.cfg }

func formatSanitizedWireViolations(res *promptcachesim.SimResult) string {
	if res == nil || len(res.Violations) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(res.Violations))
	for _, v := range res.Violations {
		parts = append(parts, fmt.Sprintf("%s@pos=%d(blocking=%t)", v.Code, v.Position, v.Blocking))
	}
	return strings.Join(parts, ",")
}

func pc03OpenAIResidency() promptcachesim.ResidencyScenario {
	return promptcachesim.ResidencyScenario{
		Name:            "openai_automatic_warm",
		AffinityMode:    "session_key",
		ColdAfter:       10 * time.Minute,
		BlockSizeTokens: 128,
		EvictionPolicy:  "lru",
		ReplicaCount:    1,
	}
}

// simulateAnthropicWireStrict enforces the simulator's blocking wire rules
// unconditionally (AllowTopLevelVolatileTail=false), validates the resolved
// routeID and parsed wire model against the declared cell BEFORE simulation,
// and scopes cache residency to the actual (actualRouteID, parsed.Model) namespace.
func simulateAnthropicWireStrict(
	sim *promptcachesim.Simulator,
	raw []byte,
	claudeProf promptcachesim.ResolvedProfile,
	counter promptcachesim.UnitCounter,
	opts promptcachesim.ParseOptions,
	actualRouteID, expectedRouteID, expectedModel string,
) (*promptcachesim.SimResult, error) {
	actualRouteID = strings.TrimSpace(actualRouteID)
	if actualRouteID == "" {
		return nil, fmt.Errorf("missing resolved route_id before anthropic simulation")
	}
	if expectedRouteID != "" && actualRouteID != expectedRouteID {
		return nil, fmt.Errorf("route mismatch before anthropic simulation: got %q, want %q", actualRouteID, expectedRouteID)
	}
	parsed, pErr := promptcachesim.ParseAnthropicRequest(raw, claudeProf, counter, opts)
	if pErr != nil {
		return nil, fmt.Errorf("parse anthropic: %w", pErr)
	}
	if expectedModel != "" && parsed.Model != expectedModel {
		return nil, fmt.Errorf("model mismatch before anthropic simulation: got %q, want %q", parsed.Model, expectedModel)
	}
	res, err := sim.Simulate(promptcachesim.SimRequest{
		Profile:   claudeProf,
		Namespace: promptcachesim.Namespace{RouteID: actualRouteID, Model: parsed.Model},
		Counter:   counter,
		Parsed:    parsed,
	})
	if err != nil {
		return res, fmt.Errorf("sim error [%s]: %w", formatSanitizedWireViolations(res), err)
	}
	return res, nil
}

// simulateOpenAIWireStrict validates the resolved routeID and parsed wire model
// against the declared cell BEFORE simulation and scopes cache residency to the
// actual (actualRouteID, parsed.Model) namespace.
func simulateOpenAIWireStrict(
	sim *promptcachesim.Simulator,
	raw []byte,
	headers http.Header,
	oaiProf promptcachesim.ResolvedProfile,
	counter promptcachesim.UnitCounter,
	actualRouteID, expectedRouteID, expectedModel string,
) (*promptcachesim.SimResult, error) {
	actualRouteID = strings.TrimSpace(actualRouteID)
	if actualRouteID == "" {
		return nil, fmt.Errorf("missing resolved route_id before openai simulation")
	}
	if expectedRouteID != "" && actualRouteID != expectedRouteID {
		return nil, fmt.Errorf("route mismatch before openai simulation: got %q, want %q", actualRouteID, expectedRouteID)
	}
	cleanHeaders := headers.Clone()
	cleanHeaders.Del(hdrLogicalID)
	cleanHeaders.Del(hdrProducer)
	cleanHeaders.Del(hdrStepIndex)
	cleanHeaders.Del(hdrRouteID)
	cleanHeaders.Del("Authorization")
	parsed, pErr := promptcachesim.ParseOpenAIRequest(raw, cleanHeaders, oaiProf, counter, promptcachesim.ParseOptions{})
	if pErr != nil {
		return nil, fmt.Errorf("parse openai: %w", pErr)
	}
	if expectedModel != "" && parsed.Model != expectedModel {
		return nil, fmt.Errorf("model mismatch before openai simulation: got %q, want %q", parsed.Model, expectedModel)
	}
	res, err := sim.Simulate(promptcachesim.SimRequest{
		Profile:   oaiProf,
		Namespace: promptcachesim.Namespace{RouteID: actualRouteID, Model: parsed.Model},
		Counter:   counter,
		Parsed:    parsed,
	})
	if err != nil {
		return res, fmt.Errorf("sim error [%s]: %w", formatSanitizedWireViolations(res), err)
	}
	return res, nil
}

func writeOpenAIToolOrTextResponse(w http.ResponseWriter, rawReq []byte, id string, res *promptcachesim.SimResult, toolID, toolName string, toolArgs map[string]any, text string) {
	isStream := strings.Contains(string(rawReq), `"stream":true`)
	usage := map[string]any{
		"prompt_tokens":     res.Bins.TotalInput,
		"completion_tokens": 24,
		"prompt_tokens_details": map[string]any{
			"cached_tokens": res.Bins.Read,
		},
	}
	finishReason := "stop"
	if isStream {
		w.Header().Set("content-type", "text/event-stream")
		delta := map[string]any{"role": "assistant"}
		if toolName != "" {
			rawArgs, _ := json.Marshal(toolArgs)
			delta["tool_calls"] = []map[string]any{{
				"index": 0,
				"id":    toolID,
				"type":  "function",
				"function": map[string]any{
					"name":      toolName,
					"arguments": string(rawArgs),
				},
			}}
			finishReason = "tool_calls"
		} else {
			delta["content"] = text
		}
		frame, _ := json.Marshal(map[string]any{
			"id": id,
			"choices": []map[string]any{{
				"index":         0,
				"delta":         delta,
				"finish_reason": finishReason,
			}},
			"usage": usage,
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", frame)
		return
	}
	w.Header().Set("content-type", "application/json")
	msg := map[string]any{"role": "assistant"}
	if toolName != "" {
		rawArgs, _ := json.Marshal(toolArgs)
		msg["content"] = ""
		msg["tool_calls"] = []map[string]any{{
			"id":   toolID,
			"type": "function",
			"function": map[string]any{
				"name":      toolName,
				"arguments": string(rawArgs),
			},
		}}
		finishReason = "tool_calls"
	} else {
		msg["content"] = text
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id": id,
		"choices": []map[string]any{{
			"index":         0,
			"message":       msg,
			"finish_reason": finishReason,
		}},
		"usage": usage,
	})
}

type wireCorrelation struct {
	logicalID string
	producer  modelcall.SessionProducerKind
	step      int
	routeID   string
	sessionID string
}

type wireCorrelationCtxKey struct{}

const (
	corrTokenPrefix    = "pc03-corr|"
	hdrTestCorrelation = "X-PC-Test-Correlation"
)

func withWireCorrelation(ctx context.Context, corr wireCorrelation) context.Context {
	return context.WithValue(ctx, wireCorrelationCtxKey{}, corr)
}

func correlationTokenFromContext(ctx context.Context) (string, error) {
	corr, ok := ctx.Value(wireCorrelationCtxKey{}).(wireCorrelation)
	if !ok || corr.logicalID == "" || corr.producer == "" {
		return "", fmt.Errorf("missing per-request wire correlation in context")
	}
	return fmt.Sprintf("%s%s|%s|%d|%s|%s", corrTokenPrefix, corr.logicalID, corr.producer, corr.step, corr.routeID, corr.sessionID), nil
}

// correlationRoundTripper attaches test-only correlation metadata on a
// loopback-only fixture header without touching real provider auth headers
// (x-api-key / Authorization).
type correlationRoundTripper struct {
	base http.RoundTripper
}

func (rt *correlationRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	host := ""
	if req.URL != nil {
		host = req.URL.Hostname()
	}
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return nil, fmt.Errorf("fail-closed isolation: refused non-loopback host %q", host)
	}
	clone := req.Clone(req.Context())
	if token, err := correlationTokenFromContext(req.Context()); err == nil {
		clone.Header.Set(hdrTestCorrelation, token)
	}
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

func extractRequestCorrelationWithSession(r *http.Request) (lid string, prod modelcall.SessionProducerKind, stepIdx int, routeID, sessionID string) {
	raw := ""
	if hdr := strings.TrimSpace(r.Header.Get(hdrTestCorrelation)); strings.HasPrefix(hdr, corrTokenPrefix) {
		raw = strings.TrimPrefix(hdr, corrTokenPrefix)
	} else if auth := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(auth, "Bearer "+corrTokenPrefix) {
		raw = strings.TrimPrefix(auth, "Bearer "+corrTokenPrefix)
	}
	if raw != "" {
		parts := strings.SplitN(raw, "|", 5)
		if len(parts) >= 3 {
			lid = parts[0]
			prod = modelcall.SessionProducerKind(parts[1])
			stepIdx, _ = strconv.Atoi(parts[2])
			if len(parts) >= 4 {
				routeID = parts[3]
			}
			if len(parts) == 5 {
				sessionID = parts[4]
			}
			return lid, prod, stepIdx, routeID, sessionID
		}
	}
	lid = r.Header.Get(hdrLogicalID)
	prod = modelcall.SessionProducerKind(r.Header.Get(hdrProducer))
	stepIdx, _ = strconv.Atoi(r.Header.Get(hdrStepIndex))
	routeID = strings.TrimSpace(r.Header.Get(hdrRouteID))
	return lid, prod, stepIdx, routeID, ""
}

func extractRequestCorrelation(r *http.Request) (lid string, prod modelcall.SessionProducerKind, stepIdx int, routeID string) {
	lid, prod, stepIdx, routeID, _ = extractRequestCorrelationWithSession(r)
	return lid, prod, stepIdx, routeID
}

// re04ScreenedLoopbackClient registers ONE stable per-cell provider eagerly on
// the host llm.Registry before session creation and planning on each boot with
// the cell's declared physical context window, correlates each concurrent
// request via context-bound bearer metadata without changing provider identity
// or rewriting req.Model, and rejects missing production ProducerKind or CallID
// fail-closed.
type re04ScreenedLoopbackClient struct {
	loopbackURL  string
	policy       providerprofile.PromptCachePolicy
	providerID   string
	modelID      string
	windowTokens int
	bootID       string
	registryFn   func() *llm.Registry
	seq          atomic.Int64

	decorated modelcall.Provider
	rawProv   *openaicompat.Provider
}

func (c *re04ScreenedLoopbackClient) CloseIdleConnections() {
	if c != nil && c.rawProv != nil {
		c.rawProv.CloseIdleConnections()
	}
}

// pc03CorrelatingProvider wraps the real openaicompat.Provider registered on
// LLMService.Registry so production RoutingClient -> Registry.StreamWithSelection
// -> decorateProvider dispatches carry strict ProducerKind/CallID validation
// and context-bound correlation headers without mutating req.Model.
type pc03CorrelatingProvider struct {
	*openaicompat.Provider
	routeID string
	bootID  string
	seq     *atomic.Int64
}

func (p *pc03CorrelatingProvider) attachCorrelation(ctx context.Context, req modelcall.CompletionRequest) (context.Context, error) {
	prodKind, err := resolveProductionProducerKind(ctx, req)
	if err != nil {
		return ctx, err
	}
	callID := strings.TrimSpace(req.Debug.CallID)
	if callID == "" {
		return ctx, fmt.Errorf("missing production dispatch CallID (producer=%s purpose=%q)", prodKind, req.Debug.Purpose)
	}
	step := int(p.seq.Add(1))
	bootPrefix := strings.TrimSpace(p.bootID)
	if bootPrefix == "" {
		bootPrefix = "boot1"
	}
	return withWireCorrelation(ctx, wireCorrelation{
		logicalID: bootPrefix + ":" + callID,
		producer:  prodKind,
		step:      step,
		routeID:   p.routeID,
		sessionID: strings.TrimSpace(req.Debug.SessionID),
	}), nil
}

func (p *pc03CorrelatingProvider) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	cctx, err := p.attachCorrelation(ctx, req)
	if err != nil {
		return nil, err
	}
	return p.Provider.Complete(cctx, req)
}

func (p *pc03CorrelatingProvider) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	cctx, err := p.attachCorrelation(ctx, req)
	if err != nil {
		return nil, err
	}
	return p.Provider.Stream(cctx, req)
}

// RegisterEager binds the stable per-cell route, declared physical window, and
// limits lookup onto the host BEFORE session creation and planning run, and
// clears LYCAON_LLM_MOCK/LYCAON_LLM_MANUAL so production RoutingClient routes
// through LLMService.Router -> Registry.StreamWithSelection -> pc03CorrelatingProvider.
func (c *re04ScreenedLoopbackClient) RegisterEager(t *testing.T, h *wiring.Harness, windowSource string, maxIterations int) {
	t.Helper()
	t.Setenv("LYCAON_LLM_MOCK", "")
	t.Setenv("LYCAON_LLM_MANUAL", "")
	if h.Sessions.Manager.Coordinator.Model.LLMService.UtilityCallsEnabled() {
		t.Fatal("fail-closed: RE04 host must be booted with wiring.WithUtilityCallsPolicy(llm.UtilityCallsDisabled)")
	}

	reg := c.registryFn()
	if reg == nil {
		t.Fatal("fail-closed: RE04 llm.Registry unavailable during eager route registration")
	}
	provID := strings.TrimSpace(c.providerID)
	if provID == "" {
		provID = "pc03-openai-route"
	}
	modelID := strings.TrimSpace(c.modelID)
	if modelID == "" {
		modelID = "gpt-5.4"
	}
	win := c.windowTokens
	if win <= 0 {
		win = 131072
	}
	op := openaicompat.New(provID, c.loopbackURL, "fixture-key", []modelinfo.Entry{{ID: modelID, ContextLength: win}}).
		WithPromptCache(c.policy).
		WithHTTPClient(&http.Client{Transport: &correlationRoundTripper{base: http.DefaultTransport}})
	wrapped := &pc03CorrelatingProvider{
		Provider: op,
		routeID:  provID,
		bootID:   c.bootID,
		seq:      &c.seq,
	}
	testutil.FailErr(t, "register stable loopback provider "+provID, reg.Register(wrapped))
	dec, err := reg.Get(provID)
	if err != nil {
		op.CloseIdleConnections()
		t.Fatalf("resolve stable loopback provider %s via Registry.Get: %v", provID, err)
	}
	c.providerID = provID
	c.modelID = modelID
	c.windowTokens = win
	c.rawProv = op
	c.decorated = dec
	t.Cleanup(c.CloseIdleConnections)

	if policyStore := h.Sessions.Manager.Coordinator.Model.LLMService.Policy; policyStore != nil {
		testutil.FailErr(t, "bind global model policy to loopback route", policyStore.PutGlobal(llm.ModelPolicy{
			Coordinator: llm.ModelRef{ProviderID: provID, Model: modelID},
			AgentPool: llm.AgentPool{
				Selection: llm.PoolSelectionFirst,
				Models:    []llm.ModelRef{{ProviderID: provID, Model: modelID}},
			},
		}))
	}

	compCfg := compaction.DefaultCompactionConfig()
	compCfg.WindowSource = windowSource
	compCfg.ModelContextWindow = win
	h.Sessions.Manager.Limits.SetMaxIterations(maxIterations)
	if windowSource == compaction.WindowSourceExplicit {
		h.Sessions.Manager.Limits.SetModelSources(nil, reg)
		h.Sessions.Manager.Limits.SetFallback(staticCompactionSource{cfg: compCfg})
	} else {
		h.Sessions.Manager.Limits.SetModelSources(h.Sessions.Manager.Coordinator.Model.LLMService.Policy, reg)
		h.Sessions.Manager.Limits.SetFallback(nil)
	}
}

// verifySessionAndPlannerBinding confirms that the production Registry physical
// window, the persisted session's (ProviderID, Model), and the effective planner
// window & WindowSource (computed independently from shipped YAML config) all
// agree with the eagerly registered cell route before any prompt is dispatched.
func verifySessionAndPlannerBinding(t *testing.T, ctx context.Context, h *wiring.Harness, sessID string, client *re04ScreenedLoopbackClient, windowSource string) *api.Session {
	t.Helper()
	cfgSnap, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)

	reg := h.Sessions.Manager.Coordinator.Model.LLMService.Registry
	if reg == nil {
		t.Fatal("host llm.Registry unavailable")
	}
	if gotPhys := reg.ContextLength(client.providerID, client.modelID); gotPhys != client.windowTokens {
		t.Fatalf("Registry.ContextLength(%q, %q) = %d, want declared physical window %d",
			client.providerID, client.modelID, gotPhys, client.windowTokens)
	}
	if gotBudget := reg.RequestBudget(ctx, client.providerID, modelcall.CompletionRequest{Model: client.modelID}); gotBudget.Err != nil || gotBudget.Window != client.windowTokens {
		t.Fatalf("Registry.RequestBudget(%q, %q) = (window=%d err=%v), want (%d, nil)",
			client.providerID, client.modelID, gotBudget.Window, gotBudget.Err, client.windowTokens)
	}

	persisted, err := h.Store.Sessions.Get(ctx, sessID)
	testutil.FailErr(t, "load persisted session", err)
	if persisted.ProviderID != client.providerID || persisted.Model != client.modelID {
		t.Fatalf("persisted session binding = (%q, %q), want (%q, %q)", persisted.ProviderID, persisted.Model, client.providerID, client.modelID)
	}

	gotCfg := h.Sessions.Manager.Limits.Compaction(ctx, persisted)
	wantSource := windowSource
	if wantSource == "" {
		wantSource = compaction.WindowSourceAuto
	}
	if gotCfg.WindowSource != wantSource {
		t.Fatalf("effective planner WindowSource = %q, want %q", gotCfg.WindowSource, wantSource)
	}
	wantWindow := client.windowTokens
	if wantSource == compaction.WindowSourceAuto {
		wantWindow = min(client.windowTokens*cfgSnap.LiveBudgetPct/100, cfgSnap.MaxLiveBudgetTokens)
	}
	if gotCfg.ModelContextWindow != wantWindow {
		t.Fatalf("effective planner window = %d (source=%q), want %d (declared=%d mode=%q)",
			gotCfg.ModelContextWindow, gotCfg.WindowSource, wantWindow, client.windowTokens, wantSource)
	}
	return persisted
}

// resolveProductionProducerKind requires an explicit registered production
// SessionProducerKind (either on req.Debug.ProducerKind or stamped on ctx).
// Missing or unknown kinds fail closed without guessing from Purpose or AgentType.
func resolveProductionProducerKind(ctx context.Context, req modelcall.CompletionRequest) (modelcall.SessionProducerKind, error) {
	kind := req.Debug.ProducerKind
	if kind == "" {
		kind = modelcall.SessionProducerKindFromContext(ctx)
	}
	if kind == "" {
		return "", fmt.Errorf("missing production SessionProducerKind (purpose=%q agent_type=%q)", req.Debug.Purpose, req.Debug.AgentType)
	}
	if _, ok := modelcall.LookupSessionProducer(kind); !ok {
		return "", fmt.Errorf("unknown production SessionProducerKind %q (purpose=%q agent_type=%q)", kind, req.Debug.Purpose, req.Debug.AgentType)
	}
	return kind, nil
}

func (c *re04ScreenedLoopbackClient) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if c.decorated == nil || c.providerID == "" {
		return nil, fmt.Errorf("fail-closed: loopback route must be eagerly registered before dispatch")
	}
	prodKind, err := resolveProductionProducerKind(ctx, req)
	if err != nil {
		return nil, err
	}
	callID := strings.TrimSpace(req.Debug.CallID)
	if callID == "" {
		return nil, fmt.Errorf("missing production dispatch CallID (producer=%s purpose=%q)", prodKind, req.Debug.Purpose)
	}
	step := int(c.seq.Add(1))
	bootPrefix := strings.TrimSpace(c.bootID)
	if bootPrefix == "" {
		bootPrefix = "boot1"
	}
	lid := bootPrefix + ":" + callID
	ctx = withWireCorrelation(ctx, wireCorrelation{
		logicalID: lid,
		producer:  prodKind,
		step:      step,
		routeID:   c.providerID,
	})
	return c.decorated.Complete(ctx, req)
}

func (c *re04ScreenedLoopbackClient) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	comp, err := c.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	ch := make(chan modelcall.StreamChunk, 1)
	ch <- modelcall.StreamChunk{
		Content:   comp.Content,
		ToolCalls: comp.ToolCalls,
		Usage:     comp.Usage,
		Done:      true,
	}
	close(ch)
	return ch, nil
}

// TestPC03StrictProductionProducerKindRejection proves that a missing or
// unknown SessionProducerKind is rejected without guessing from Purpose or
// AgentType, fails closed before emitting any wire request, and surfaces an
// explicit violation during wire reconciliation.
func TestPC03StrictProductionProducerKindRejection(t *testing.T) {
	// 1. Dropped ProducerKind must be rejected even when Purpose or AgentType is populated.
	droppedReq := modelcall.CompletionRequest{
		Model: "claude-sonnet-4-6",
		Debug: modelcall.RequestDebug{
			SessionID: "pc03-missing-kind",
			AgentType: "coordinator",
			Purpose:   "compaction",
		},
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hello"}},
	}
	if _, err := resolveProductionProducerKind(context.Background(), droppedReq); err == nil || !strings.Contains(err.Error(), "missing production SessionProducerKind") {
		t.Fatalf("expected missing SessionProducerKind rejection, got %v", err)
	}

	// 2. Unknown/unregistered ProducerKind must be rejected.
	unknownReq := droppedReq
	unknownReq.Debug.ProducerKind = modelcall.SessionProducerKind("unregistered_producer")
	if _, err := resolveProductionProducerKind(context.Background(), unknownReq); err == nil || !strings.Contains(err.Error(), "unknown production SessionProducerKind") {
		t.Fatalf("expected unknown SessionProducerKind rejection, got %v", err)
	}

	// 3. Complete must fail closed before sending any wire request when ProducerKind is dropped.
	var wireHits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wireHits.Add(1)
		http.Error(w, "should not be reached", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	var h *wiring.Harness
	client := &re04ScreenedLoopbackClient{
		loopbackURL: srv.URL,
		policy: providerprofile.PromptCachePolicy{
			Profile: "anthropic",
			Mode:    providerprofile.PromptCacheExplicitBreakpoints,
		},
		registryFn: func() *llm.Registry {
			if h == nil || h.Sessions == nil || h.Sessions.Manager == nil {
				return nil
			}
			return h.Sessions.Manager.Coordinator.Model.LLMService.Registry
		},
	}
	h = wiring.BuildForTest(t, wiring.WithLLMClient(client), wiring.WithUtilityCallsPolicy(llm.UtilityCallsDisabled))
	client.RegisterEager(t, h, compaction.WindowSourceAuto, 20)

	if _, err := client.Complete(context.Background(), droppedReq); err == nil || !strings.Contains(err.Error(), "missing production SessionProducerKind") {
		t.Fatalf("Complete must fail closed on dropped ProducerKind, got %v", err)
	}
	missingCallIDReq := droppedReq
	missingCallIDReq.Debug.ProducerKind = modelcall.ProducerCoordinator
	missingCallIDReq.Debug.CallID = ""
	if _, err := client.Complete(context.Background(), missingCallIDReq); err == nil || !strings.Contains(err.Error(), "missing production dispatch CallID") {
		t.Fatalf("Complete must fail closed on missing CallID, got %v", err)
	}
	if wireHits.Load() != 0 {
		t.Fatalf("expected 0 wire sends on dropped ProducerKind/CallID, got %d", wireHits.Load())
	}

	// 4. Dropped ProducerKind at the reconciliation boundary must fail with an explicit violation.
	smokeCell := loadYAMLCellAllowance(t, "re04-host-smoke")
	smokeManifest := AllowanceManifest{
		WorkloadID:   smokeCell.WorkloadID,
		WindowCellID: smokeCell.WindowCellID,
		SendInventory: []ProducerOccurrenceAllowance{{
			Kind:                  modelcall.ProducerCoordinator,
			ExpectedAttempts:      1,
			ExpectedSends:         1,
			MaxInputTokensPerSend: smokeCell.MaxInputTokensPerSend,
			BudgetSource:          "allowances.yaml",
		}},
	}
	rep := ReconcileObservedAttempts(smokeManifest, []ObservedWireAttempt{{
		TransportID:  "dropped-1",
		Route:        "/messages",
		ProducerKind: "",
		StepIndex:    1,
		BodyDigest:   "abc12345",
		InputTokens:  512,
		StatusCode:   http.StatusOK,
	}}, ReconcileOptions{AllowedRoutes: smokeCell.AllowedRoutes, EnforceExactCounts: true})
	joined := strings.Join(rep.Violations, "\n")
	if !strings.Contains(joined, "missing producer kind") {
		t.Fatalf("expected missing producer kind violation, got:\n%s", joined)
	}
}

// verifyOpenAIWireToolPairing independently decodes an outbound OpenAI-compat
// request's messages array and verifies that an assistant tool_call for
// expectedToolName is paired by exact wire ID with a role="tool" message whose
// content contains expectedAnchor.
func verifyOpenAIWireToolPairing(raw []byte, expectedToolName, expectedAnchor string) (string, bool) {
	var wire struct {
		Messages []struct {
			Role       string          `json:"role"`
			Content    json.RawMessage `json:"content"`
			ToolCallID string          `json:"tool_call_id"`
			ToolCalls  []struct {
				ID       string `json:"id"`
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return "", false
	}
	assistantIDs := make(map[string]bool)
	for _, msg := range wire.Messages {
		if msg.Role != "assistant" {
			continue
		}
		for _, tc := range msg.ToolCalls {
			if tc.Function.Name == expectedToolName && tc.ID != "" {
				assistantIDs[tc.ID] = true
			}
		}
	}
	for _, msg := range wire.Messages {
		if msg.Role != "tool" || !assistantIDs[msg.ToolCallID] {
			continue
		}
		var textContent string
		if err := json.Unmarshal(msg.Content, &textContent); err != nil {
			textContent = string(msg.Content)
		}
		if strings.Contains(textContent, expectedAnchor) {
			return msg.ToolCallID, true
		}
	}
	return "", false
}

// extractRecallToolTarget locates the latest assistant `recall` tool call in
// an outbound OpenAI-compat request, reads its exact paired role="tool" index
// response, and extracts the unambiguous tool entry's record_request
// (message_id, source_seq). Absent or ambiguous coordinates fail explicitly.
func extractRecallToolTarget(raw []byte) (string, int64, error) {
	var wire struct {
		Messages []struct {
			Role       string          `json:"role"`
			Content    json.RawMessage `json:"content"`
			ToolCallID string          `json:"tool_call_id"`
			ToolCalls  []struct {
				ID       string `json:"id"`
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return "", 0, fmt.Errorf("decode recall wire request: %w", err)
	}
	var recallCallID string
	for i := len(wire.Messages) - 1; i >= 0; i-- {
		if wire.Messages[i].Role != "assistant" {
			continue
		}
		for _, tc := range wire.Messages[i].ToolCalls {
			if tc.Function.Name == "recall" && tc.ID != "" {
				recallCallID = tc.ID
				break
			}
		}
		if recallCallID != "" {
			break
		}
	}
	if recallCallID == "" {
		return "", 0, fmt.Errorf("no prior assistant recall tool call found on wire")
	}
	var pairedContent string
	foundPaired := false
	for i := len(wire.Messages) - 1; i >= 0; i-- {
		m := wire.Messages[i]
		if m.Role != "tool" || m.ToolCallID != recallCallID {
			continue
		}
		if err := json.Unmarshal(m.Content, &pairedContent); err != nil {
			pairedContent = string(m.Content)
		}
		foundPaired = true
		break
	}
	if !foundPaired {
		return "", 0, fmt.Errorf("no paired role=tool result for recall call_id %q", recallCallID)
	}
	start := strings.Index(pairedContent, "{")
	if start < 0 {
		return "", 0, fmt.Errorf("paired recall result for %q has no JSON payload", recallCallID)
	}
	var payload struct {
		History *struct {
			Entries []struct {
				Role   string `json:"role"`
				Record *struct {
					MessageID string `json:"message_id"`
					SourceSeq int64  `json:"source_seq"`
				} `json:"record_request"`
			} `json:"entries"`
		} `json:"history"`
	}
	if err := json.NewDecoder(strings.NewReader(pairedContent[start:])).Decode(&payload); err != nil {
		return "", 0, fmt.Errorf("decode paired recall history payload for %q: %w", recallCallID, err)
	}
	if payload.History == nil {
		return "", 0, fmt.Errorf("decode paired recall history payload for %q: missing history field", recallCallID)
	}
	type coord struct {
		id  string
		seq int64
	}
	var matches []coord
	for _, e := range payload.History.Entries {
		if e.Role != "tool" || e.Record == nil || e.Record.MessageID == "" || e.Record.SourceSeq <= 0 {
			continue
		}
		matches = append(matches, coord{id: e.Record.MessageID, seq: e.Record.SourceSeq})
	}
	if len(matches) == 0 {
		return "", 0, fmt.Errorf("absent tool record_request coordinates in recall index result (%d entries)", len(payload.History.Entries))
	}
	if len(matches) > 1 {
		return "", 0, fmt.Errorf("ambiguous tool record_request coordinates in recall index result (%d matching tool entries)", len(matches))
	}
	return matches[0].id, matches[0].seq, nil
}

// verifyLastWireToolCallPairing independently decodes an outbound OpenAI-compat
// request's messages array and verifies that the LATEST assistant tool_call for
// expectedToolName (e.g., step-2 recall rather than step-1) is paired by exact
// wire ID with a role="tool" message whose content contains expectedAnchor.
func verifyLastWireToolCallPairing(raw []byte, expectedToolName, expectedAnchor string) (string, bool) {
	var wire struct {
		Messages []struct {
			Role       string          `json:"role"`
			Content    json.RawMessage `json:"content"`
			ToolCallID string          `json:"tool_call_id"`
			ToolCalls  []struct {
				ID       string `json:"id"`
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return "", false
	}
	var lastCallID string
	for i := len(wire.Messages) - 1; i >= 0; i-- {
		if wire.Messages[i].Role != "assistant" {
			continue
		}
		for j := len(wire.Messages[i].ToolCalls) - 1; j >= 0; j-- {
			tc := wire.Messages[i].ToolCalls[j]
			if tc.Function.Name == expectedToolName && tc.ID != "" {
				lastCallID = tc.ID
				break
			}
		}
		if lastCallID != "" {
			break
		}
	}
	if lastCallID == "" {
		return "", false
	}
	for i := len(wire.Messages) - 1; i >= 0; i-- {
		msg := wire.Messages[i]
		if msg.Role != "tool" || msg.ToolCallID != lastCallID {
			continue
		}
		var textContent string
		if err := json.Unmarshal(msg.Content, &textContent); err != nil {
			textContent = string(msg.Content)
		}
		if strings.Contains(textContent, expectedAnchor) {
			return lastCallID, true
		}
		return lastCallID, false
	}
	return lastCallID, false
}

// extractPairedWireToolResultContent decodes an outbound OpenAI-compat request
// and returns the decoded content of the role="tool" message paired with the
// latest assistant tool_call for expectedToolName.
func extractPairedWireToolResultContent(raw []byte, expectedToolName string) (string, bool) {
	var wire struct {
		Messages []struct {
			Role       string          `json:"role"`
			Content    json.RawMessage `json:"content"`
			ToolCallID string          `json:"tool_call_id"`
			ToolCalls  []struct {
				ID       string `json:"id"`
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return "", false
	}
	var callID string
	for i := len(wire.Messages) - 1; i >= 0; i-- {
		if wire.Messages[i].Role != "assistant" {
			continue
		}
		for j := len(wire.Messages[i].ToolCalls) - 1; j >= 0; j-- {
			tc := wire.Messages[i].ToolCalls[j]
			if tc.Function.Name == expectedToolName && tc.ID != "" {
				callID = tc.ID
				break
			}
		}
		if callID != "" {
			break
		}
	}
	if callID == "" {
		return "", false
	}
	for i := len(wire.Messages) - 1; i >= 0; i-- {
		m := wire.Messages[i]
		if m.Role != "tool" || m.ToolCallID != callID {
			continue
		}
		var text string
		if err := json.Unmarshal(m.Content, &text); err != nil {
			text = string(m.Content)
		}
		return text, true
	}
	return "", false
}

// verifyTwoStepRecallRecovery traces the two-step recall flow by host tool call
// ID through emitted arguments (matching step-1's index record_request),
// durable SQLite entry.content/next_offset, and the next coordinator wire
// request for that exact step-2 call ID.
func verifyTwoStepRecallRecovery(
	t *testing.T,
	label string,
	msgs []api.Message,
	finalTurnWire []byte,
	hiddenSentinel, sourceHint, step2Err string,
) {
	t.Helper()
	if step2Err != "" {
		t.Fatalf("%s step-2 recall target extraction failed: %s", label, step2Err)
	}
	var recallCalls []api.ToolCall
	for _, m := range msgs {
		if m.Role != api.MessageRoleAssistant {
			continue
		}
		for _, tc := range m.ToolCalls {
			if tc.Name == "recall" {
				recallCalls = append(recallCalls, tc)
			}
		}
	}
	if len(recallCalls) < 2 {
		t.Fatalf("%s missing step-2 recall call: observed %d recall assistant call(s) (want >= 2)", label, len(recallCalls))
	}
	step1Call := recallCalls[len(recallCalls)-2]
	step2Call := recallCalls[len(recallCalls)-1]

	// Parse step-1 durable index result to verify step-2 used its exact record_request.
	var step1Body string
	for _, m := range msgs {
		if m.Role == api.MessageRoleTool && m.ToolResult != nil && m.ToolResult.ToolCallID == step1Call.ID {
			step1Body = m.Content + "\n" + m.ToolResult.Content
			break
		}
	}
	wantMsgID, wantSeq := "", int64(0)
	if idxStart := strings.Index(step1Body, "{"); idxStart >= 0 {
		var idxPayload struct {
			History *struct {
				Entries []struct {
					Role   string `json:"role"`
					Record *struct {
						MessageID string `json:"message_id"`
						SourceSeq int64  `json:"source_seq"`
					} `json:"record_request"`
				} `json:"entries"`
			} `json:"history"`
		}
		if err := json.NewDecoder(strings.NewReader(step1Body[idxStart:])).Decode(&idxPayload); err == nil && idxPayload.History != nil {
			for _, e := range idxPayload.History.Entries {
				if e.Role == "tool" && e.Record != nil && e.Record.MessageID != "" && e.Record.SourceSeq > 0 {
					wantMsgID = e.Record.MessageID
					wantSeq = e.Record.SourceSeq
					break
				}
			}
		}
	}
	histArgs, _ := step2Call.Args["history"].(map[string]any)
	msgIDArg, _ := histArgs["message_id"].(string)
	searchArg, _ := histArgs["search"].(string)
	var seqArg int64
	switch v := histArgs["source_seq"].(type) {
	case float64:
		seqArg = int64(v)
	case int64:
		seqArg = v
	case int:
		seqArg = int64(v)
	}
	if strings.TrimSpace(msgIDArg) == "" || strings.TrimSpace(searchArg) != "" {
		t.Fatalf("%s step-2 recall call %q invalid args: message_id=%q search=%q args=%v",
			label, step2Call.ID, msgIDArg, searchArg, step2Call.Args)
	}
	if wantMsgID != "" && (msgIDArg != wantMsgID || seqArg != wantSeq) {
		t.Fatalf("%s step-2 recall call %q coordinates (%q, seq=%d) != step-1 index record_request (%q, seq=%d)",
			label, step2Call.ID, msgIDArg, seqArg, wantMsgID, wantSeq)
	}

	var step2Result *api.ToolResult
	var step2Body string
	for _, m := range msgs {
		if m.Role == api.MessageRoleTool && m.ToolResult != nil && m.ToolResult.ToolCallID == step2Call.ID {
			step2Result = m.ToolResult
			step2Body = m.Content + "\n" + m.ToolResult.Content
			break
		}
	}
	if step2Result == nil {
		t.Fatalf("%s step-2 recall call %q has no durable tool result in SQLite", label, step2Call.ID)
	}
	preview := strings.TrimSpace(step2Body)
	if len(preview) > 180 {
		preview = preview[:180]
	}
	if step2Result.Outcome != api.ToolResultOutcomeCompleted {
		t.Fatalf("%s step-2 recall call %q did not complete: outcome=%q codes=%v body=%q",
			label, step2Call.ID, step2Result.Outcome, step2Result.Codes, preview)
	}

	var entryContent string
	var nextOffset *int
	if recStart := strings.Index(step2Body, "{"); recStart >= 0 {
		var recPayload struct {
			History *struct {
				Format     string `json:"format"`
				NextOffset *int   `json:"next_offset"`
				Entries    []struct {
					Content string `json:"content"`
				} `json:"entries"`
			} `json:"history"`
		}
		if err := json.NewDecoder(strings.NewReader(step2Body[recStart:])).Decode(&recPayload); err == nil &&
			recPayload.History != nil && len(recPayload.History.Entries) > 0 {
			entryContent = recPayload.History.Entries[0].Content
			nextOffset = recPayload.History.NextOffset
		}
	}
	sawSentinel := strings.Contains(entryContent, hiddenSentinel)
	sawSource := strings.Contains(entryContent, sourceHint)
	if !sawSentinel || !sawSource {
		t.Fatalf("%s step-2 recall record %q entry.content check failed: sawSentinel=%v sawSource=%v entryLen=%d nextOffset=%v preview=%q",
			label, step2Call.ID, sawSentinel, sawSource, len(entryContent), nextOffset, preview)
	}
	if wireID, ok := verifyLastWireToolCallPairing(finalTurnWire, "recall", hiddenSentinel); !ok {
		t.Fatalf("%s final coordinator wire request did not carry paired step-2 recall result with %q (step2=%q wireID=%q)",
			label, hiddenSentinel, step2Call.ID, wireID)
	}
}

// TestPC03RE04HostSmokeAndNegativeControl boots the real RE04 ServeApp host via
// wiring.BuildForTest, drives a real 2-send Ask smoke session with real `read`
// tool execution through the real outbound screen and real Anthropic wire
// adapter to a fail-closed loopback + promptcachesim endpoint, confirms real
// evidence retrieval and final answer in SQLite session state, reconciles
// observed physical attempts via ReconcileObservedAttempts, and verifies a real
// extra tool turn causes the exact expected extra physical send and count violation.
func TestPC03RE04HostSmokeAndNegativeControl(t *testing.T) {
	smokeCell := loadYAMLCellAllowance(t, "re04-host-smoke")

	runRE04Smoke := func(t *testing.T, extraToolCalls int) (attempts []ObservedWireAttempt, cacheReads int, sawRealReadResult, sawToolResultOnNextWire, sawFinalAnswer bool) {
		t.Helper()
		t0 := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
		clk := promptcachesim.NewFakeClock(t0)
		sim := promptcachesim.NewSimulator(clk)
		counter := promptcachesim.NewFixtureCounter("pc03-re04-smoke", func(s string) int { return max(1, len(s)/4) })
		oaiPolicy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheAutomaticPrefix}
		oaiProf := promptcachesim.ResolveProfile(oaiPolicy, promptcachesim.GrammarOpenAIChat, "gpt-5.4", promptcachesim.WithResidency(pc03OpenAIResidency()))

		var mu sync.Mutex
		coordCallNum := 0
		var turn2WireBody []byte

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			lid, prod, stepIdx, routeID := extractRequestCorrelation(r)
			res, sErr := simulateOpenAIWireStrict(sim, raw, r.Header, oaiProf, counter, routeID, "pc03-smoke-route", "gpt-5.4")
			if sErr != nil {
				http.Error(w, sErr.Error(), http.StatusBadRequest)
				return
			}
			sum := sha256.Sum256(raw)

			mu.Lock()
			if prod == modelcall.ProducerCoordinator {
				coordCallNum++
				cacheReads += res.Bins.Read
				if coordCallNum == 2 {
					turn2WireBody = append([]byte(nil), raw...)
				}
			}
			n := coordCallNum
			attempts = append(attempts, ObservedWireAttempt{
				TransportID:  lid,
				Route:        r.URL.Path,
				RouteID:      routeID,
				Model:        res.Model,
				EndpointPath: r.URL.Path,
				ProducerKind: prod,
				StepIndex:    stepIdx,
				BodyDigest:   hex.EncodeToString(sum[:8]),
				InputTokens:  res.Bins.TotalInput,
				StatusCode:   http.StatusOK,
			})
			mu.Unlock()
			clk.Advance(5 * time.Second)

			if prod != modelcall.ProducerCoordinator {
				writeOpenAIToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_re04_%d", stepIdx), res, "", "", nil, "ok")
			} else if n <= 1+extraToolCalls {
				targetPath := "module.go"
				if n > 1 {
					targetPath = fmt.Sprintf("module_extra_%d.go", n-1)
				}
				writeOpenAIToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_re04_%d", stepIdx), res, fmt.Sprintf("call_re04_%d", n), "command", map[string]any{"command": "cat " + targetPath}, "")
			} else {
				writeOpenAIToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_re04_%d", stepIdx), res, "", "", nil, "Inspected module.go: exported symbol is ComputeCacheAnchor.")
			}
		}))
		defer srv.Close()

		var h *wiring.Harness
		client := &re04ScreenedLoopbackClient{
			loopbackURL:  srv.URL,
			policy:       oaiPolicy,
			providerID:   "pc03-smoke-route",
			modelID:      "gpt-5.4",
			windowTokens: smokeCell.PhysicalWindowTokens,
			bootID:       "smoke-boot1",
			registryFn: func() *llm.Registry {
				if h == nil || h.Sessions == nil || h.Sessions.Manager == nil {
					return nil
				}
				return h.Sessions.Manager.Coordinator.Model.LLMService.Registry
			},
		}
		h = wiring.BuildForTest(t, wiring.WithLLMClient(client), wiring.WithUtilityCallsPolicy(llm.UtilityCallsDisabled))
		client.RegisterEager(t, h, compaction.WindowSourceAuto, 20)

		workspaceDir := t.TempDir()
		testutil.FailErr(t, "write module.go", os.WriteFile(filepath.Join(workspaceDir, "module.go"), []byte("package sample\n\nfunc ComputeCacheAnchor() string { return \"anchor\" }\n"), 0o600))
		for i := 1; i <= extraToolCalls; i++ {
			extraFile := filepath.Join(workspaceDir, fmt.Sprintf("module_extra_%d.go", i))
			testutil.FailErr(t, "write extra module", os.WriteFile(extraFile, []byte(fmt.Sprintf("package sample\n\nfunc ExtraAnchor%d() string { return \"extra-%d\" }\n", i, i)), 0o600))
		}

		askMode := api.SessionModeAsk
		sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Mode: &askMode, ProviderID: client.providerID, Model: client.modelID}, workspaceDir)
		testutil.FailErr(t, "create ask session", err)

		ctx, cancel := context.WithTimeout(h.OwnerCtx(t, context.Background()), 30*time.Second)
		defer cancel()
		verifySessionAndPlannerBinding(t, ctx, h, sess.ID, client, compaction.WindowSourceAuto)
		_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Inspect module.go and report its exported symbol.")
		testutil.FailErr(t, "submit prompt", err)

		var assistantToolCallID string
		var lastToolDiag string
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			msgs, lErr := h.Store.Transcript.GetMessages(ctx, sess.ID)
			testutil.FailErr(t, "get transcript", lErr)
			for _, m := range msgs {
				if m.Role == api.MessageRoleAssistant && assistantToolCallID == "" {
					for _, tc := range m.ToolCalls {
						if tc.Name == "command" && tc.ID != "" {
							assistantToolCallID = tc.ID
							break
						}
					}
				}
				if m.Role == api.MessageRoleTool && m.ToolResult != nil {
					toolBody := m.Content + "\n" + m.ToolResult.Content
					preview := strings.TrimSpace(toolBody)
					if len(preview) > 120 {
						preview = preview[:120]
					}
					lastToolDiag = fmt.Sprintf("id=%q tool=%q outcome=%q body=%q",
						m.ToolResult.ToolCallID, m.ToolResult.Tool, m.ToolResult.Outcome, preview)
					if assistantToolCallID != "" &&
						m.ToolResult.ToolCallID == assistantToolCallID &&
						m.ToolResult.Tool == "command" &&
						m.ToolResult.Outcome == api.ToolResultOutcomeCompleted &&
						strings.Contains(toolBody, "ComputeCacheAnchor") {
						sawRealReadResult = true
					}
				}
				if m.Role == api.MessageRoleAssistant && strings.Contains(m.Content, "ComputeCacheAnchor") {
					sawFinalAnswer = true
				}
			}
			if sawRealReadResult && sawFinalAnswer {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		mu.Lock()
		out := append([]ObservedWireAttempt(nil), attempts...)
		reads := cacheReads
		wire2 := append([]byte(nil), turn2WireBody...)
		mu.Unlock()
		wireCallID, wireSawTool := verifyOpenAIWireToolPairing(wire2, "command", "ComputeCacheAnchor")
		if !sawRealReadResult || !wireSawTool {
			t.Logf("smoke tool diagnostic: assistantToolID=%q wireCallID=%q sawRead=%v sawWireTool=%v lastTool={%s}",
				assistantToolCallID, wireCallID, sawRealReadResult, wireSawTool, lastToolDiag)
		}
		return out, reads, sawRealReadResult, wireSawTool, sawFinalAnswer
	}

	// Focused 2-send RE04 smoke expectation loaded from testdata/allowances.yaml
	// (distinct from the full 40-call review cell).
	smokeManifest := AllowanceManifest{
		WorkloadID:   smokeCell.WorkloadID,
		WindowCellID: smokeCell.WindowCellID,
		SendInventory: []ProducerOccurrenceAllowance{
			{
				Kind:                  modelcall.ProducerCoordinator,
				Purpose:               "turn",
				ExpectedAttempts:      smokeCell.ExpectedCoordinatorSends,
				ExpectedSends:         smokeCell.ExpectedCoordinatorSends,
				MaxInputTokensPerSend: smokeCell.MaxInputTokensPerSend,
				BudgetSource:          "allowances.yaml",
			},
			{
				Kind:                  modelcall.ProducerSessionTitle,
				Purpose:               "session_title",
				ExpectedAttempts:      1,
				ExpectedSends:         1,
				MaxInputTokensPerSend: smokeCell.MaxInputTokensPerSend,
				BudgetSource:          "route_residual_capacity",
			},
		},
	}

	// 1. Positive control: real RE04 host turn with real `read` tool execution,
	// stored tool result, screened next-wire payload, and final answer.
	posAttempts, posReads, sawRead, sawWireTool, sawAnswer := runRE04Smoke(t, 0)
	if !sawRead || !sawWireTool || !sawAnswer {
		t.Fatalf("RE04 host smoke incomplete: sawRead=%v sawWireTool=%v sawAnswer=%v attempts=%d",
			sawRead, sawWireTool, sawAnswer, len(posAttempts))
	}
	if posReads < smokeCell.MinCacheReadTokens {
		t.Fatalf("RE04 host smoke cache reads = %d, want >= %d", posReads, smokeCell.MinCacheReadTokens)
	}
	posReport := ReconcileObservedAttempts(smokeManifest, posAttempts, ReconcileOptions{
		AllowedRoutes:      smokeCell.AllowedRoutes,
		AllowedRouteIDs:    []string{"pc03-smoke-route"},
		AllowedModels:      []string{"gpt-5.4"},
		EnforceExactCounts: true,
	})
	if len(posReport.Violations) > 0 {
		t.Fatalf("RE04 host smoke reconciliation failed: %v", posReport.Violations)
	}

	// 2. Negative control: extra real tool turn must cause 1 extra coordinator send and an exact count violation.
	negAttempts, _, negRead, negWireTool, negAnswer := runRE04Smoke(t, 1)
	if !negRead || !negWireTool || !negAnswer {
		t.Fatalf("RE04 negative control did not settle with read, next-wire payload, and final answer: sawRead=%v sawWireTool=%v sawAnswer=%v",
			negRead, negWireTool, negAnswer)
	}
	negReport := ReconcileObservedAttempts(smokeManifest, negAttempts, ReconcileOptions{
		AllowedRoutes:      smokeCell.AllowedRoutes,
		AllowedRouteIDs:    []string{"pc03-smoke-route"},
		AllowedModels:      []string{"gpt-5.4"},
		EnforceExactCounts: true,
	})
	if gotCoord := negReport.LogicalCallsByProducer[modelcall.ProducerCoordinator]; gotCoord != smokeCell.ExpectedCoordinatorSends+1 {
		t.Fatalf("negative control expected %d coordinator sends (1 extra real tool turn), got %d (total attempts=%d)", smokeCell.ExpectedCoordinatorSends+1, gotCoord, len(negAttempts))
	}
	wantViolation := fmt.Sprintf("producer %s: extra logical sends (%d > expected %d)", modelcall.ProducerCoordinator, smokeCell.ExpectedCoordinatorSends+1, smokeCell.ExpectedCoordinatorSends)
	if !strings.Contains(strings.Join(negReport.Violations, "\n"), wantViolation) {
		t.Fatalf("negative control expected %q, got %v", wantViolation, negReport.Violations)
	}
}

// TestPC03RE04Review40CallCell executes the full 40-call Ask review cell
// (`re04-40call`) through real host wiring (wiring.BuildForTest + explicit
// window config + real Registry.ScreenOutbound + per-request loopback forwarder
// + real Anthropic adapter + promptcachesim.Simulator with Counter), verifying
// real multi-file recall in SQLite state, warm cache reads, and exact
// reconciliation against the independent YAML allowance manifest.
func TestPC03RE04Review40CallCell(t *testing.T) {
	cell := loadYAMLCellAllowance(t, "re04-40call")

	// Cross-check the independent YAML cell against the shipped-config matrix.
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)
	matrix, err := BuildAllowanceMatrix(cfg)
	testutil.FailErr(t, "BuildAllowanceMatrix", err)
	var matrixCell *AllowanceManifest
	for i := range matrix {
		if matrix[i].WorkloadID == cell.WorkloadID && matrix[i].WindowCellID == cell.WindowCellID {
			matrixCell = &matrix[i]
			break
		}
	}
	if matrixCell == nil {
		t.Fatalf("matrix cell %s/%s not found in BuildAllowanceMatrix", cell.WorkloadID, cell.WindowCellID)
	}
	if matrixCell.Window.PhysicalWindowTokens != cell.PhysicalWindowTokens || matrixCell.Window.EffectiveLiveBudgetTokens != cell.EffectiveLiveBudgetTokens {
		t.Fatalf("allowances.yaml window (%d/%d) diverged from shipped config matrix (%d/%d)",
			cell.PhysicalWindowTokens, cell.EffectiveLiveBudgetTokens,
			matrixCell.Window.PhysicalWindowTokens, matrixCell.Window.EffectiveLiveBudgetTokens)
	}

	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)
	sim := promptcachesim.NewSimulator(clk)
	counter := promptcachesim.NewFixtureCounter("pc03-re04-40call", func(s string) int { return max(1, len(s)/4) })
	oaiPolicy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheAutomaticPrefix}
	oaiProf := promptcachesim.ResolveProfile(oaiPolicy, promptcachesim.GrammarOpenAIChat, "gpt-5.4", promptcachesim.WithResidency(pc03OpenAIResidency()))

	var mu sync.Mutex
	coordCallNum := 0
	totalCacheReads := 0
	var step2RecallErr string
	var finalTurnWire []byte
	var attempts []ObservedWireAttempt

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		lid, prod, stepIdx, routeID := extractRequestCorrelation(r)
		res, sErr := simulateOpenAIWireStrict(sim, raw, r.Header, oaiProf, counter, routeID, "pc03-40call-route", "gpt-5.4")
		if sErr != nil {
			http.Error(w, sErr.Error(), http.StatusBadRequest)
			return
		}
		sum := sha256.Sum256(raw)

		mu.Lock()
		if prod == modelcall.ProducerCoordinator {
			coordCallNum++
			totalCacheReads += res.Bins.Read
			if coordCallNum == cell.ExpectedCoordinatorSends {
				finalTurnWire = append([]byte(nil), raw...)
			}
		}
		n := coordCallNum
		attempts = append(attempts, ObservedWireAttempt{
			TransportID:  lid,
			Route:        r.URL.Path,
			RouteID:      routeID,
			Model:        res.Model,
			EndpointPath: r.URL.Path,
			ProducerKind: prod,
			StepIndex:    stepIdx,
			BodyDigest:   hex.EncodeToString(sum[:8]),
			InputTokens:  res.Bins.TotalInput,
			StatusCode:   http.StatusOK,
		})
		mu.Unlock()
		clk.Advance(2 * time.Second)

		if prod != modelcall.ProducerCoordinator {
			writeOpenAIToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_re04_40_%02d", stepIdx), res, "", "", nil, "ok")
		} else if n < cell.ExpectedCoordinatorSends-2 {
			writeOpenAIToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_re04_40_%02d", stepIdx), res, fmt.Sprintf("call_re04_40_%02d", n), "command", map[string]any{"command": fmt.Sprintf("cat pkg/mod%02d.go", n)}, "")
		} else if n == cell.ExpectedCoordinatorSends-2 {
			// Step 1 of offered `recall` recovery: index search for mod01.go's anchor.
			writeOpenAIToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_re04_40_%02d", stepIdx), res, fmt.Sprintf("call_re04_40_recall_idx_%02d", n), "recall", map[string]any{
				"history": map[string]any{
					"through_ord": 200,
					"search":      "ReviewAnchor01",
				},
			}, "")
		} else if n == cell.ExpectedCoordinatorSends-1 {
			// Step 2 of offered `recall` recovery: fetch full recorded tool body
			// using returned message_id and source_seq (without search).
			msgID, sourceSeq, tErr := extractRecallToolTarget(raw)
			if tErr != nil {
				mu.Lock()
				step2RecallErr = tErr.Error()
				mu.Unlock()
				http.Error(w, tErr.Error(), http.StatusBadRequest)
				return
			}
			writeOpenAIToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_re04_40_%02d", stepIdx), res, fmt.Sprintf("call_re04_40_recall_rec_%02d", n), "recall", map[string]any{
				"history": map[string]any{
					"through_ord": 200,
					"message_id":  msgID,
					"source_seq":  sourceSeq,
					"format":      "record",
					"body_runes":  4096,
				},
			}, "")
		} else {
			writeOpenAIToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_re04_40_%02d", stepIdx), res, "", "", nil, "Review complete across 37 modules plus 2-step recall recovery; verified recall anchors ReviewAnchor01, ReviewAnchor02, ReviewAnchor03, ReviewAnchor04, ReviewAnchor05, and ReviewAnchor06.")
		}
	}))
	t.Cleanup(srv.Close)

	var h *wiring.Harness
	client := &re04ScreenedLoopbackClient{
		loopbackURL:  srv.URL,
		policy:       oaiPolicy,
		providerID:   "pc03-40call-route",
		modelID:      "gpt-5.4",
		windowTokens: cell.PhysicalWindowTokens,
		bootID:       "review40-boot1",
		registryFn: func() *llm.Registry {
			if h == nil || h.Sessions == nil || h.Sessions.Manager == nil {
				return nil
			}
			return h.Sessions.Manager.Coordinator.Model.LLMService.Registry
		},
	}
	h = wiring.BuildForTest(t, wiring.WithLLMClient(client), wiring.WithUtilityCallsPolicy(llm.UtilityCallsDisabled))
	client.RegisterEager(t, h, compaction.WindowSourceExplicit, cell.ExpectedCoordinatorSends+5)

	// Populate review workspace with 4 KB root guidance, nested docs/AGENTS.md,
	// and 37 distinct reviewable Go modules (matching the 37 read turns).
	workspaceDir := t.TempDir()
	testutil.FailErr(t, "write root AGENTS.md", os.WriteFile(filepath.Join(workspaceDir, "AGENTS.md"), []byte(strings.Repeat("Review policy rule. ", 200)), 0o600))
	testutil.FailErr(t, "mkdir docs", os.MkdirAll(filepath.Join(workspaceDir, "docs"), 0o700))
	testutil.FailErr(t, "write docs/AGENTS.md", os.WriteFile(filepath.Join(workspaceDir, "docs", "AGENTS.md"), []byte("Nested docs review policy.\n"), 0o600))
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(workspaceDir, "pkg"), 0o700))
	for i := 1; i < cell.ExpectedCoordinatorSends-2; i++ {
		hidden := ""
		if i == 1 {
			hidden = "\nconst hiddenReviewSentinel = \"HIDDEN_SENTINEL_REV_6183\"\n"
		}
		body := fmt.Sprintf("package reviewpkg\n\n// source: pkg/mod%02d.go\nfunc ReviewAnchor%02d() string { return \"anchor-%02d\" }\n%s", i, i, i, hidden)
		testutil.FailErr(t, fmt.Sprintf("write pkg/mod%02d.go", i), os.WriteFile(filepath.Join(workspaceDir, "pkg", fmt.Sprintf("mod%02d.go", i)), []byte(body), 0o600))
	}

	askMode := api.SessionModeAsk
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Mode: &askMode, ProviderID: client.providerID, Model: client.modelID}, workspaceDir)
	testutil.FailErr(t, "create ask session", err)

	ctx, cancel := context.WithTimeout(h.OwnerCtx(t, context.Background()), 120*time.Second)
	defer cancel()

	// Verify persisted session, explicit window config, and eager route all agree.
	verifySessionAndPlannerBinding(t, ctx, h, sess.ID, client, compaction.WindowSourceExplicit)

	submitPromptWithProgressWatchdog(t, ctx, h, sess.ID,
		"Perform a read-only review of pkg/mod01.go through pkg/mod37.go and cite recalled anchors.",
		30*time.Second, func() int {
			mu.Lock()
			defer mu.Unlock()
			return coordCallNum
		})

	msgs := waitForAssistantTextWithProgress(t, ctx, h, sess.ID, "ReviewAnchor06", 90*time.Second, 30*time.Second, func() int {
		mu.Lock()
		defer mu.Unlock()
		return coordCallNum
	})

	commandReadAnchors := make(map[string]bool)
	for _, m := range msgs {
		if m.Role == api.MessageRoleTool && m.ToolResult != nil && m.ToolResult.Tool == "command" {
			toolBody := m.Content + "\n" + m.ToolResult.Content
			for i := 1; i < cell.ExpectedCoordinatorSends-2; i++ {
				anchor := fmt.Sprintf("ReviewAnchor%02d", i)
				if strings.Contains(toolBody, anchor) {
					commandReadAnchors[anchor] = true
				}
			}
		}
	}
	if len(commandReadAnchors) < cell.ExpectedCoordinatorSends-3 {
		t.Fatalf("re04-40call command reads incomplete: saw %d anchors, want %d",
			len(commandReadAnchors), cell.ExpectedCoordinatorSends-3)
	}

	mu.Lock()
	observed := append([]ObservedWireAttempt(nil), attempts...)
	reads := totalCacheReads
	wireFinal := append([]byte(nil), finalTurnWire...)
	gotStep2Err := step2RecallErr
	mu.Unlock()

	verifyTwoStepRecallRecovery(t, "re04-40call", msgs, wireFinal, "HIDDEN_SENTINEL_REV_6183", "mod01.go", gotStep2Err)

	if reads < cell.MinCacheReadTokens {
		t.Fatalf("re04-40call expected warm prompt-cache reads >= %d, got %d", cell.MinCacheReadTokens, reads)
	}

	cellManifest := AllowanceManifest{
		WorkloadID:   cell.WorkloadID,
		WindowCellID: cell.WindowCellID,
		SendInventory: []ProducerOccurrenceAllowance{
			{
				Kind:                  modelcall.ProducerCoordinator,
				Purpose:               "turn",
				ExpectedAttempts:      cell.ExpectedCoordinatorSends,
				ExpectedSends:         cell.ExpectedCoordinatorSends,
				MaxInputTokensPerSend: cell.MaxInputTokensPerSend,
				BudgetSource:          "allowances.yaml",
			},
			{
				Kind:                  modelcall.ProducerSessionTitle,
				Purpose:               "session_title",
				ExpectedAttempts:      1,
				ExpectedSends:         1,
				MaxInputTokensPerSend: cell.MaxInputTokensPerSend,
				BudgetSource:          "route_residual_capacity",
			},
		},
	}
	report := ReconcileObservedAttempts(cellManifest, observed, ReconcileOptions{
		AllowedRoutes:      cell.AllowedRoutes,
		AllowedRouteIDs:    []string{"pc03-40call-route"},
		AllowedModels:      []string{"gpt-5.4"},
		EnforceExactCounts: true,
	})
	if len(report.Violations) > 0 {
		t.Fatalf("re04-40call reconciliation failed (%d attempts): %v", len(observed), report.Violations)
	}
	if got := report.LogicalCallsByProducer[modelcall.ProducerCoordinator]; got != cell.ExpectedCoordinatorSends {
		t.Fatalf("re04-40call coordinator logical sends = %d, want %d", got, cell.ExpectedCoordinatorSends)
	}
}

// TestPC03RE04HostRestartBoundary proves a real service and SQLite store
// restart via wiring.BuildForTestAt on a shared directory: the first ServeApp
// executes a real Ask turn with tool evidence and shuts down cleanly; a second
// ServeApp reboots on the same store while the resident provider simulator
// cache remains intact, recovers canonical session state from SQLite, executes
// a post-restart turn with warm provider cache reuse, and reconciles with
// EnforceExactCounts: true.
func TestPC03RE04HostRestartBoundary(t *testing.T) {
	smokeCell := loadYAMLCellAllowance(t, "re04-host-smoke")

	t0 := time.Date(2026, 12, 13, 11, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)
	sim := promptcachesim.NewSimulator(clk)
	counter := promptcachesim.NewFixtureCounter("pc03-re04-restart", func(s string) int { return max(1, len(s)/4) })
	oaiPolicy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheAutomaticPrefix}
	oaiProf := promptcachesim.ResolveProfile(oaiPolicy, promptcachesim.GrammarOpenAIChat, "gpt-5.4", promptcachesim.WithResidency(pc03OpenAIResidency()))

	var mu sync.Mutex
	coordCallNum := 0
	postRestartReads := 0
	var attempts []ObservedWireAttempt

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		lid, prod, stepIdx, routeID := extractRequestCorrelation(r)
		res, sErr := simulateOpenAIWireStrict(sim, raw, r.Header, oaiProf, counter, routeID, "pc03-restart-route", "gpt-5.4")
		if sErr != nil {
			http.Error(w, sErr.Error(), http.StatusBadRequest)
			return
		}
		sum := sha256.Sum256(raw)

		mu.Lock()
		if prod == modelcall.ProducerCoordinator {
			coordCallNum++
			if coordCallNum >= 3 {
				postRestartReads += res.Bins.Read
			}
		}
		n := coordCallNum
		attempts = append(attempts, ObservedWireAttempt{
			TransportID:  lid,
			Route:        r.URL.Path,
			RouteID:      routeID,
			Model:        res.Model,
			EndpointPath: r.URL.Path,
			ProducerKind: prod,
			StepIndex:    stepIdx,
			BodyDigest:   hex.EncodeToString(sum[:8]),
			InputTokens:  res.Bins.TotalInput,
			StatusCode:   http.StatusOK,
		})
		mu.Unlock()
		clk.Advance(5 * time.Second)

		switch {
		case prod != modelcall.ProducerCoordinator:
			writeOpenAIToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_restart_%d", stepIdx), res, "", "", nil, "ok")
		case n == 1:
			writeOpenAIToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_restart_%d", stepIdx), res, "call_restart_read_1", "command", map[string]any{"command": "cat module.go"}, "")
		case n == 2:
			writeOpenAIToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_restart_%d", stepIdx), res, "", "", nil, "Pre-restart inspection found RestartAnchor.")
		default:
			writeOpenAIToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_restart_%d", stepIdx), res, "", "", nil, "Post-restart continuation confirmed RestartAnchor.")
		}
	}))
	t.Cleanup(srv.Close)

	storeDir := t.TempDir()
	wiring.CleanupBundledRuntime(t, filepath.Join(storeDir, "config"))
	workspaceDir := t.TempDir()
	testutil.FailErr(t, "write module.go", os.WriteFile(filepath.Join(workspaceDir, "module.go"), []byte("package sample\n\nfunc RestartAnchor() string { return \"restart\" }\n"), 0o600))

	var sessID string
	boot1OK := false

	// Boot 1: create session, execute real tool turn + answer, then shut down ServeApp cleanly.
	t.Run("pre-restart boot", func(t *testing.T) {
		var h1 *wiring.Harness
		client1 := &re04ScreenedLoopbackClient{
			loopbackURL:  srv.URL,
			policy:       oaiPolicy,
			providerID:   "pc03-restart-route",
			modelID:      "gpt-5.4",
			windowTokens: smokeCell.PhysicalWindowTokens,
			bootID:       "restart-boot1",
			registryFn: func() *llm.Registry {
				if h1 == nil || h1.Sessions == nil || h1.Sessions.Manager == nil {
					return nil
				}
				return h1.Sessions.Manager.Coordinator.Model.LLMService.Registry
			},
		}
		h1 = wiring.BuildForTestAt(t, storeDir, wiring.WithLLMClient(client1), wiring.WithUtilityCallsPolicy(llm.UtilityCallsDisabled))
		client1.RegisterEager(t, h1, compaction.WindowSourceAuto, 20)

		askMode := api.SessionModeAsk
		sess, err := h1.CreateHarnessSession(t, api.CreateSessionRequest{Mode: &askMode, ProviderID: client1.providerID, Model: client1.modelID}, workspaceDir)
		testutil.FailErr(t, "create ask session", err)
		sessID = sess.ID

		ctx, cancel := context.WithTimeout(h1.OwnerCtx(t, context.Background()), 30*time.Second)
		defer cancel()
		verifySessionAndPlannerBinding(t, ctx, h1, sessID, client1, compaction.WindowSourceAuto)
		_, err = h1.Sessions.Manager.Submissions.Prompt(ctx, sessID, "Inspect module.go before restart.")
		testutil.FailErr(t, "submit pre-restart prompt", err)

		settled := false
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			msgs, lErr := h1.Store.Transcript.GetMessages(ctx, sessID)
			testutil.FailErr(t, "get pre-restart transcript", lErr)
			for _, m := range msgs {
				if m.Role == api.MessageRoleAssistant && strings.Contains(m.Content, "Pre-restart inspection found RestartAnchor") {
					settled = true
				}
			}
			if settled {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !settled {
			t.Fatal("pre-restart boot did not settle before shutdown")
		}
		boot1OK = true
	})
	if !boot1OK || sessID == "" {
		t.Fatal("aborting post-restart boot: pre-restart boot failed")
	}

	// Boot 2: reopen the same SQLite store on a brand-new ServeApp while the
	// resident provider cache simulator remains warm.
	var h2 *wiring.Harness
	client2 := &re04ScreenedLoopbackClient{
		loopbackURL:  srv.URL,
		policy:       oaiPolicy,
		providerID:   "pc03-restart-route",
		modelID:      "gpt-5.4",
		windowTokens: smokeCell.PhysicalWindowTokens,
		bootID:       "restart-boot2",
		registryFn: func() *llm.Registry {
			if h2 == nil || h2.Sessions == nil || h2.Sessions.Manager == nil {
				return nil
			}
			return h2.Sessions.Manager.Coordinator.Model.LLMService.Registry
		},
	}
	h2 = wiring.BuildForTestAt(t, storeDir, wiring.WithLLMClient(client2), wiring.WithUtilityCallsPolicy(llm.UtilityCallsDisabled))
	client2.RegisterEager(t, h2, compaction.WindowSourceAuto, 20)

	ctx, cancel := context.WithTimeout(h2.OwnerCtx(t, context.Background()), 30*time.Second)
	defer cancel()

	reopened := verifySessionAndPlannerBinding(t, ctx, h2, sessID, client2, compaction.WindowSourceAuto)
	if reopened.ID != sessID {
		t.Fatalf("reopened session ID = %q, want %q", reopened.ID, sessID)
	}

	_, err := h2.Sessions.Manager.Submissions.Prompt(ctx, sessID, "Continue after service restart and confirm RestartAnchor.")
	testutil.FailErr(t, "submit post-restart prompt", err)

	postSettled := false
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		msgs, lErr := h2.Store.Transcript.GetMessages(ctx, sessID)
		testutil.FailErr(t, "get post-restart transcript", lErr)
		for _, m := range msgs {
			if m.Role == api.MessageRoleAssistant && strings.Contains(m.Content, "Post-restart continuation confirmed RestartAnchor") {
				postSettled = true
			}
		}
		if postSettled {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !postSettled {
		t.Fatal("post-restart continuation did not settle")
	}

	mu.Lock()
	observed := append([]ObservedWireAttempt(nil), attempts...)
	readsAfterRestart := postRestartReads
	mu.Unlock()

	if readsAfterRestart == 0 {
		t.Fatal("expected resident provider cache hit on post-restart coordinator turn")
	}

	restartManifest := AllowanceManifest{
		WorkloadID:   "re04_host_restart",
		WindowCellID: smokeCell.WindowCellID,
		SendInventory: []ProducerOccurrenceAllowance{
			{
				Kind:                  modelcall.ProducerCoordinator,
				Purpose:               "turn",
				ExpectedAttempts:      3,
				ExpectedSends:         3,
				MaxInputTokensPerSend: smokeCell.MaxInputTokensPerSend,
				BudgetSource:          "allowances.yaml",
			},
			{
				Kind:                  modelcall.ProducerSessionTitle,
				Purpose:               "session_title",
				ExpectedAttempts:      1,
				ExpectedSends:         1,
				MaxInputTokensPerSend: smokeCell.MaxInputTokensPerSend,
				BudgetSource:          "route_residual_capacity",
			},
		},
	}
	rep := ReconcileObservedAttempts(restartManifest, observed, ReconcileOptions{
		AllowedRoutes:      smokeCell.AllowedRoutes,
		AllowedRouteIDs:    []string{"pc03-restart-route"},
		AllowedModels:      []string{"gpt-5.4"},
		EnforceExactCounts: true,
	})
	if len(rep.Violations) > 0 {
		t.Fatalf("host restart reconciliation failed: %v", rep.Violations)
	}
}

// TestPC03StrictTopLevelMarkerRejection proves that a serialized Anthropic
// request carrying a top-level cache_control over a volatile tail (or
// duplicating the final block marker) is strictly rejected with ErrWireViolation
// and writes zero entries into the simulator store — even when the candidate's
// ProjectPromptCache emits RequestMarker:true.
func TestPC03StrictTopLevelMarkerRejection(t *testing.T) {
	claudePolicy := providerprofile.PromptCachePolicy{
		Profile: "anthropic",
		Mode:    providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}
	claudeProf := promptcachesim.ResolveProfile(claudePolicy, promptcachesim.GrammarAnthropicMessages, "claude-sonnet-4-6")
	counter := promptcachesim.NewFixtureCounter("pc03-strict-top-level", func(s string) int { return max(1, len(s)/4) })

	t.Run("injected top-level cache_control over volatile tail fails strictly with zero store writes", func(t *testing.T) {
		clk := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC))
		sim := promptcachesim.NewSimulator(clk)
		raw := []byte(`{
			"model": "claude-sonnet-4-6",
			"max_tokens": 256,
			"cache_control": {"type": "ephemeral"},
			"system": [{"type": "text", "text": "` + strings.Repeat("standing policy block ", 260) + `", "cache_control": {"type": "ephemeral", "ttl": "1h"}}],
			"messages": [
				{"role": "user", "content": [{"type": "text", "text": "canonical history turn", "cache_control": {"type": "ephemeral"}}]},
				{"role": "user", "content": [{"type": "text", "text": "volatile tail state injection"}]}
			]
		}`)
		res, err := simulateAnthropicWireStrict(sim, raw, claudeProf, counter, promptcachesim.ParseOptions{HasVolatileTail: true}, "pc03-strict-claude-route", "pc03-strict-claude-route", "claude-sonnet-4-6")
		if !errors.Is(err, promptcachesim.ErrWireViolation) {
			t.Fatalf("expected ErrWireViolation, got %v", err)
		}
		if res == nil || !res.Rejected {
			t.Fatalf("expected non-nil rejected SimResult, got %+v", res)
		}
		if !strings.Contains(err.Error(), "top_level_marker_covers_volatile_tail@pos=") {
			t.Fatalf("expected sanitized top_level_marker_covers_volatile_tail@pos= diagnostic, got %v", err)
		}
		ns := promptcachesim.Namespace{RouteID: "pc03-strict-claude-route", Model: "claude-sonnet-4-6"}
		if evicted := sim.EvictInFlightAt(clk.Now(), ns); evicted != 0 {
			t.Fatalf("rejected request must write 0 simulator cache entries, found %d", evicted)
		}
	})

	t.Run("post-PC07 real anthropic adapter emits no top-level marker and passes strict simulation", func(t *testing.T) {
		clk := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 14, 5, 0, 0, time.UTC))
		sim := promptcachesim.NewSimulator(clk)
		var sawTopLevelMarker bool
		var simViolationErr error
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			parsed, pErr := promptcachesim.ParseAnthropicRequest(raw, claudeProf, counter, promptcachesim.ParseOptions{HasVolatileTail: true})
			if pErr != nil {
				simViolationErr = pErr
				http.Error(w, pErr.Error(), http.StatusBadRequest)
				return
			}
			if parsed.TopLevelMarker != nil {
				sawTopLevelMarker = true
			}
			res, sErr := simulateAnthropicWireStrict(sim, raw, claudeProf, counter, promptcachesim.ParseOptions{HasVolatileTail: true}, "pc03-strict-claude-route", "pc03-strict-claude-route", "claude-sonnet-4-6")
			if sErr != nil {
				simViolationErr = sErr
				http.Error(w, sErr.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "msg_post_pc07_strict",
				"type":        "message",
				"role":        "assistant",
				"model":       "claude-sonnet-4-6",
				"content":     []map[string]any{{"type": "text", "text": "ok"}},
				"stop_reason": "end_turn",
				"usage": map[string]any{
					"input_tokens":                res.Bins.Uncached,
					"output_tokens":               8,
					"cache_read_input_tokens":     res.Bins.Read,
					"cache_creation_input_tokens": res.Bins.TotalWrites(),
				},
			})
		}))
		t.Cleanup(srv.Close)

		ap := anthropic.New("anthropic", srv.URL, "fixture-key", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).WithPromptCache(claudePolicy)
		t.Cleanup(ap.CloseIdleConnections)

		thinkOff := false
		_, err := ap.Complete(context.Background(), modelcall.CompletionRequest{
			Model:            "claude-sonnet-4-6",
			ThinkingOverride: &modelcall.ThinkingOverride{Enabled: &thinkOff},
			Debug: modelcall.RequestDebug{
				SessionID:    "pc03-strict-top-level",
				AgentType:    "coordinator",
				ProducerKind: modelcall.ProducerCoordinator,
			},
			Messages: []api.Message{
				{Role: api.MessageRoleSystem, Content: strings.Repeat("standing policy block ", 260), PromptCacheBreakpoint: api.PromptCacheTierStanding},
				{Role: api.MessageRoleUser, Content: "canonical history turn", PromptCacheBreakpoint: api.PromptCacheTierHistory},
				{Role: api.MessageRoleUser, Content: "volatile tail state injection"},
			},
		})
		if err != nil {
			t.Fatalf("post-PC07 real anthropic adapter must pass strict simulation: err=%v simErr=%v", err, simViolationErr)
		}
		if sawTopLevelMarker {
			t.Fatal("post-PC07 real anthropic adapter must not emit a top-level cache_control marker")
		}
		if simViolationErr != nil {
			t.Fatalf("unexpected strict simulator error: %v", simViolationErr)
		}
	})
}

// TestPC03CrossRouteIsolationAndSameRouteRebootReuse proves that:
//  1. Byte-identical OpenAI-compat payloads on two distinct routes sharing
//     /chat/completions never share cache residency (Read == 0 across routes),
//     and a mismatched route is rejected fail-closed before simulation and by
//     ReconcileObservedAttempts.
//  2. Byte-identical direct Claude payloads on two distinct routes sharing
//     /messages never share cache residency (Read == 0 across routes), and a
//     mismatched route is rejected fail-closed before simulation and by
//     ReconcileObservedAttempts.
//  3. Rebooting the host on the SAME stable RouteID and Model (with distinct
//     bootID correlation) preserves warm provider cache reuse on Boot 2's
//     first dispatch while reconciling RouteID, Model, and EndpointPath.
func TestPC03CrossRouteIsolationAndSameRouteRebootReuse(t *testing.T) {
	t.Run("openai-compat identical payload on different route at shared /chat/completions has zero cross-route hit and rejects mismatch", func(t *testing.T) {
		clk := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC))
		sim := promptcachesim.NewSimulator(clk)
		counter := promptcachesim.NewFixtureCounter("pc03-cross-oai", func(s string) int { return max(1, len(s)/4) })
		oaiPolicy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheAutomaticPrefix}
		oaiProf := promptcachesim.ResolveProfile(oaiPolicy, promptcachesim.GrammarOpenAIChat, "gpt-5.4", promptcachesim.WithResidency(pc03OpenAIResidency()))

		raw := []byte(`{"model":"gpt-5.4","messages":[{"role":"system","content":"` + strings.Repeat("standing policy rule block ", 260) + `"},{"role":"user","content":"identical user prompt"}]}`)

		// Warm route A.
		resA1, err := simulateOpenAIWireStrict(sim, raw, http.Header{}, oaiProf, counter, "pc03-oai-route-a", "pc03-oai-route-a", "gpt-5.4")
		testutil.FailErr(t, "route A turn 1", err)
		if resA1.Bins.Read != 0 {
			t.Fatalf("cold route A expected Read=0, got %d", resA1.Bins.Read)
		}
		clk.Advance(5 * time.Second)

		// Same route A hits warm cache.
		resA2, err := simulateOpenAIWireStrict(sim, raw, http.Header{}, oaiProf, counter, "pc03-oai-route-a", "pc03-oai-route-a", "gpt-5.4")
		testutil.FailErr(t, "route A turn 2", err)
		if resA2.Bins.Read == 0 {
			t.Fatal("same route A expected warm cache read > 0")
		}

		// Different route B at the exact same /chat/completions path MUST NOT get a cross-route cache hit.
		resB, err := simulateOpenAIWireStrict(sim, raw, http.Header{}, oaiProf, counter, "pc03-oai-route-b", "pc03-oai-route-b", "gpt-5.4")
		testutil.FailErr(t, "route B independent cell", err)
		if resB.Bins.Read != 0 {
			t.Fatalf("cross-route leak: route B got Read=%d from route A at shared /chat/completions", resB.Bins.Read)
		}

		// Sending route B into a cell declared for route A MUST fail closed BEFORE simulation.
		if _, mismatchErr := simulateOpenAIWireStrict(sim, raw, http.Header{}, oaiProf, counter, "pc03-oai-route-b", "pc03-oai-route-a", "gpt-5.4"); mismatchErr == nil || !strings.Contains(mismatchErr.Error(), "route mismatch") {
			t.Fatalf("expected fail-closed route mismatch before simulation, got %v", mismatchErr)
		}

		// Reconciliation MUST reject route_id mismatch even when EndpointPath matches.
		manifest := AllowanceManifest{
			WorkloadID:   "cross_route_check",
			WindowCellID: "131k_auto",
			SendInventory: []ProducerOccurrenceAllowance{{
				Kind:                  modelcall.ProducerCoordinator,
				ExpectedAttempts:      1,
				ExpectedSends:         1,
				MaxInputTokensPerSend: 131072,
				BudgetSource:          "compaction.yaml",
			}},
		}
		rep := ReconcileObservedAttempts(manifest, []ObservedWireAttempt{{
			TransportID:  "cross-1",
			Route:        "/chat/completions",
			RouteID:      "pc03-oai-route-b",
			Model:        "gpt-5.4",
			EndpointPath: "/chat/completions",
			ProducerKind: modelcall.ProducerCoordinator,
			StepIndex:    1,
			BodyDigest:   "abc12345",
			InputTokens:  resB.Bins.TotalInput,
			StatusCode:   http.StatusOK,
		}}, ReconcileOptions{
			AllowedRoutes:   []string{"/chat/completions"},
			AllowedRouteIDs: []string{"pc03-oai-route-a"},
			AllowedModels:   []string{"gpt-5.4"},
		})
		if !strings.Contains(strings.Join(rep.Violations, "\n"), "wrong route_id") {
			t.Fatalf("expected wrong route_id reconciliation violation, got %v", rep.Violations)
		}
	})

	t.Run("direct claude identical payload on different route at shared /messages has zero cross-route hit and rejects mismatch", func(t *testing.T) {
		clk := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 18, 5, 0, 0, time.UTC))
		sim := promptcachesim.NewSimulator(clk)
		counter := promptcachesim.NewFixtureCounter("pc03-cross-claude", func(s string) int { return max(1, len(s)/4) })
		claudePolicy := providerprofile.PromptCachePolicy{
			Profile: "anthropic",
			Mode:    providerprofile.PromptCacheExplicitBreakpoints,
			Lifetime: providerprofile.PromptCacheLifetime{
				Standing: providerprofile.CacheDuration(time.Hour),
				History:  providerprofile.CacheDuration(5 * time.Minute),
			},
		}
		claudeProf := promptcachesim.ResolveProfile(claudePolicy, promptcachesim.GrammarAnthropicMessages, "claude-sonnet-4-6")

		raw := []byte(`{
			"model": "claude-sonnet-4-6",
			"max_tokens": 256,
			"system": [{"type": "text", "text": "` + strings.Repeat("standing policy rule block ", 320) + `", "cache_control": {"type": "ephemeral", "ttl": "1h"}}],
			"messages": [{"role": "user", "content": [{"type": "text", "text": "identical user prompt"}]}]
		}`)

		// Warm route A.
		resA1, err := simulateAnthropicWireStrict(sim, raw, claudeProf, counter, promptcachesim.ParseOptions{}, "pc03-claude-route-a", "pc03-claude-route-a", "claude-sonnet-4-6")
		testutil.FailErr(t, "claude route A turn 1", err)
		if resA1.Bins.Read != 0 {
			t.Fatalf("cold claude route A expected Read=0, got %d", resA1.Bins.Read)
		}
		clk.Advance(5 * time.Second)

		// Same route A hits warm cache.
		resA2, err := simulateAnthropicWireStrict(sim, raw, claudeProf, counter, promptcachesim.ParseOptions{}, "pc03-claude-route-a", "pc03-claude-route-a", "claude-sonnet-4-6")
		testutil.FailErr(t, "claude route A turn 2", err)
		if resA2.Bins.Read == 0 {
			t.Fatal("same claude route A expected warm cache read > 0")
		}

		// Different route B at the exact same /messages path MUST NOT get a cross-route cache hit.
		resB, err := simulateAnthropicWireStrict(sim, raw, claudeProf, counter, promptcachesim.ParseOptions{}, "pc03-claude-route-b", "pc03-claude-route-b", "claude-sonnet-4-6")
		testutil.FailErr(t, "claude route B independent cell", err)
		if resB.Bins.Read != 0 {
			t.Fatalf("cross-route leak: claude route B got Read=%d from route A at shared /messages", resB.Bins.Read)
		}

		// Sending route B into a cell declared for route A MUST fail closed BEFORE simulation.
		if _, mismatchErr := simulateAnthropicWireStrict(sim, raw, claudeProf, counter, promptcachesim.ParseOptions{}, "pc03-claude-route-b", "pc03-claude-route-a", "claude-sonnet-4-6"); mismatchErr == nil || !strings.Contains(mismatchErr.Error(), "route mismatch") {
			t.Fatalf("expected fail-closed claude route mismatch before simulation, got %v", mismatchErr)
		}
	})

	t.Run("stable same-route reboot preserves warm cache reuse with distinct bootID correlation", func(t *testing.T) {
		const stableRouteID = "pc03-stable-reboot-route"
		clk := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 18, 10, 0, 0, time.UTC))
		sim := promptcachesim.NewSimulator(clk)
		counter := promptcachesim.NewFixtureCounter("pc03-stable-reboot", func(s string) int { return max(1, len(s)/4) })
		oaiPolicy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheAutomaticPrefix}
		oaiProf := promptcachesim.ResolveProfile(oaiPolicy, promptcachesim.GrammarOpenAIChat, "gpt-5.4", promptcachesim.WithResidency(pc03OpenAIResidency()))

		var mu sync.Mutex
		coordCalls := 0
		firstBoot2Read := 0
		var attempts []ObservedWireAttempt

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			lid, prod, stepIdx, routeID := extractRequestCorrelation(r)
			res, sErr := simulateOpenAIWireStrict(sim, raw, r.Header, oaiProf, counter, routeID, stableRouteID, "gpt-5.4")
			if sErr != nil {
				http.Error(w, sErr.Error(), http.StatusBadRequest)
				return
			}
			sum := sha256.Sum256(raw)
			mu.Lock()
			if prod == modelcall.ProducerCoordinator {
				coordCalls++
				if strings.HasPrefix(lid, "reboot-iso-boot2:") && firstBoot2Read == 0 {
					firstBoot2Read = res.Bins.Read
				}
			}
			n := coordCalls
			attempts = append(attempts, ObservedWireAttempt{
				TransportID:  lid,
				Route:        r.URL.Path,
				RouteID:      routeID,
				Model:        res.Model,
				EndpointPath: r.URL.Path,
				ProducerKind: prod,
				StepIndex:    stepIdx,
				BodyDigest:   hex.EncodeToString(sum[:8]),
				InputTokens:  res.Bins.TotalInput,
				StatusCode:   http.StatusOK,
			})
			mu.Unlock()
			clk.Advance(5 * time.Second)
			if prod != modelcall.ProducerCoordinator {
				writeOpenAIToolOrTextResponse(w, raw, fmt.Sprintf("chatcmpl_rb_u_%d", stepIdx), res, "", "", nil, "Same-route reboot session")
			} else if n == 1 {
				writeOpenAIToolOrTextResponse(w, raw, "chatcmpl_rb_1", res, "", "", nil, "Boot 1 warm answer.")
			} else {
				writeOpenAIToolOrTextResponse(w, raw, "chatcmpl_rb_2", res, "", "", nil, "Boot 2 same-route answer.")
			}
		}))
		t.Cleanup(srv.Close)

		storeDir := t.TempDir()
		wiring.CleanupBundledRuntime(t, filepath.Join(storeDir, "config"))
		workspaceDir := t.TempDir()
		var sessID string
		boot1OK := false

		t.Run("boot1", func(t *testing.T) {
			var h1 *wiring.Harness
			c1 := &re04ScreenedLoopbackClient{
				loopbackURL:  srv.URL,
				policy:       oaiPolicy,
				providerID:   stableRouteID,
				modelID:      "gpt-5.4",
				windowTokens: 131072,
				bootID:       "reboot-iso-boot1",
				registryFn: func() *llm.Registry {
					if h1 == nil || h1.Sessions == nil || h1.Sessions.Manager == nil {
						return nil
					}
					return h1.Sessions.Manager.Coordinator.Model.LLMService.Registry
				},
			}
			h1 = wiring.BuildForTestAt(t, storeDir, wiring.WithLLMClient(c1), wiring.WithUtilityCallsPolicy(llm.UtilityCallsDisabled))
			c1.RegisterEager(t, h1, compaction.WindowSourceAuto, 20)
			askMode := api.SessionModeAsk
			sess, err := h1.CreateHarnessSession(t, api.CreateSessionRequest{Mode: &askMode, ProviderID: c1.providerID, Model: c1.modelID}, workspaceDir)
			testutil.FailErr(t, "create session", err)
			sessID = sess.ID
			ctx, cancel := context.WithTimeout(h1.OwnerCtx(t, context.Background()), 30*time.Second)
			defer cancel()
			verifySessionAndPlannerBinding(t, ctx, h1, sessID, c1, compaction.WindowSourceAuto)
			_, err = h1.Sessions.Manager.Submissions.Prompt(ctx, sessID, "Warm Boot 1 prompt.")
			testutil.FailErr(t, "boot1 prompt", err)
			waitForAssistantText(t, ctx, h1, sessID, "Boot 1 warm answer", 20*time.Second)
			boot1OK = true
		})
		if !boot1OK || sessID == "" {
			t.Fatal("aborting boot2: boot1 failed")
		}

		var h2 *wiring.Harness
		c2 := &re04ScreenedLoopbackClient{
			loopbackURL:  srv.URL,
			policy:       oaiPolicy,
			providerID:   stableRouteID,
			modelID:      "gpt-5.4",
			windowTokens: 131072,
			bootID:       "reboot-iso-boot2",
			registryFn: func() *llm.Registry {
				if h2 == nil || h2.Sessions == nil || h2.Sessions.Manager == nil {
					return nil
				}
				return h2.Sessions.Manager.Coordinator.Model.LLMService.Registry
			},
		}
		h2 = wiring.BuildForTestAt(t, storeDir, wiring.WithLLMClient(c2), wiring.WithUtilityCallsPolicy(llm.UtilityCallsDisabled))
		c2.RegisterEager(t, h2, compaction.WindowSourceAuto, 20)
		ctx, cancel := context.WithTimeout(h2.OwnerCtx(t, context.Background()), 30*time.Second)
		defer cancel()
		verifySessionAndPlannerBinding(t, ctx, h2, sessID, c2, compaction.WindowSourceAuto)
		_, err := h2.Sessions.Manager.Submissions.Prompt(ctx, sessID, "Continue on Boot 2 same route.")
		testutil.FailErr(t, "boot2 prompt", err)
		waitForAssistantText(t, ctx, h2, sessID, "Boot 2 same-route answer", 20*time.Second)

		mu.Lock()
		observed := append([]ObservedWireAttempt(nil), attempts...)
		gotFirstBoot2Read := firstBoot2Read
		mu.Unlock()

		if gotFirstBoot2Read == 0 {
			t.Fatal("expected warm cache hit on Boot 2 first dispatch for same stable RouteID")
		}
		var coordObserved []ObservedWireAttempt
		for _, att := range observed {
			if att.ProducerKind == modelcall.ProducerCoordinator {
				coordObserved = append(coordObserved, att)
			}
		}
		if len(coordObserved) != 2 || !strings.HasPrefix(coordObserved[0].TransportID, "reboot-iso-boot1:") || !strings.HasPrefix(coordObserved[1].TransportID, "reboot-iso-boot2:") {
			t.Fatalf("expected distinct boot1/boot2 coordinator correlation prefixes, got coord=%+v (all=%+v)", coordObserved, observed)
		}
		manifest := AllowanceManifest{
			WorkloadID:   "same_route_reboot",
			WindowCellID: "131k_auto",
			SendInventory: []ProducerOccurrenceAllowance{
				{
					Kind:                  modelcall.ProducerCoordinator,
					ExpectedAttempts:      2,
					ExpectedSends:         2,
					MaxInputTokensPerSend: 131072,
					BudgetSource:          "compaction.yaml",
				},
				{
					Kind:                  modelcall.ProducerSessionTitle,
					Purpose:               "session_title",
					ExpectedAttempts:      1,
					ExpectedSends:         1,
					MaxInputTokensPerSend: 131072,
					BudgetSource:          "route_residual_capacity",
				},
			},
		}
		rep := ReconcileObservedAttempts(manifest, observed, ReconcileOptions{
			AllowedRoutes:      []string{"/chat/completions"},
			AllowedRouteIDs:    []string{stableRouteID},
			AllowedModels:      []string{"gpt-5.4"},
			EnforceExactCounts: true,
		})
		if len(rep.Violations) > 0 {
			t.Fatalf("same-route reboot reconciliation failed: %v", rep.Violations)
		}
	})
}
