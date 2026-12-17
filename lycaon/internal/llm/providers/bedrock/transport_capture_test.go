package bedrock

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBedrockTransportCaptureRecordsSDKWireAndCountsEachSend(t *testing.T) {
	var hits atomic.Int32
	var mu sync.Mutex
	var rawBodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		rawBodies = append(rawBodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"message":"temporary"}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"output":{"message":{"role":"assistant","content":[{"text":"bedrock-ok"}]}},
			"stopReason":"end_turn",
			"usage":{"inputTokens":200,"outputTokens":10,"cacheReadInputTokens":150,"cacheWriteInputTokens":50}
		}`))
	}))
	defer srv.Close()

	p := New("bedrock-test", "us-east-1", "", []modelinfo.Entry{{ID: "anthropic.claude-sonnet-4-5"}}).
		WithEndpoint(srv.URL).
		WithPromptCache(providerprofile.PromptCachePolicy{
			Mode:   providerprofile.PromptCacheExplicitBreakpoints,
			Bridge: providerprofile.PromptCacheBridge{MaxSlots: 4, MinPrefixTokens: providerprofile.PrefixMinimum{Unpublished: true}},
		}).
		WithHTTPRetry(providerretry.ProviderHTTPRetry{
			Capacity: &providerretry.ProviderCapacityMapping{Statuses: []int{http.StatusServiceUnavailable}},
		}.BindCapacitySchedule(providerretry.CapacityRetrySchedule{
			WindowMs: 30000, InitialBackoffMs: 1, MaxBackoffMs: 2,
		}))
	defer p.CloseIdleConnections()

	capture := &modelcall.RequestControlCapture{Wire: &modelcall.WireCapture{}}

	req := modelcall.CompletionRequest{
		Model:          "anthropic.claude-sonnet-4-5",
		ControlCapture: capture,
		Tools: []tools.ToolMeta{{
			Name:        "configure",
			Description: "configure cache",
			ArgsSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"cachePoint": map[string]any{"type": "string"},
				},
			},
		}},
		Messages: []api.Message{
			{ID: "sys", Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "u1", Ord: 1, Role: api.MessageRoleUser, Content: "hello", PromptCacheBreakpoint: api.PromptCacheTierHistory},
		},
		Provenance: &modelcall.PromptProvenance{
			Sources: []modelcall.PromptSourceEntry{
				{SourceID: "tool:configure", Tier: modelcall.PromptSourceTierTools, MessageIndex: -1},
				{SourceID: "standing:sys", Tier: modelcall.PromptSourceTierStanding, MessageIndex: 0},
				{SourceID: "history:u1", Tier: modelcall.PromptSourceTierHistory, OrdFrom: 1, OrdThrough: 1, MessageIndex: 1},
			},
		},
	}

	comp, err := p.Complete(context.Background(), req)
	testutil.FailErr(t, "bedrock Complete", err)
	if comp == nil || comp.Content != "bedrock-ok" {
		t.Fatalf("unexpected completion: %+v", comp)
	}

	if capture.SerializationCount() != 1 {
		t.Fatalf("SerializationCount = %d, want 1", capture.SerializationCount())
	}
	if capture.PhysicalAttemptCount() != 2 {
		t.Fatalf("PhysicalAttemptCount = %d, want 2", capture.PhysicalAttemptCount())
	}
	mu.Lock()
	bodies := rawBodies
	mu.Unlock()
	if len(bodies) != 2 || !strings.Contains(string(bodies[0]), `"cachePoint"`) || string(bodies[0]) != string(bodies[1]) {
		t.Fatalf("expected the same SDK-serialized Bedrock Converse JSON with cachePoint on both sends, got %d bodies", len(bodies))
	}

	// Normalized ModelInput must strip transport cachePoint blocks while preserving
	// the nested toolConfig inputSchema property named cachePoint.
	segments := capture.ModelInput()
	if len(segments) != 3 {
		t.Fatalf("expected 3 normalized segments (tool, system, message), got %d", len(segments))
	}
	if !strings.Contains(string(segments[0].Text), `"cachePoint"`) {
		t.Fatalf("nested toolConfig inputSchema cachePoint was stripped: %s", segments[0].Text)
	}
	if strings.Contains(string(segments[1].Text), `"cachePoint"`) || strings.Contains(string(segments[2].Text), `"cachePoint"`) {
		t.Fatalf("transport cachePoint block survived normalization: sys=%s msg=%s", segments[1].Text, segments[2].Text)
	}
}

func TestBedrockMergedSystemStampsPerSourceFragmentDigests(t *testing.T) {
	req1 := modelcall.CompletionRequest{
		Model: "anthropic.claude-sonnet-4-5",
		Messages: []api.Message{
			{ID: "core", Role: api.MessageRoleSystem, Content: "core-v1\n"},
			{ID: "agents", Role: api.MessageRoleSystem, Content: "agents-unchanged\n", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "u1", Role: api.MessageRoleUser, Content: "hello"},
		},
		Provenance: &modelcall.PromptProvenance{
			Sources: []modelcall.PromptSourceEntry{
				{SourceID: "standing:core", Tier: modelcall.PromptSourceTierStanding, RowKind: "system", MessageIndex: 0},
				{SourceID: "standing:agents", Tier: modelcall.PromptSourceTierStanding, RowKind: "system", MessageIndex: 1},
				{SourceID: "history:u1", Tier: modelcall.PromptSourceTierHistory, RowKind: "user", MessageIndex: 2},
			},
		},
	}
	req2 := req1
	req2.Messages = append([]api.Message(nil), req1.Messages...)
	req2.Messages[0].Content = "core-v2\n"
	req2.Provenance = req1.Provenance.Clone()

	p := New("bedrock-merge", "us-east-1", "", []modelinfo.Entry{{ID: "anthropic.claude-sonnet-4-6-v1:0"}})
	p.buildConverseInputWithProvenance(&req1, "anthropic.claude-sonnet-4-6-v1:0")
	p.buildConverseInputWithProvenance(&req2, "anthropic.claude-sonnet-4-6-v1:0")

	// Verify ExpectedMergedDigest matches exact Bedrock wire JSON (preserving trailing newlines).
	cap1 := &modelcall.RequestControlCapture{}
	wire1 := `{"system":[{"text":"core-v1\n\n\nagents-unchanged\n"}],"messages":[{"role":"user","content":[{"text":"hello"}]}]}`
	cap1.RecordDispatchWithDialect(req1, modelcall.WireDialectBedrock, []byte(wire1))
	sys1 := cap1.Provenance().WireBlocks[0]
	if sys1.ContentDigest != sys1.ExpectedMergedDigest {
		t.Fatalf("bedrock merged system digest mismatch on identical replay with trailing newline: actual=%x expected=%x", sys1.ContentDigest, sys1.ExpectedMergedDigest)
	}
	sys2 := req2.Provenance.WireBlocks[0]
	if len(sys1.Sources) != 2 || len(sys2.Sources) != 2 {
		t.Fatalf("expected 2 merged system spans, got %d and %d", len(sys1.Sources), len(sys2.Sources))
	}
	if sys1.Sources[0].FragmentDigest == ([32]byte{}) || sys1.Sources[0].FragmentDigest == sys2.Sources[0].FragmentDigest {
		t.Fatalf("edited merged source fragment digest did not change")
	}
	if sys1.Sources[1].FragmentDigest == ([32]byte{}) || sys1.Sources[1].FragmentDigest != sys2.Sources[1].FragmentDigest {
		t.Fatalf("unchanged merged neighbor fragment digest changed or zero")
	}
	// Verify adapter-only drift (e.g. stripped newline) diverges from ExpectedMergedDigest.
	capDrift := &modelcall.RequestControlCapture{}
	wireDrift := `{"system":[{"text":"core-v1\n\nagents-unchanged"}],"messages":[{"role":"user","content":[{"text":"hello"}]}]}`
	capDrift.RecordDispatchWithDialect(req1, modelcall.WireDialectBedrock, []byte(wireDrift))
	sysDrift := capDrift.Provenance().WireBlocks[0]
	if sysDrift.ContentDigest == sysDrift.ExpectedMergedDigest {
		t.Fatalf("expected adapter-only whitespace drift to diverge from ExpectedMergedDigest")
	}
}
