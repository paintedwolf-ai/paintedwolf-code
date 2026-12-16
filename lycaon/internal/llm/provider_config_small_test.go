package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"gopkg.in/yaml.v3"
)

func TestDeviceConfigFilesUnchangedByOpen(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", configDir)
	configtest.Overlay(t, map[config.Rel]string{config.ModelPolicy: emptyModelPolicyYAML})

	localYAML := `providers:
  - id: keep-me
    kind: ollama
    base_url: http://localhost:11434/v1
    models:
      - id: gemma
`
	policyYAML := `coordinator:
  provider_id: fireworks-1
  model: glm
lite:
  provider_id: ollama-1
  model: gemma4
agent_pool:
  selection: first
  models:
    - provider_id: fireworks-1
      model: glm
`
	localPath := filepath.Join(configDir, "providers.local.yaml")
	policyPath := filepath.Join(configDir, "model-policy.yaml")
	testutil.FailErr(t, "write providers", os.WriteFile(localPath, []byte(localYAML), 0o600))
	testutil.FailErr(t, "write policy", os.WriteFile(policyPath, []byte(policyYAML), 0o600))
	beforeLocal, err := os.ReadFile(localPath)
	testutil.FailErr(t, "read providers", err)
	beforePolicy, err := os.ReadFile(policyPath)
	testutil.FailErr(t, "read policy", err)

	catalog, err := NewProviderCatalog()
	testutil.FailErr(t, "open catalog", err)
	_, err = NewPolicyStore()
	testutil.FailErr(t, "open policy", err)
	_, err = fixtureRegistry(t, catalog, credentialstest.Open(t, filepath.Join(configDir, "credential-vault.age")), nil)
	testutil.FailErr(t, "open registry", err)

	afterLocal, err := os.ReadFile(localPath)
	testutil.FailErr(t, "reread providers", err)
	if string(afterLocal) != string(beforeLocal) {
		t.Fatalf("opening catalog/registry rewrote providers.local.yaml")
	}
	afterPolicy, err := os.ReadFile(policyPath)
	testutil.FailErr(t, "reread policy", err)
	if string(afterPolicy) != string(beforePolicy) {
		t.Fatalf("opening policy store rewrote model-policy.yaml")
	}
}

func TestCloudflareReadinessRequiresAccountAndKey(t *testing.T) {
	for _, tc := range []struct {
		name          string
		account       string
		key           string
		configuration string
		configured    bool
	}{
		{"placeholder with key", "YOUR_ACCOUNT_ID", "test-token", "invalid", false},
		{"lowercase placeholder", "your_account_id", "test-token", "invalid", false},
		{"empty account", "", "test-token", "invalid", false},
		{"account without key", "account-1", "", "valid", false},
		{"account with key", "account-1", "test-token", "valid", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := &Registry{}
			state, configured := registry.entryReadiness(t.Context(), CatalogEntry{
				Kind: "cloudflare-workers-ai", RequiresAPIKey: true,
				BaseURL: "https://api.cloudflare.com/client/v4/accounts/" + tc.account + "/ai/v1",
			}, tc.key)
			if state.Configuration != tc.configuration || configured != tc.configured {
				t.Fatalf("readiness = %+v, configured = %v; want configuration %s, configured %v",
					state, configured, tc.configuration, tc.configured)
			}
		})
	}
}

func TestCloudflarePlaceholderWithSavedKeyIsNotAssignable(t *testing.T) {
	catalog := mustCatalogCloneShipToLocal(t, `providers:
  - id: cloudflare-workers-ai-1
    kind: cloudflare-workers-ai
    base_url: https://api.cloudflare.com/client/v4/accounts/YOUR_ACCOUNT_ID/ai/v1
    requires_api_key: true
    models:
      - id: "@cf/meta/llama-3.1-8b-instruct"
`+MinimalShipHTTPRetryYAML)
	creds := credentialstest.Open(t, filepath.Join(t.TempDir(), "credential-vault.age"))
	testutil.FailErr(t, "save credential", creds.Set("cloudflare-workers-ai-1", "test-token"))
	registry, err := fixtureRegistry(t, catalog, creds, nil)
	if err == nil {
		registry.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
	}
	testutil.FailErr(t, "create registry", err)
	provider := providerMetaByID(t, registry.List(t.Context()), "cloudflare-workers-ai-1")
	if provider.Configured || provider.ReadyToAssign {
		t.Fatalf("placeholder provider is ready: configured=%v, assignable=%v",
			provider.Configured, provider.ReadyToAssign)
	}
	if !provider.CredentialPresent {
		t.Fatal("saved credential must remain visible while account setup is incomplete")
	}
}

func TestAvailabilityStreamPreservesCommittedHistoryAndControls(t *testing.T) {
	var mu sync.Mutex
	var requests [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read provider request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		requests = append(requests, body)
		attempt := len(requests)
		mu.Unlock()
		if attempt <= 12 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"message":"Unavailable"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Complete.\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	provider := openaicompat.New("fixture", server.URL, "", nil).WithHTTPRetry(availabilityTestPolicy())
	request := modelcall.CompletionRequest{Model: "candidate", MaxTokens: 16384, Messages: []api.Message{
		{Role: api.MessageRoleUser, Content: "Apply the requested change."},
		{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{
			ID: "committed-write", Name: "write", Args: map[string]any{"path": "result.txt", "content": "saved"},
		}}},
		{Role: api.MessageRoleTool, Content: "saved", ToolResult: &api.ToolResult{ToolCallID: "committed-write", Content: "saved"}},
	}}
	stream, err := provider.Stream(t.Context(), request)
	testutil.FailErr(t, "recover stream after server errors", err)
	completion, _, err := modelcall.CollectStream(stream)
	testutil.FailErr(t, "collect recovered completion", err)
	mu.Lock()
	defer mu.Unlock()
	if completion.Content != "Complete." || len(requests) != 13 {
		t.Fatalf("content=%q requests=%d", completion.Content, len(requests))
	}
	for _, body := range requests[1:] {
		if !bytes.Equal(body, requests[0]) {
			t.Fatal("availability retry changed the admitted request")
		}
	}
	var wire struct {
		Messages  []json.RawMessage `json:"messages"`
		MaxTokens int               `json:"max_tokens"`
	}
	testutil.FailErr(t, "decode retained request", json.Unmarshal(requests[0], &wire))
	if len(wire.Messages) != 3 || wire.MaxTokens != request.MaxTokens {
		t.Fatalf("history=%d output allowance=%d", len(wire.Messages), wire.MaxTokens)
	}
}

func availabilityTestPolicy() providerretry.ProviderHTTPRetry {
	return providerretry.ProviderHTTPRetry{MaxRetries: 2, MaxWaitMs: 10, BackoffMs: []int{1, 1},
		Statuses: []int{429, 500, 502, 503, 504}, WaitHeaders: []string{"Retry-After"},
		Availability: &providerretry.ProviderAvailabilityRetry{InitialMs: 1, MaxBackoffMs: 2}}
}

func TestLoadProviderConfigRejectsUnknownFields(t *testing.T) {
	configtest.Overlay(t, map[config.Rel]string{
		config.Providers: "providers:\n  - id: test\n    knid: test\n",
	})
	if _, err := LoadProviderConfig(); err == nil {
		t.Fatal("unknown provider field was accepted")
	}
}

func TestProviderCatalogRejectsUnknownLocalFields(t *testing.T) {
	stageShipProviders(t, "providers: []\n")
	localPath := filepath.Join(t.TempDir(), "providers.local.yaml")
	writeProvidersLocal(t, localPath, []byte("providers:\n  - id: test\n    knid: test\n"))
	if _, err := NewProviderCatalogAt(localPath); err == nil {
		t.Fatal("unknown local provider field was accepted")
	}
}

func TestProviderCatalogRejectsLocalRetryProfileWithoutKindTemplate(t *testing.T) {
	stageShipProviders(t, "providers: []\n")
	localPath := filepath.Join(t.TempDir(), "providers.local.yaml")
	writeProvidersLocal(t, localPath, []byte("providers:\n  - id: test\n    http_retry_profile: hosted\n"))
	if _, err := NewProviderCatalogAt(localPath); err == nil {
		t.Fatal("local retry profile selection was accepted")
	}
}

// The Ollama kind ships its parser rejection grammars, and a live instance
// built from the catalog carries them into the driver.
func TestOllamaKindAttachesShippedToolCallRejections(t *testing.T) {
	cfg, err := LoadProviderConfig()
	testutil.FailErr(t, "load provider catalog", err)
	ollama := providerByID(cfg.Providers, "ollama")
	if ollama == nil || ollama.ToolCallRejections.Profile != "ollama" || ollama.ToolCallRejections.IsZero() {
		t.Fatalf("ollama kind policy = %+v", ollama)
	}
	for _, provider := range cfg.Providers {
		if provider.ToolCallRejectionProfile != "" && provider.Kind != "ollama" {
			t.Errorf("provider %s declares parser rejections without a driver that reads them", provider.ID)
		}
	}
	entry, err := resolveLocalEntry(ProviderEntry{ID: "desktop", Kind: "ollama", BaseURL: "http://localhost:11434/v1"}, map[string]ProviderEntry{"ollama": *ollama})
	testutil.FailErr(t, "resolve local ollama", err)
	p, err := newProviderForEntry(context.Background(), entry, "", entry.HTTPRetry, nil, nil, nil)
	testutil.FailErr(t, "build ollama driver", err)
	cause := failure.ErrProviderToolCallUnparsed
	if typed := p.Profile().ToolCallRejections.Classify("desktop", "m", "unexpected end of JSON input", true, cause); typed == cause { //nolint:errorlint // identity: an unclassified cause is returned itself
		t.Fatal("driver lacks the kind's parser rejection grammar")
	}
}

func TestToolCallRejectionProfilesBelongToTheKindCatalog(t *testing.T) {
	ship := map[string]ProviderEntry{"ollama": {Kind: "ollama", ToolCallRejectionProfile: "ollama"}}
	if _, err := resolveLocalEntry(ProviderEntry{ID: "desktop", Kind: "ollama", ToolCallRejectionProfile: "custom"}, ship); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("mismatched local profile: %v", err)
	}
	if _, err := resolveLocalEntry(ProviderEntry{ID: "other", Kind: "unknown", ToolCallRejectionProfile: "ollama"}, ship); err == nil || !strings.Contains(err.Error(), "no provider kind template") {
		t.Fatalf("profile without a kind template: %v", err)
	}
	cfg := ProviderConfig{
		Providers:                 []ProviderEntry{{ID: "ollama", ToolCallRejectionProfile: "missing"}},
		ToolCallRejectionProfiles: map[string]providerprofile.ToolCallRejectionPolicy{},
	}
	if err := resolveProviderToolCallRejectionProfiles(&cfg); err == nil || !strings.Contains(err.Error(), "unknown tool_call_rejection_profile") {
		t.Fatalf("unknown profile: %v", err)
	}
	cfg.ToolCallRejectionProfiles["bad"] = providerprofile.ToolCallRejectionPolicy{}
	if err := resolveProviderToolCallRejectionProfiles(&cfg); err == nil || !strings.Contains(err.Error(), `"bad"`) {
		t.Fatalf("invalid profile: %v", err)
	}
}

// releasedKeyNode is one key of a document built from released key paths.
type releasedKeyNode struct {
	goType    string
	container string // "[]", "{}" or ""
	order     []string
	children  map[string]*releasedKeyNode
}

func (n *releasedKeyNode) child(name string) *releasedKeyNode {
	if n.children == nil {
		n.children = map[string]*releasedKeyNode{}
	}
	c, ok := n.children[name]
	if !ok {
		c = &releasedKeyNode{}
		n.children[name] = c
		n.order = append(n.order, name)
	}
	return c
}

func readReleasedLocalProviderKeys(t *testing.T) (*releasedKeyNode, int) {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "released-local-providers-keys.tsv"))
	testutil.FailErr(t, "open released keys", err)
	defer f.Close()
	root := &releasedKeyNode{}
	count := 0
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		path, goType, ok := strings.Cut(line, "\t")
		if !ok || !strings.HasPrefix(path, ".") {
			t.Fatalf("malformed released key line %q", line)
		}
		node := root
		segments := strings.Split(strings.TrimPrefix(path, "."), ".")
		for i, segment := range segments {
			name, container := segment, ""
			for _, suffix := range []string{"[]", "{}"} {
				if strings.HasSuffix(segment, suffix) {
					name, container = strings.TrimSuffix(segment, suffix), suffix
				}
			}
			node = node.child(name)
			if container != "" {
				node.container = container
			}
			if i == len(segments)-1 {
				node.goType = goType
			}
		}
		count++
	}
	testutil.FailErr(t, "read released keys", scanner.Err())
	return root, count
}

// yaml renders a node with one representative value per key.
func (n *releasedKeyNode) yaml() *yaml.Node {
	if len(n.children) == 0 {
		return releasedLeaf(n.goType)
	}
	fields := &yaml.Node{Kind: yaml.MappingNode}
	for _, name := range n.order {
		fields.Content = append(fields.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Value: name}, n.children[name].yaml())
	}
	switch n.container {
	case "[]":
		return &yaml.Node{Kind: yaml.SequenceNode, Content: []*yaml.Node{fields}}
	case "{}":
		return &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
			{Kind: yaml.ScalarNode, Value: "released"}, fields,
		}}
	}
	return fields
}

func releasedLeaf(goType string) *yaml.Node {
	goType = strings.TrimLeft(goType, "*")
	switch {
	case strings.HasPrefix(goType, "[]"):
		return &yaml.Node{Kind: yaml.SequenceNode, Style: yaml.FlowStyle}
	case strings.HasPrefix(goType, "map["):
		return &yaml.Node{Kind: yaml.MappingNode, Style: yaml.FlowStyle}
	case goType == "int" || goType == "float64":
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: "0"}
	case goType == "bool":
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "false"}
	case goType == "providerprofile.CacheDuration":
		return &yaml.Node{Kind: yaml.ScalarNode, Value: "5m"}
	}
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: ""}
}

// Every key a published release let a local providers file carry still
// decodes under the strict device decoder, so an upgraded device keeps its
// providers. Each retired key is removed with exactly one notice.
func TestReleasedLocalProviderKeysStillDecode(t *testing.T) {
	root, count := readReleasedLocalProviderKeys(t)
	if count == 0 {
		t.Fatal("no released local provider keys recorded")
	}
	doc := &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{root.yaml()}}
	notices := stripRetiredKeys(doc, retiredProviderConfigKeys)
	seen := map[string]int{}
	for _, notice := range notices {
		seen[notice.Key.Path]++
	}
	for _, key := range retiredProviderConfigKeys {
		if seen[key.Path] != 1 {
			t.Fatalf("retired key %s produced %d notices from the released corpus, want 1", key.Path, seen[key.Path])
		}
	}
	stripped, err := yaml.Marshal(doc)
	testutil.FailErr(t, "render released keys", err)
	if _, err := strictDecodeProviderConfig(stripped); err != nil {
		t.Fatalf("a released local providers key is neither decoded nor retired: %v\n%s", err, stripped)
	}
}

// releasedLocalProviders is the shape a v1.0.2 device file took: a complete
// inline http_retry whose capacity block carried its own schedule, and a
// turn-level hold beside the slot cooldown.
const releasedLocalProviders = `provider_capacity:
  hold:
    max_holds: 2
    wait_ms: [20000, 20000]
    max_wait_ms: 45000
  cooldown:
    overloaded_ms: 30000
    silent_ms: 60000
providers:
  - id: anthropic-direct
    kind: anthropic
    base_url: https://api.anthropic.com
    api_key_env: ANTHROPIC_API_KEY
    models:
      - id: claude-released
        context_length: 200000
    http_retry:
      rate_limit:
        adaptive: true
        scope: provider
        initial_ms: 5000
        max_backoff_ms: 300000
        recovery_successes: 4
      max_retries: 2
      max_wait_ms: 60000
      backoff_ms: [1000, 2000]
      statuses: [429, 500, 502, 504]
      wait_headers: [Retry-After]
      capacity:
        max_retries: 2
        max_wait_ms: 60000
        backoff_ms: [2000, 8000]
        statuses: [503, 529]
        wait_headers: [Retry-After]
`

// A released device file loads through the catalog and resolves the same
// providers and capacity policy as the file without its retired keys.
func TestReleasedLocalProvidersResolveAsWithoutRetiredKeys(t *testing.T) {
	without := releasedLocalProviders
	for _, retired := range []string{
		"  hold:\n    max_holds: 2\n    wait_ms: [20000, 20000]\n    max_wait_ms: 45000\n",
		"        max_retries: 2\n        max_wait_ms: 60000\n        backoff_ms: [2000, 8000]\n",
	} {
		if !strings.Contains(without, retired) {
			t.Fatalf("released fixture lacks %q", retired)
		}
		without = strings.Replace(without, retired, "", 1)
	}
	releasedPath := filepath.Join(t.TempDir(), "providers.local.yaml")
	load := func(localPath, body string) *ProviderCatalog {
		t.Helper()
		writeProvidersLocal(t, localPath, []byte(body))
		catalog, err := NewProviderCatalogAt(localPath)
		testutil.FailErr(t, "load local providers", err)
		return catalog
	}
	_, notices, err := decodeDeviceProviderConfig([]byte(releasedLocalProviders))
	testutil.FailErr(t, "decode released file", err)
	var locations []string
	for _, notice := range notices {
		if notice.Key.Successor != "provider_capacity.retry" {
			t.Fatalf("notice %+v names successor %q", notice, notice.Key.Successor)
		}
		locations = append(locations, notice.Location)
	}
	wantLocations := []string{
		"provider_capacity.hold",
		"providers[0].http_retry.capacity.max_retries",
		"providers[0].http_retry.capacity.max_wait_ms",
		"providers[0].http_retry.capacity.backoff_ms",
	}
	if !reflect.DeepEqual(locations, wantLocations) {
		t.Fatalf("retired key notices = %v, want %v", locations, wantLocations)
	}
	if _, none, err := decodeDeviceProviderConfig([]byte(without)); err != nil || len(none) != 0 {
		t.Fatalf("current file notices = %v, %v", none, err)
	}

	released := load(releasedPath, releasedLocalProviders)
	current := load(filepath.Join(t.TempDir(), "providers.local.yaml"), without)
	if got, want := released.CapacityPolicy(), current.CapacityPolicy(); !reflect.DeepEqual(got, want) {
		t.Fatalf("capacity policy with retired keys = %+v, without = %+v", got, want)
	}
	if got, want := released.List(), current.List(); !reflect.DeepEqual(got, want) {
		t.Fatalf("providers with retired keys = %+v, without = %+v", got, want)
	}
	entry, ok := released.Get("anthropic-direct")
	if !ok || entry.HTTPRetry.Capacity == nil || !entry.HTTPRetry.Capacity.AllowsStatus(529) {
		t.Fatalf("released capacity mapping = %+v", entry.HTTPRetry.Capacity)
	}

	// Storing an instance rewrites the file without the retired keys.
	stored, _, err := decodeDeviceProviderConfig([]byte(releasedLocalProviders))
	testutil.FailErr(t, "decode released file", err)
	testutil.FailErr(t, "store instance", released.Put(stored.Providers[0]))
	rewritten, err := os.ReadFile(releasedPath)
	testutil.FailErr(t, "read rewritten file", err)
	var keys struct {
		ProviderCapacity map[string]any `yaml:"provider_capacity"`
		Providers        []struct {
			HTTPRetry struct {
				Capacity map[string]any `yaml:"capacity"`
			} `yaml:"http_retry"`
		} `yaml:"providers"`
	}
	testutil.FailErr(t, "parse rewritten file", yaml.Unmarshal(rewritten, &keys))
	if _, ok := keys.ProviderCapacity["hold"]; ok || len(keys.ProviderCapacity) == 0 {
		t.Fatalf("rewritten provider_capacity = %v", keys.ProviderCapacity)
	}
	if len(keys.Providers) != 1 {
		t.Fatalf("rewritten providers = %+v", keys.Providers)
	}
	for _, retired := range []string{"max_retries", "max_wait_ms", "backoff_ms"} {
		if _, ok := keys.Providers[0].HTTPRetry.Capacity[retired]; ok {
			t.Fatalf("rewritten capacity mapping keeps %s: %v", retired, keys.Providers[0].HTTPRetry.Capacity)
		}
	}
}
