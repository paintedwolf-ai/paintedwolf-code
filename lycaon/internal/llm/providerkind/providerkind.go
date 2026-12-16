// Package providerkind reads the provider kind catalog
// (platform/host/provider-kinds.yaml), the one definition of the provider
// kinds and of the host behaviour each kind declares.
package providerkind

import (
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/pkg/api"
)

// Protocol is the wire contract a kind's adapter speaks.
type Protocol string

const (
	ProtocolOpenAICompat     Protocol = "openai_compatible"
	ProtocolAnthropic        Protocol = "anthropic_messages"
	ProtocolOllama           Protocol = "ollama_chat"
	ProtocolNativeGeneration Protocol = "native_generation"
	ProtocolBedrock          Protocol = "bedrock_converse"
	ProtocolGeminiNative     Protocol = "gemini_generate_content"
)

// ChatBaseURL says how the chat endpoint follows from the configured one.
type ChatBaseURL string

const (
	ChatBaseURLConfigured           ChatBaseURL = "configured"
	ChatBaseURLResourceRootOpenAIV1 ChatBaseURL = "resource_root_openai_v1"
)

// ModelListing says where a kind's assignable model ids come from.
type ModelListing string

const (
	ListingFeedFirst             ModelListing = "feed_first"
	ListingInferenceProfiles     ModelListing = "inference_profiles"
	ListingDeployments           ModelListing = "deployments"
	ListingDiscoveryPricedByFeed ModelListing = "discovery_priced_by_feed"
	ListingDiscoveryWithFeed     ModelListing = "discovery_with_feed"
)

// QuotaSource names where a kind's usage quota is read.
type QuotaSource string

const (
	QuotaNone            QuotaSource = "none"
	QuotaCloudflareUsage QuotaSource = "cloudflare_usage"
)

// ModelIDNamespace names the declared prefix form a provider kind prepends to
// model IDs, stripped before catalog rule lookup.
type ModelIDNamespace string

const (
	// ModelIDNamespaceNone means model IDs carry no provider namespace prefix.
	ModelIDNamespaceNone ModelIDNamespace = ""
	// ModelIDNamespaceFireworksAccount strips accounts/<account>/models/<model>
	// and accounts/<account>/routers/<model>.
	ModelIDNamespaceFireworksAccount ModelIDNamespace = "fireworks_account"
	// ModelIDNamespaceCloudflareScoped strips @cf/<vendor>/<model> and @hf/<vendor>/<model>.
	ModelIDNamespaceCloudflareScoped ModelIDNamespace = "cloudflare_scoped"
	// ModelIDNamespaceVendorSlash strips <vendor>/<model>.
	ModelIDNamespaceVendorSlash ModelIDNamespace = "vendor_slash"
	// ModelIDNamespaceBedrockProfile strips optional <geo>.<vendor>.<model> and <vendor>.<model>.
	ModelIDNamespaceBedrockProfile ModelIDNamespace = "bedrock_profile"
)

// ParseModelIDNamespace parses a declared model_id_namespace value.
func ParseModelIDNamespace(raw string) (ModelIDNamespace, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "none":
		return ModelIDNamespaceNone, true
	case string(ModelIDNamespaceFireworksAccount):
		return ModelIDNamespaceFireworksAccount, true
	case string(ModelIDNamespaceCloudflareScoped):
		return ModelIDNamespaceCloudflareScoped, true
	case string(ModelIDNamespaceVendorSlash):
		return ModelIDNamespaceVendorSlash, true
	case string(ModelIDNamespaceBedrockProfile):
		return ModelIDNamespaceBedrockProfile, true
	default:
		return "", false
	}
}

// Kind is one provider kind's declared behaviour.
type Kind struct {
	Name                        string                  `yaml:"-"`
	Protocol                    Protocol                `yaml:"protocol"`
	ChatBaseURL                 ChatBaseURL             `yaml:"chat_base_url"`
	ModelListing                ModelListing            `yaml:"model_listing"`
	UnlistedModelsUnsupported   bool                    `yaml:"unlisted_models_unsupported"`
	RequiresAccountID           bool                    `yaml:"requires_account_id"`
	QuotaSource                 QuotaSource             `yaml:"quota_source"`
	PickerGroup                 api.ProviderPickerGroup `yaml:"picker_group"`
	APIKeyOptional              bool                    `yaml:"api_key_optional"`
	AdaptiveOrchestrationEffort bool                    `yaml:"adaptive_orchestration_effort"`
	ModelDefaultTag             string                  `yaml:"model_default_tag"`
	ModelIDNamespace            ModelIDNamespace        `yaml:"model_id_namespace"`
	FeedIDPrefixes              []string                `yaml:"feed_id_prefixes"`
	FeedKey                     string                  `yaml:"feed_key"`
	PricingDialects             []string                `yaml:"pricing_dialects"`
	RateKind                    string                  `yaml:"rate_kind"`
	RateIDPrefixes              []string                `yaml:"rate_id_prefixes"`
	ProfileResolutionPrefixes   []string                `yaml:"profile_resolution_prefixes"`
	ProfileVendorPrefixes       []string                `yaml:"profile_vendor_prefixes"`
	RateIDPublisherSegment      bool                    `yaml:"rate_id_publisher_segment"`
}

// BundledRuntime reports whether the kind runs on the bundled local
// generation runtime, the only runtime that speaks native generation.
func (k Kind) BundledRuntime() bool { return k.Protocol == ProtocolNativeGeneration }

// RequiresDeployments reports whether model ids are the person's deployment
// names, so an instance needs at least one configured.
func (k Kind) RequiresDeployments() bool { return k.ModelListing == ListingDeployments }

// FeedID returns the feed's id for a discovered model id.
func (k Kind) FeedID(discovered string) string {
	for _, prefix := range k.FeedIDPrefixes {
		if id, ok := strings.CutPrefix(discovered, prefix); ok {
			return id
		}
	}
	return discovered
}

// ChatBase returns the chat endpoint for a configured endpoint.
func (k Kind) ChatBase(configured string) string {
	base := strings.TrimRight(strings.TrimSpace(configured), "/")
	switch k.ChatBaseURL {
	case ChatBaseURLResourceRootOpenAIV1:
		if strings.HasSuffix(base, "/openai/v1") {
			return base
		}
		return base + "/openai/v1"
	default:
		return base
	}
}

// Catalog is the loaded kind set.
type Catalog struct {
	kinds   map[string]Kind
	names   []string
	profile profileForms
}

type document struct {
	Kinds map[string]Kind `yaml:"kinds"`
}

var (
	cacheMu  sync.Mutex
	cacheGen uint64
	cached   *Catalog
	cacheErr error
)

// Load returns the catalog for the active configuration source, read once per
// source swap.
func Load() (*Catalog, error) {
	gen := config.SourceGeneration()
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if (cached != nil || cacheErr != nil) && gen == cacheGen {
		return cached, cacheErr
	}
	cached, cacheErr = read()
	cacheGen = gen
	return cached, cacheErr
}

func read() (*Catalog, error) {
	data, err := config.Read(config.ProviderKinds)
	if err != nil {
		return nil, fmt.Errorf("read provider kinds: %w", err)
	}
	var doc document
	if err := config.DecodeYAML(data, &doc); err != nil {
		return nil, fmt.Errorf("parse provider kinds: %w", err)
	}
	return Parse(doc.Kinds)
}

// Parse validates kind records and returns their catalog.
func Parse(records map[string]Kind) (*Catalog, error) {
	if len(records) == 0 {
		return nil, fmt.Errorf("provider kinds: no kinds declared")
	}
	c := &Catalog{kinds: make(map[string]Kind, len(records))}
	for name, k := range records {
		k.Name = name
		if err := k.normalize(); err != nil {
			return nil, fmt.Errorf("provider kind %q: %w", name, err)
		}
		if err := c.registerProfile(k); err != nil {
			return nil, fmt.Errorf("provider kind %q: %w", name, err)
		}
		c.kinds[name] = k
		c.names = append(c.names, name)
	}
	slices.Sort(c.names)
	if err := c.validateReferences(); err != nil {
		return nil, err
	}
	return c, nil
}

func (k *Kind) normalize() error {
	if strings.TrimSpace(k.Name) != k.Name || k.Name == "" {
		return fmt.Errorf("name must be non-empty without surrounding space")
	}
	switch k.Protocol {
	case ProtocolOpenAICompat, ProtocolAnthropic, ProtocolOllama, ProtocolNativeGeneration, ProtocolBedrock, ProtocolGeminiNative:
	default:
		return fmt.Errorf("unknown protocol %q", k.Protocol)
	}
	if k.ChatBaseURL == "" {
		k.ChatBaseURL = ChatBaseURLConfigured
	}
	switch k.ChatBaseURL {
	case ChatBaseURLConfigured, ChatBaseURLResourceRootOpenAIV1:
	default:
		return fmt.Errorf("unknown chat_base_url %q", k.ChatBaseURL)
	}
	if k.ModelListing == "" {
		k.ModelListing = ListingFeedFirst
	}
	switch k.ModelListing {
	case ListingFeedFirst, ListingInferenceProfiles, ListingDeployments, ListingDiscoveryPricedByFeed, ListingDiscoveryWithFeed:
	default:
		return fmt.Errorf("unknown model_listing %q", k.ModelListing)
	}
	if k.QuotaSource == "" {
		k.QuotaSource = QuotaNone
	}
	switch k.QuotaSource {
	case QuotaNone, QuotaCloudflareUsage:
	default:
		return fmt.Errorf("unknown quota_source %q", k.QuotaSource)
	}
	if !slices.Contains(api.AllProviderPickerGroupValues(), k.PickerGroup) {
		return fmt.Errorf("picker_group %q is not a ProviderPickerGroup value", k.PickerGroup)
	}
	ns, ok := ParseModelIDNamespace(string(k.ModelIDNamespace))
	if !ok {
		return fmt.Errorf("unknown model_id_namespace %q", k.ModelIDNamespace)
	}
	k.ModelIDNamespace = ns
	if k.ModelListing != ListingFeedFirst && k.FeedKey == "" {
		return fmt.Errorf("model_listing %q prices models from the feed and needs a feed_key", k.ModelListing)
	}
	for _, prefix := range slices.Concat(k.RateIDPrefixes, k.FeedIDPrefixes) {
		if strings.TrimSpace(prefix) == "" {
			return fmt.Errorf("rate_id_prefixes and feed_id_prefixes must not hold an empty prefix")
		}
	}
	return nil
}

// validateReferences checks the declarations that name other kinds or feed
// keys: a rate kind exists and bills at its own rates, every feed key has
// exactly one kind that bills at its own rates (so a feed key names one kind),
// and no pricing dialect names two kinds.
func (c *Catalog) validateReferences() error {
	canonical := map[string]string{}
	dialects := map[string]string{}
	for _, name := range c.names {
		k := c.kinds[name]
		if k.RateKind != "" {
			target, ok := c.kinds[k.RateKind]
			if !ok || target.RateKind != "" || k.RateKind == name {
				return fmt.Errorf("provider kind %q: rate_kind %q must be another declared kind that bills at its own rates", name, k.RateKind)
			}
		}
		if k.FeedKey != "" && k.RateKind == "" {
			if other, dup := canonical[k.FeedKey]; dup {
				return fmt.Errorf("provider kinds %q and %q both bill at their own rates under feed key %q", other, name, k.FeedKey)
			}
			canonical[k.FeedKey] = name
		}
		for _, dialect := range k.PricingDialects {
			if other, dup := dialects[dialect]; dup {
				return fmt.Errorf("pricing dialect %q names provider kinds %q and %q", dialect, other, name)
			}
			dialects[dialect] = name
		}
	}
	for _, name := range c.names {
		k := c.kinds[name]
		if k.FeedKey != "" && k.RateKind != "" {
			if canonical[k.FeedKey] != k.RateKind {
				return fmt.Errorf("provider kind %q: feed key %q must belong to its rate kind %q", name, k.FeedKey, k.RateKind)
			}
		}
	}
	return nil
}

// Names lists the declared kinds, sorted.
func (c *Catalog) Names() []string { return slices.Clone(c.names) }

// ModelIDNamespaces returns the unique non-empty model_id_namespace values
// declared across all kinds in deterministic order.
func (c *Catalog) ModelIDNamespaces() []ModelIDNamespace {
	out := make([]ModelIDNamespace, 0)
	for _, name := range c.names {
		ns := c.kinds[name].ModelIDNamespace
		if ns != ModelIDNamespaceNone && !slices.Contains(out, ns) {
			out = append(out, ns)
		}
	}
	return out
}

// Lookup returns a declared kind.
func (c *Catalog) Lookup(name string) (Kind, bool) {
	k, ok := c.kinds[strings.TrimSpace(name)]
	return k, ok
}

// KindForFeedKey returns the kind that bills at its own rates under a feed key.
func (c *Catalog) KindForFeedKey(feedKey string) (string, bool) {
	feedKey = strings.ToLower(strings.TrimSpace(feedKey))
	for _, name := range c.names {
		k := c.kinds[name]
		if k.RateKind == "" && k.FeedKey != "" && strings.ToLower(k.FeedKey) == feedKey {
			return name, true
		}
	}
	return "", false
}

// KindForPricingDialect returns the kind another pricing source names by slug.
func (c *Catalog) KindForPricingDialect(slug string) (string, bool) {
	for _, name := range c.names {
		if slices.Contains(c.kinds[name].PricingDialects, slug) {
			return name, true
		}
	}
	return "", false
}

// Lookup returns a declared kind from the active catalog. A kind that is not
// declared, or a catalog that fails to load, reports false; the provider
// catalog refuses both when it loads.
func Lookup(name string) (Kind, bool) {
	c, err := Load()
	if err != nil {
		return Kind{}, false
	}
	return c.Lookup(name)
}
