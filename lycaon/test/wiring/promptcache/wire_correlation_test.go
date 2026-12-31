package promptcache

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
	"github.com/lycaon/lycaon/test/wiring"
)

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

func openAIResidency() promptcachesim.ResidencyScenario {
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

type wireCorrelation struct {
	logicalID string
	producer  modelcall.SessionProducerKind
	step      int
	routeID   string
	sessionID string
}

type wireCorrelationCtxKey struct{}

const (
	corrTokenPrefix    = "fixture-corr|"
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

// screenedLoopbackClient registers ONE stable per-cell provider eagerly on
// the host llm.Registry before session creation and planning on each boot with
// the cell's declared physical context window, correlates each concurrent
// request via context-bound bearer metadata without changing provider identity
// or rewriting req.Model, and rejects missing production ProducerKind or CallID
// fail-closed.
type screenedLoopbackClient struct {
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

func (c *screenedLoopbackClient) CloseIdleConnections() {
	if c != nil && c.rawProv != nil {
		c.rawProv.CloseIdleConnections()
	}
}

// correlatingProvider wraps the real openaicompat.Provider registered on
// LLMService.Registry so production RoutingClient -> Registry.StreamWithSelection
// -> decorateProvider dispatches carry strict ProducerKind/CallID validation
// and context-bound correlation headers without mutating req.Model.
type correlatingProvider struct {
	*openaicompat.Provider
	routeID string
	bootID  string
	seq     *atomic.Int64
}

func (p *correlatingProvider) attachCorrelation(ctx context.Context, req modelcall.CompletionRequest) (context.Context, error) {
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
	recordSentLayout(p.routeID, bootPrefix+":"+callID, req)
	return withWireCorrelation(ctx, wireCorrelation{
		logicalID: bootPrefix + ":" + callID,
		producer:  prodKind,
		step:      step,
		routeID:   p.routeID,
		sessionID: strings.TrimSpace(req.Debug.SessionID),
	}), nil
}

func (p *correlatingProvider) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	cctx, err := p.attachCorrelation(ctx, req)
	if err != nil {
		return nil, err
	}
	return p.Provider.Complete(cctx, req)
}

func (p *correlatingProvider) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	cctx, err := p.attachCorrelation(ctx, req)
	if err != nil {
		return nil, err
	}
	return p.Provider.Stream(cctx, req)
}

// RegisterEager binds the stable per-cell route, declared physical window, and
// limits lookup onto the host BEFORE session creation and planning run, and
// clears LYCAON_LLM_MOCK/LYCAON_LLM_MANUAL so production RoutingClient routes
// through LLMService.Router -> Registry.StreamWithSelection -> correlatingProvider.
func (c *screenedLoopbackClient) RegisterEager(t *testing.T, h *wiring.Harness, windowSource string, maxIterations int) {
	t.Helper()
	t.Setenv("LYCAON_LLM_MOCK", "")
	t.Setenv("LYCAON_LLM_MANUAL", "")
	if h.Sessions.Manager.Coordinator.Model.LLMService.UtilityCallsEnabled() {
		t.Fatal("fail-closed: the host must be booted with wiring.WithUtilityCallsPolicy(llm.UtilityCallsDisabled)")
	}

	reg := c.registryFn()
	if reg == nil {
		t.Fatal("fail-closed: llm.Registry unavailable during eager route registration")
	}
	provID := strings.TrimSpace(c.providerID)
	if provID == "" {
		provID = "fixture-openai-route"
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
	wrapped := &correlatingProvider{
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
	h.Sessions.Manager.Limits.SetProvider(limitstest.Iterations(maxIterations))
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
func verifySessionAndPlannerBinding(t *testing.T, ctx context.Context, h *wiring.Harness, sessID string, client *screenedLoopbackClient, windowSource string) *api.Session {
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

	gotCfg, lookupErr := h.Sessions.Manager.Limits.Compaction(ctx, persisted)
	if lookupErr != nil {
		t.Fatal(lookupErr)
	}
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

func (c *screenedLoopbackClient) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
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

func (c *screenedLoopbackClient) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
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
