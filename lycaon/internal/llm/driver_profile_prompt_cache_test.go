package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// shippedPromptCache loads the provider kind catalog and installs its model
// rules, as a catalog reload does.
func shippedPromptCache(t *testing.T) map[string]providerprofile.PromptCachePolicy {
	t.Helper()
	cfg, err := LoadProviderConfig()
	if err != nil {
		testutil.FailErr(t, "load provider kind catalog", err)
	}
	providerprofile.SetPromptCacheRules(cfg.ModelPromptCache)
	t.Cleanup(func() { providerprofile.SetPromptCacheRules(nil) })
	out := make(map[string]providerprofile.PromptCachePolicy, len(cfg.Providers))
	for _, p := range cfg.Providers {
		out[p.Kind] = p.PromptCache
	}
	return out
}

func TestShippedPromptCachePolicyPerKind(t *testing.T) {
	policies := shippedPromptCache(t)
	cases := []struct {
		kind      string
		mode      providerprofile.PromptCacheStyle
		coldAfter time.Duration
	}{
		{"anthropic", providerprofile.PromptCacheExplicitBreakpoints, time.Hour},
		{"openai", providerprofile.PromptCacheAutomaticPrefix, 10 * time.Minute},
		{"azure", providerprofile.PromptCacheAutomaticPrefix, 10 * time.Minute},
		{"fireworks", providerprofile.PromptCacheAutomaticPrefix, 6 * time.Minute},
		{"deepinfra", providerprofile.PromptCacheAutomaticPrefix, 0},
		{"openrouter", providerprofile.PromptCacheAutomaticPrefix, 10 * time.Minute},
		{"gemini", providerprofile.PromptCacheAutomaticPrefix, 0},
		{"together", providerprofile.PromptCacheAutomaticPrefix, 0},
		{"vertex", providerprofile.PromptCacheAutomaticPrefix, 0},
		{"vertex-express", providerprofile.PromptCacheAutomaticPrefix, 0},
		{"cloudflare-workers-ai", providerprofile.PromptCacheAutomaticPrefix, 0},
		{"scaleway", providerprofile.PromptCacheAutomaticPrefix, 0},
		{"cerebras", providerprofile.PromptCacheAutomaticPrefix, 0},
		{"doubleword", providerprofile.PromptCacheAutomaticPrefix, 0},
		{"litellm-proxy", providerprofile.PromptCacheAutomaticPrefix, 0},
		{"bedrock", providerprofile.PromptCacheAutomaticPrefix, 0},
		{"ollama", providerprofile.PromptCacheLocalKV, 0},
		{"lmstudio", providerprofile.PromptCacheLocalKV, 0},
		{"omlx", providerprofile.PromptCacheLocalKV, 0},
		{"openai-compatible", providerprofile.PromptCacheLocalKV, 0},
		{"mistral", providerprofile.PromptCacheNone, 0},
	}
	if len(cases) != len(policies) {
		t.Fatalf("catalog has %d provider kinds, test covers %d", len(policies), len(cases))
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			policy, ok := policies[tc.kind]
			if !ok {
				t.Fatalf("no policy for kind %q", tc.kind)
			}
			if policy.Mode != tc.mode {
				t.Fatalf("mode = %q, want %q", policy.Mode, tc.mode)
			}
			if got := policy.StandingColdAfter(); got != tc.coldAfter {
				t.Fatalf("standing cold after = %v, want %v", got, tc.coldAfter)
			}
		})
	}
}

func TestShippedPromptCacheModelRules(t *testing.T) {
	policies := shippedPromptCache(t)
	claude := func(minimum providerprofile.PrefixMinimum) providerprofile.PromptCacheBridge {
		return providerprofile.PromptCacheBridge{MaxSlots: 4, Lookback: 20, CollapseToolRuns: true, MinPrefixTokens: minimum}
	}
	tokens := func(n int) providerprofile.PrefixMinimum { return providerprofile.PrefixMinimum{Tokens: n} }
	unpublished := providerprofile.PrefixMinimum{Unpublished: true}
	cases := []struct {
		name, kind, model string
		mode              providerprofile.PromptCacheStyle
		marker            providerprofile.PromptCacheMarker
		retention         string
		standing, history time.Duration
		coldAfter         time.Duration
		bridge            providerprofile.PromptCacheBridge
	}{
		{name: "anthropic fifth-generation minimum", kind: "anthropic", model: "claude-opus-5-5", mode: providerprofile.PromptCacheExplicitBreakpoints, standing: time.Hour, history: 5 * time.Minute, coldAfter: time.Hour, bridge: claude(tokens(512))},
		{name: "anthropic sonnet 4.6 minimum", kind: "anthropic", model: "claude-sonnet-4-6", mode: providerprofile.PromptCacheExplicitBreakpoints, standing: time.Hour, history: 5 * time.Minute, coldAfter: time.Hour, bridge: claude(tokens(1024))},
		{name: "anthropic opus 4.7 minimum", kind: "anthropic", model: "claude-opus-4-7", mode: providerprofile.PromptCacheExplicitBreakpoints, standing: time.Hour, history: 5 * time.Minute, coldAfter: time.Hour, bridge: claude(tokens(2048))},
		{name: "anthropic opus 4.6 minimum", kind: "anthropic", model: "claude-opus-4-6", mode: providerprofile.PromptCacheExplicitBreakpoints, standing: time.Hour, history: 5 * time.Minute, coldAfter: time.Hour, bridge: claude(tokens(4096))},
		{name: "anthropic unlisted model", kind: "anthropic", model: "claude-unlisted", mode: providerprofile.PromptCacheExplicitBreakpoints, standing: time.Hour, history: 5 * time.Minute, coldAfter: time.Hour, bridge: claude(unpublished)},
		{name: "bedrock opus 4.7 minimum", kind: "bedrock", model: "us.anthropic.claude-opus-4-7", mode: providerprofile.PromptCacheExplicitBreakpoints, standing: time.Hour, history: 5 * time.Minute, coldAfter: time.Hour, bridge: claude(tokens(4096))},
		{name: "openai breakpoint line", kind: "openai", model: "gpt-5.6-sol", mode: providerprofile.PromptCacheAutomaticPrefix, marker: providerprofile.PromptCacheMarkerBreakpoint, coldAfter: 30 * time.Minute},
		{name: "openai later major", kind: "openai", model: "gpt-6-astra", mode: providerprofile.PromptCacheAutomaticPrefix, marker: providerprofile.PromptCacheMarkerBreakpoint, coldAfter: 30 * time.Minute},
		{name: "openai extended retention", kind: "openai", model: "gpt-5.5-pro", mode: providerprofile.PromptCacheAutomaticPrefix, retention: "24h", coldAfter: 30 * time.Minute},
		{name: "openai bare gpt-5 exact", kind: "openai", model: "gpt-5", mode: providerprofile.PromptCacheAutomaticPrefix, retention: "24h", coldAfter: 30 * time.Minute},
		{name: "openai gpt-5 mini keeps the profile", kind: "openai", model: "gpt-5-mini", mode: providerprofile.PromptCacheAutomaticPrefix, coldAfter: 10 * time.Minute},
		{name: "azure retention by deployment", kind: "azure", model: "gpt-4.1", mode: providerprofile.PromptCacheAutomaticPrefix, retention: "24h", coldAfter: 30 * time.Minute},
		{name: "azure takes no breakpoint", kind: "azure", model: "gpt-5.6-sol", mode: providerprofile.PromptCacheAutomaticPrefix, coldAfter: 10 * time.Minute},
		{name: "openrouter anthropic", kind: "openrouter", model: "anthropic/claude-sonnet-5", mode: providerprofile.PromptCacheAutomaticPrefix, marker: providerprofile.PromptCacheMarkerCacheControl, coldAfter: 5 * time.Minute},
		{name: "openrouter openai line", kind: "openrouter", model: "openai/gpt-5.6-sol", mode: providerprofile.PromptCacheAutomaticPrefix, marker: providerprofile.PromptCacheMarkerBreakpoint, coldAfter: 10 * time.Minute},
		{name: "openrouter older openai", kind: "openrouter", model: "openai/gpt-5.5", mode: providerprofile.PromptCacheAutomaticPrefix, coldAfter: 10 * time.Minute},
		{name: "openrouter gemini", kind: "openrouter", model: "google/gemini-3-pro", mode: providerprofile.PromptCacheAutomaticPrefix, marker: providerprofile.PromptCacheMarkerCacheControl, coldAfter: 10 * time.Minute},
		{name: "bedrock current claude", kind: "bedrock", model: "us.anthropic.claude-sonnet-5", mode: providerprofile.PromptCacheExplicitBreakpoints, standing: time.Hour, history: 5 * time.Minute, coldAfter: time.Hour, bridge: claude(tokens(1024))},
		{name: "bedrock five-minute claude", kind: "bedrock", model: "anthropic.claude-3-5-sonnet-20241022-v2:0", mode: providerprofile.PromptCacheExplicitBreakpoints, standing: 5 * time.Minute, history: 5 * time.Minute, coldAfter: 5 * time.Minute, bridge: claude(tokens(1024))},
		{name: "bedrock legacy claude", kind: "bedrock", model: "anthropic.claude-3-haiku-20240307-v1:0", mode: providerprofile.PromptCacheAutomaticPrefix},
		{name: "bedrock nova checkpoints without a lifetime", kind: "bedrock", model: "us.amazon.nova-2-lite-v1:0", mode: providerprofile.PromptCacheExplicitBreakpoints, coldAfter: 5 * time.Minute, bridge: providerprofile.PromptCacheBridge{MaxSlots: 4, MinPrefixTokens: tokens(1000), MaxPrefixTokens: 20000}},
		{name: "bedrock other family", kind: "bedrock", model: "us.meta.llama3-3-70b-instruct-v1:0", mode: providerprofile.PromptCacheAutomaticPrefix},
		{name: "litellm reads the catalog", kind: "litellm-proxy", model: "claude", mode: providerprofile.PromptCacheAutomaticPrefix, marker: providerprofile.PromptCacheMarkerCatalog},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := policies[tc.kind].ForModel(tc.model)
			if got.Mode != tc.mode || got.Marker != tc.marker || got.Retention != tc.retention {
				t.Fatalf("policy = mode %q marker %q retention %q, want %q %q %q", got.Mode, got.Marker, got.Retention, tc.mode, tc.marker, tc.retention)
			}
			if got.Lifetime.Standing.Duration() != tc.standing || got.Lifetime.History.Duration() != tc.history {
				t.Fatalf("lifetime = %v/%v, want %v/%v", got.Lifetime.Standing.Duration(), got.Lifetime.History.Duration(), tc.standing, tc.history)
			}
			if cold := got.StandingColdAfter(); cold != tc.coldAfter {
				t.Fatalf("standing cold after = %v, want %v", cold, tc.coldAfter)
			}
			if got.Bridge != tc.bridge {
				t.Fatalf("bridge = %+v, want %+v", got.Bridge, tc.bridge)
			}
		})
	}
}

// Device rules overlay only the fields they set: one that turns on explicit
// breakpoints keeps the catalog's bridge for that model, its minimum may
// replace only the minimum, and a model the catalog gives no bridge gets none.
func TestDeviceRulesKeepTheCatalogBridge(t *testing.T) {
	ship, err := LoadProviderConfig()
	testutil.FailErr(t, "load provider kind catalog", err)
	var bedrock providerprofile.PromptCachePolicy
	for _, p := range ship.Providers {
		if p.Kind == "bedrock" {
			bedrock = p.PromptCache
		}
	}
	explicit := "    mode: explicit_breakpoints\n    lifetime: {standing: 1h, history: 5m}\n"
	local := "model_prompt_cache:\n" +
		"  - profiles: [bedrock]\n    match: [\"anthropic.claude-opus-4-6\"]\n" + explicit +
		"  - profiles: [bedrock]\n    match: [\"anthropic.claude-sonnet-4-6\"]\n" + explicit + "    min_prefix_tokens: 3000\n" +
		"  - profiles: [bedrock]\n    match: [\"meta.llama\"]\n" + explicit
	localPath := filepath.Join(t.TempDir(), "providers.local.yaml")
	writeProvidersLocal(t, localPath, []byte(local))
	t.Cleanup(func() { providerprofile.SetPromptCacheRules(nil) })
	_, err = NewProviderCatalogAt(localPath)
	testutil.FailErr(t, "load device rules", err)

	claude := providerprofile.PromptCacheBridge{MaxSlots: 4, Lookback: 20, CollapseToolRuns: true}
	cases := []struct {
		model   string
		minimum providerprofile.PrefixMinimum
		bridged bool
	}{
		{"us.anthropic.claude-opus-4-6-v1:0", providerprofile.PrefixMinimum{Tokens: 4096}, true},
		{"us.anthropic.claude-sonnet-4-6-v1:0", providerprofile.PrefixMinimum{Tokens: 3000}, true},
		{"us.meta.llama3-3-70b-instruct-v1:0", providerprofile.PrefixMinimum{}, false},
	}
	for _, tc := range cases {
		got := bedrock.ForModel(tc.model)
		want := providerprofile.PromptCacheBridge{}
		if tc.bridged {
			want = claude
			want.MinPrefixTokens = tc.minimum
		}
		if got.Mode != providerprofile.PromptCacheExplicitBreakpoints || got.Bridge != want {
			t.Fatalf("%s: mode %q bridge %+v, want explicit with %+v", tc.model, got.Mode, got.Bridge, want)
		}
	}
}

// A released device rule with request_marker loads through the local
// providers file, warns once with no successor, and renders the same wire body
// as the rule without it: both cache parts marked, no request-level marker.
func TestReleasedRequestMarkerRuleRendersTheSameMarkedParts(t *testing.T) {
	const model = "anthropic/claude-sonnet-5"
	const rule = "providers:\n  - id: openrouter\n    kind: openrouter\n    models:\n      - id: " + model + "\n" +
		"model_prompt_cache:\n  - profiles: [openrouter]\n    match: [\"anthropic/\"]\n    marker: cache_control\n"
	req := modelcall.CompletionRequest{
		Messages: []api.Message{
			{Role: api.MessageRoleSystem, Content: "stable", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{Role: api.MessageRoleUser, Content: "go", PromptCacheBreakpoint: api.PromptCacheTierHistory},
			{Role: api.MessageRoleSystem, Content: "volatile"},
		},
		Debug: modelcall.RequestDebug{SessionID: "sess-device"},
	}
	t.Cleanup(func() { providerprofile.SetPromptCacheRules(nil) })
	render := func(local string, wantNotices int) []byte {
		t.Helper()
		_, notices, err := decodeDeviceProviderConfig([]byte(local))
		testutil.FailErr(t, "decode device file", err)
		if len(notices) != wantNotices {
			t.Fatalf("retired key notices = %+v, want %d", notices, wantNotices)
		}
		for _, notice := range notices {
			if notice.Location != "model_prompt_cache[0].request_marker" || notice.Key.Successor != "" {
				t.Fatalf("request_marker notice = %+v", notice)
			}
		}
		tmp := t.TempDir()
		localPath := filepath.Join(tmp, "providers.local.yaml")
		writeProvidersLocal(t, localPath, []byte(local))
		catalog, err := NewProviderCatalogAt(localPath)
		testutil.FailErr(t, "load device file", err)
		registry, err := fixtureRegistry(t, catalog, credentialstest.Open(t, filepath.Join(tmp, "credential-vault.age")), nil)
		testutil.FailErr(t, "new registry", err)
		registry.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
		_, body, err := registry.RenderRequest(t.Context(), "openrouter", model, req)
		testutil.FailErr(t, "render request", err)
		return body
	}
	without := render(rule, 0)
	with := render(rule+"    request_marker: true\n", 1)
	if !bytes.Equal(with, without) {
		t.Fatalf("body with request_marker = %s\nwithout = %s", with, without)
	}
	var wire struct {
		CacheControl json.RawMessage `json:"cache_control"`
		Messages     []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	testutil.FailErr(t, "decode request", json.Unmarshal(with, &wire))
	marked := 0
	for _, m := range wire.Messages {
		var parts []struct {
			CacheControl json.RawMessage `json:"cache_control"`
		}
		if json.Unmarshal(m.Content, &parts) != nil {
			continue
		}
		for _, part := range parts {
			if len(part.CacheControl) > 0 {
				marked++
			}
		}
	}
	if marked != 2 || len(wire.CacheControl) > 0 {
		t.Fatalf("part markers = %d, request marker = %s; want 2 and none: %s", marked, wire.CacheControl, with)
	}
}

func TestNewProviderForEntryAttachesItsPromptCachePolicy(t *testing.T) {
	policies := shippedPromptCache(t)
	for _, kind := range []string{"ollama", "anthropic", "fireworks", "gemini", "openrouter", "openai", "bedrock", "cloudflare-workers-ai", "scaleway", "cerebras"} {
		t.Run(kind, func(t *testing.T) {
			entry := CatalogEntry{ID: "p", Kind: kind, BaseURL: "http://localhost:1234/v1", PromptCache: policies[kind]}
			if kind == "cloudflare-workers-ai" {
				entry.BaseURL = "https://api.cloudflare.com/client/v4/accounts/acct-test/ai/v1"
			}
			if kind == "bedrock" {
				entry.BaseURL = "us-east-1"
			}
			reg, err := fixtureRegistry(t,
				mustTestProviderCatalog(t, entry),
				credentialstest.Open(t, t.TempDir()+"/credential-vault.age"), nil,
			)
			if err == nil {
				reg.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
			}
			if err != nil {
				testutil.FailErr(t, "new registry", err)
			}
			p, err := newProviderForEntry(context.Background(), entry, "key", reg.providerRetryPolicy(entry), reg.cloudflareUsage, reg.discoveryClient, nil)
			if err != nil {
				testutil.FailErr(t, "new provider for entry", err)
			}
			if got := p.Profile().PromptCache; got != policies[kind] {
				t.Fatalf("PromptCache = %+v, want %+v", got, policies[kind])
			}
		})
	}
}

func TestUnattachedDriverCachesNothing(t *testing.T) {
	var profile providerprofile.Profile
	if profile.PromptCache.Mode.Caches() || profile.PromptCache.Mode.WireValue() != string(providerprofile.PromptCacheNone) {
		t.Fatalf("zero policy = %q, want none", profile.PromptCache.Mode)
	}
}
