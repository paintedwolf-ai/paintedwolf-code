package llm

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/catalogruntime"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerauth"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/pkg/api"
	"gopkg.in/yaml.v3"
)

// CatalogEntry is a live AI provider instance (from providers.local.yaml).
type CatalogEntry struct {
	MaxConcurrentRequests  *int
	ID                     string
	Kind                   string
	Label                  string
	BaseURL                string
	EndpointStyle          EndpointStyle
	LocalEndpointStyle     EndpointStyle
	APIKeyEnv              string
	RequiresAPIKey         bool
	RequiresAPIKeyOverride bool
	// ReasoningWireOverride distinguishes a local choice from the kind default.
	ReasoningWire                    providerprofile.ReasoningWireStyle
	ReasoningWireOverride            bool
	AdaptiveOrchestrationEffort      string
	LocalAdaptiveOrchestrationEffort string
	// AmbientAuth names the inherited credential chain.
	AmbientAuth      string
	LocalAmbientAuth string
	Models           []modelinfo.Entry
	// LocalFree marks zero-cost local inference.
	LocalFree    bool
	LocalFreeSet bool
	// SecretScreenTrust is the destination identity this instance was trusted
	// with credentials under; see SecretScreenTrusted.
	SecretScreenTrust string
	// SecretScreenTrustOperation is the approval operation that installed the
	// trust; empty for a person's Settings choice.
	SecretScreenTrustOperation string
	// Empty Platforms supports every host.
	Platforms      []string
	LocalPlatforms []string
	// HTTPRetryProfile names a ship-catalog retry policy when configured locally.
	HTTPRetryProfile string
	// HTTPRetry controls chat request retries.
	HTTPRetry providerretry.ProviderHTTPRetry
	// HTTPRetryOverride distinguishes a locally authored complete policy from
	// the provider kind's resolved profile.
	HTTPRetryOverride        bool
	RejectionReasons         []ProviderRejectionRule
	RejectionReasonsOverride bool
	// PromptCacheProfile names a ship-catalog prompt-cache policy when configured locally.
	PromptCacheProfile string
	// PromptCache is the provider kind's prompt-cache policy.
	PromptCache providerprofile.PromptCachePolicy
	// ToolCallRejectionProfile names a ship-catalog parser rejection policy when configured locally.
	ToolCallRejectionProfile string
	// ToolCallRejections is the provider kind's parser rejection policy.
	ToolCallRejections providerprofile.ToolCallRejectionPolicy
	// ModelIDNamespaceOverride preserves an explicit namespace override ("none" or custom).
	ModelIDNamespaceOverride string
}

// kind is the declared behaviour of the instance's kind; Reload refuses an
// instance whose kind is not declared.
func (e CatalogEntry) kind() providerkind.Kind {
	k, _ := providerkind.Lookup(e.Kind)
	return k
}

// SecretDestinationID is the resolved transport identity outbound secret
// decisions bind to. The label is presentation only.
func (e CatalogEntry) SecretDestinationID() string {
	return secretmatch.DestinationKey(e.ID, e.Kind, e.BaseURL, string(e.EndpointStyle.Normalize()), e.AmbientAuth)
}

// SecretScreenTrusted reports whether the stored trust still names this
// instance's resolved destination.
func (e CatalogEntry) SecretScreenTrusted() bool {
	return e.SecretScreenTrust != "" && e.SecretScreenTrust == e.SecretDestinationID()
}

// LocalRequiresAPIKey preserves an explicit authentication choice.
func (e CatalogEntry) LocalRequiresAPIKey() *bool {
	if !e.RequiresAPIKeyOverride {
		return nil
	}
	value := e.RequiresAPIKey
	return &value
}

// LocalRejectionReasons preserves explicit rules without pinning kind defaults.
func (e CatalogEntry) LocalRejectionReasons() []ProviderRejectionRule {
	if !e.RejectionReasonsOverride {
		return nil
	}
	return append([]ProviderRejectionRule(nil), e.RejectionReasons...)
}

// UndeclaredKindError refuses a provider whose kind provider-kinds.yaml does
// not declare.
type UndeclaredKindError struct{ Kind string }

func (e *UndeclaredKindError) Error() string {
	return fmt.Sprintf("provider kind %q is not declared", e.Kind)
}

// ProviderKindTemplate is a ship-catalog kind for the Add AI provider picker.
type ProviderKindTemplate struct {
	Kind                string
	Label               string
	BaseURL             string
	EndpointStyle       EndpointStyle
	RequiresAPIKey      bool
	AmbientAuth         string
	Platforms           []string
	PickerGroup         api.ProviderPickerGroup
	RequiresDeployments bool
	RequiresAccountID   bool
	APIKeyOptional      bool
}

type catalogState struct {
	modelRuleWarnings []api.ModelRuleWarning
	templates         *catalogruntime.Catalog[ProviderEntry]
	entries           *catalogruntime.Catalog[CatalogEntry]
	capacity          CapacityPolicy
	rules             *providerprofile.CatalogRules
}

// ProviderCatalog holds ship kind templates and local live instances.
type ProviderCatalog struct {
	mutationMu sync.Mutex
	localPath  string
	state      atomic.Pointer[catalogState]
}

func (c *ProviderCatalog) currentState() *catalogState {
	if c == nil {
		return nil
	}
	return c.state.Load()
}

// NewProviderCatalogAt loads a catalog from an explicit local path.
func NewProviderCatalogAt(localPath string) (*ProviderCatalog, error) {
	c := &ProviderCatalog{
		localPath: localPath,
	}
	if err := c.Reload(); err != nil {
		return nil, err
	}
	return c, nil
}

// NewProviderCatalog loads the ship kind catalog and local instances.
func NewProviderCatalog() (*ProviderCatalog, error) {
	localPath, err := userProvidersLocalPath()
	if err != nil {
		return nil, err
	}
	return NewProviderCatalogAt(localPath)
}

// Reload reads templates and local instances.
func (c *ProviderCatalog) Reload() error {
	c.mutationMu.Lock()
	defer c.mutationMu.Unlock()
	ship, err := LoadProviderConfig()
	if err != nil {
		return fmt.Errorf("load provider kind catalog: %w", err)
	}
	kinds, err := providerkind.Load()
	if err != nil {
		return err
	}
	for _, p := range ship.Providers {
		if _, ok := kinds.Lookup(providerEntryKind(p)); !ok {
			return fmt.Errorf("provider kind catalog: %q: %w", p.ID, &UndeclaredKindError{Kind: providerEntryKind(p)})
		}
		if p.ModelIDNamespaceOverride != "" {
			return fmt.Errorf("provider kind catalog: %q: model_id_namespace belongs to provider-kinds.yaml", p.ID)
		}
		if !p.EndpointStyle.Validate() {
			return fmt.Errorf("provider kind catalog: %q: unsupported endpoint_style %q", p.ID, p.EndpointStyle)
		}
		if !providerauth.KnownChain(p.AmbientAuth) {
			return fmt.Errorf("provider kind catalog: %q: unsupported ambient_auth %q", p.ID, p.AmbientAuth)
		}
		if p.HTTPRetry.IsZero() {
			return fmt.Errorf("provider kind catalog: %q: http_retry is required", p.ID)
		}
		if err := providerretry.ValidateHTTPRetry(p.HTTPRetry); err != nil {
			return fmt.Errorf("provider kind catalog: %q: %w", p.ID, err)
		}
	}

	templates, err := assembleProviderTemplates(ship.Providers)
	if err != nil {
		return err
	}
	thinkingRules := ship.ModelThinking
	cutoffRules := ship.ModelCutoff

	localData, localErr := os.ReadFile(c.localPath)
	if localErr != nil {
		if !os.IsNotExist(localErr) {
			return localErr
		}
		if err := c.seedEmptyLocal(); err != nil {
			return err
		}
		localData, localErr = os.ReadFile(c.localPath)
		if localErr != nil {
			return localErr
		}
	}

	local, retired, err := decodeDeviceProviderConfig(localData)
	if err != nil {
		return fmt.Errorf("parse local providers: %w", err)
	}
	for _, notice := range retired {
		slog.Warn("local providers file carries a retired key; it has no effect",
			"path", c.localPath,
			"key", notice.Location,
			"last_release", notice.Key.LastRelease,
			"successor", notice.Key.Successor,
		)
	}
	var warnings []api.ModelRuleWarning
	localThinking := supportedDeviceRules(&warnings, api.ModelRuleTableModelThinking, local.ModelThinking)
	if err := modelinfo.ValidateThinkingRules(localThinking); err != nil {
		return fmt.Errorf("local providers: %w", err)
	}
	localCutoff := supportedDeviceRules(&warnings, api.ModelRuleTableModelCutoff, local.ModelCutoff)
	if err := modelinfo.ValidateCutoffRules(localCutoff); err != nil {
		return fmt.Errorf("local providers: %w", err)
	}
	if len(local.PromptCacheProfiles) > 0 {
		return fmt.Errorf("local providers: prompt_cache_profiles belong to the provider kind catalog")
	}
	if len(local.ToolCallRejectionProfiles) > 0 {
		return fmt.Errorf("local providers: tool_call_rejection_profiles belong to the provider kind catalog")
	}
	localPromptCache := supportedDeviceRules(&warnings, api.ModelRuleTableModelPromptCache, local.ModelPromptCache)
	if err := providerprofile.ValidatePromptCache(ship.PromptCacheProfiles, localPromptCache); err != nil {
		return fmt.Errorf("local providers: %w", err)
	}
	promptCacheRules := append(append([]providerprofile.PromptCacheRule(nil), localPromptCache...), ship.ModelPromptCache...)

	shipByKind := preferredProviderTemplates(templates)

	items := make([]catalogruntime.Item[CatalogEntry], 0, len(local.Providers)+1)
	hasIncluded := false
	for _, p := range local.Providers {
		if IsIncludedProvider(p.ID) {
			hasIncluded = true
		}
		entry, err := resolveLocalEntry(p, shipByKind)
		if err != nil {
			return err
		}
		items = append(items, catalogruntime.Item[CatalogEntry]{
			ID: entry.ID, Spec: entry,
		})
	}
	if !hasIncluded && PlatformsSupportedHere(IncludedProviderEntry().Platforms) {
		entry, err := resolveLocalEntry(IncludedProviderEntry(), shipByKind)
		if err != nil {
			return err
		}
		items = append(items, catalogruntime.Item[CatalogEntry]{
			ID: entry.ID, Spec: entry,
		})
	}
	entries, err := catalogruntime.Assemble([]catalogruntime.Layer[CatalogEntry]{
		{Name: "local AI providers", Items: items},
	}, func(existing catalogruntime.Item[CatalogEntry], exists bool, incoming catalogruntime.Item[CatalogEntry]) (catalogruntime.Item[CatalogEntry], error) {
		if !exists {
			return incoming, nil
		}
		return existing, fmt.Errorf("local providers: duplicate id %q", incoming.ID)
	})
	if err != nil {
		return err
	}
	thinkingRules = append(append([]modelinfo.ThinkingRule(nil), localThinking...), thinkingRules...)
	cutoffRules = append(append([]modelinfo.CutoffRule(nil), localCutoff...), cutoffRules...)

	capacity, err := ship.Capacity.Policy()
	if err != nil {
		return fmt.Errorf("provider kind catalog: %w", err)
	}
	capacity, err = local.Capacity.Over(capacity)
	if err != nil {
		return fmt.Errorf("local providers: %w", err)
	}

	namespaces := kinds.ModelIDNamespaces()
	rules := providerprofile.PublishCatalogRules(namespaces, thinkingRules, cutoffRules, promptCacheRules)
	c.state.Store(&catalogState{
		modelRuleWarnings: warnings,
		templates:         templates,
		entries:           entries,
		capacity:          capacity,
		rules:             rules,
	})
	return nil
}

// resolveLocalEntry projects one stored instance onto its kind template.
func resolveLocalEntry(p ProviderEntry, shipByKind map[string]ProviderEntry) (CatalogEntry, error) {
	if p.MaxConcurrentRequests != nil && *p.MaxConcurrentRequests < 1 {
		return CatalogEntry{}, fmt.Errorf("max_concurrent_requests must be positive")
	}
	if IsIncludedProvider(p.ID) || IsIncludedProvider(p.Kind) {
		included := IncludedProviderEntry()
		if p.Kind == "" {
			p.Kind = included.Kind
		}
		if p.Label == "" {
			p.Label = included.Label
		}
		if p.EndpointStyle == "" {
			p.EndpointStyle = included.EndpointStyle
		}
		if p.RequiresAPIKey == nil {
			p.RequiresAPIKey = included.RequiresAPIKey
		}
		if len(p.Platforms) == 0 {
			p.Platforms = append([]string(nil), included.Platforms...)
		}
		if len(p.Models) == 0 {
			p.Models = modelinfo.CloneEntries(included.Models)
		}
		p.LocalFree = true
	}
	kindSpec, ok := providerkind.Lookup(providerEntryKind(p))
	if !ok {
		return CatalogEntry{}, fmt.Errorf("local providers: %q: %w", p.ID, &UndeclaredKindError{Kind: providerEntryKind(p)})
	}
	if !p.EndpointStyle.Validate() {
		return CatalogEntry{}, fmt.Errorf("local providers: %q: unsupported endpoint_style %q", p.ID, p.EndpointStyle)
	}
	profileName := strings.TrimSpace(p.HTTPRetryProfile)
	if profileName != "" && p.HTTPRetryOverride != nil {
		return CatalogEntry{}, fmt.Errorf("local providers: %q declares both http_retry_profile and http_retry", p.ID)
	}
	if p.HTTPRetryOverride != nil {
		p.HTTPRetry = p.HTTPRetryOverride.Clone()
	}
	if err := p.validateThinkingControls(); err != nil {
		return CatalogEntry{}, fmt.Errorf("provider %q: %w", p.ID, err)
	}
	entry := catalogFromEntry(p)
	if ship, ok := shipByKind[entry.Kind]; ok {
		if profileName != "" && profileName != ship.HTTPRetryProfile {
			return CatalogEntry{}, fmt.Errorf(
				"local providers: %q: http_retry_profile %q does not match provider kind %q profile %q",
				p.ID, profileName, entry.Kind, ship.HTTPRetryProfile,
			)
		}
		if p.ReasoningWire == "" {
			entry.ReasoningWire = ship.ReasoningWire
		}
		if entry.AdaptiveOrchestrationEffort == "" {
			entry.AdaptiveOrchestrationEffort = ship.AdaptiveOrchestrationEffort
		}
		entry.Platforms = append([]string(nil), ship.Platforms...)
		entry.AmbientAuth = ship.AmbientAuth
		entry.LocalFree = ship.LocalFree
		entry.EndpointStyle = ship.EndpointStyle.Normalize()
		if p.RequiresAPIKey == nil {
			entry.RequiresAPIKey = ship.RequiresKey()
		}
		if p.HTTPRetryOverride == nil && entry.HTTPRetry.IsZero() {
			entry.HTTPRetry = ship.HTTPRetry.Clone()
		}
		if len(p.RejectionReasons) == 0 {
			entry.RejectionReasons = append([]ProviderRejectionRule(nil), ship.RejectionReasons...)
		}
		if name := strings.TrimSpace(p.PromptCacheProfile); name != "" && name != ship.PromptCacheProfile {
			return CatalogEntry{}, fmt.Errorf(
				"local providers: %q: prompt_cache_profile %q does not match provider kind %q profile %q",
				p.ID, name, entry.Kind, ship.PromptCacheProfile,
			)
		}
		entry.PromptCache = ship.PromptCache
		if name := strings.TrimSpace(p.ToolCallRejectionProfile); name != "" && name != ship.ToolCallRejectionProfile {
			return CatalogEntry{}, fmt.Errorf(
				"local providers: %q: tool_call_rejection_profile %q does not match provider kind %q profile %q",
				p.ID, name, entry.Kind, ship.ToolCallRejectionProfile,
			)
		}
		entry.ToolCallRejections = ship.ToolCallRejections
	} else if profileName != "" {
		return CatalogEntry{}, fmt.Errorf(
			"local providers: %q: http_retry_profile %q has no provider kind template",
			p.ID, profileName,
		)
	} else if name := strings.TrimSpace(p.ToolCallRejectionProfile); name != "" {
		return CatalogEntry{}, fmt.Errorf(
			"local providers: %q: tool_call_rejection_profile %q has no provider kind template",
			p.ID, name,
		)
	}
	if p.HTTPRetryOverride != nil || !entry.HTTPRetry.IsZero() {
		if err := providerretry.ValidateHTTPRetry(entry.HTTPRetry); err != nil {
			return CatalogEntry{}, fmt.Errorf("local providers: %q: %w", p.ID, err)
		}
	}
	if err := p.resolveNamespace(kindSpec); err != nil {
		return CatalogEntry{}, err
	}
	entry.PromptCache.ModelIDNamespace = p.ModelIDNamespace
	return entry, nil
}

// ResolveEntry projects an instance as Reload would, without storing it.
func (c *ProviderCatalog) ResolveEntry(p ProviderEntry) (CatalogEntry, error) {
	shipByKind := map[string]ProviderEntry{}
	if s := c.currentState(); s != nil && s.templates != nil {
		shipByKind = preferredProviderTemplates(s.templates)
	}
	return resolveLocalEntry(p, shipByKind)
}

// CapacityPolicy is the schedule Reload resolved.
func (c *ProviderCatalog) CapacityPolicy() CapacityPolicy {
	s := c.currentState()
	if s == nil {
		return CapacityPolicy{}
	}
	return s.capacity
}

func assembleProviderTemplates(providers []ProviderEntry) (*catalogruntime.Catalog[ProviderEntry], error) {
	items := make([]catalogruntime.Item[ProviderEntry], 0, len(providers))
	for _, provider := range providers {
		provider.ID = strings.TrimSpace(provider.ID)
		if provider.ID == "" {
			return nil, fmt.Errorf("provider kind catalog: provider missing id")
		}
		items = append(items, catalogruntime.Item[ProviderEntry]{ID: provider.ID, Spec: provider})
	}
	return catalogruntime.Assemble(
		[]catalogruntime.Layer[ProviderEntry]{{Name: "provider kind catalog", Items: items}},
		func(current catalogruntime.Item[ProviderEntry], exists bool, incoming catalogruntime.Item[ProviderEntry]) (catalogruntime.Item[ProviderEntry], error) {
			if exists {
				return current, fmt.Errorf("duplicate provider id %q", incoming.ID)
			}
			return incoming, nil
		},
	)
}

func preferredProviderTemplates(templates *catalogruntime.Catalog[ProviderEntry]) map[string]ProviderEntry {
	byKind := make(map[string]ProviderEntry)
	for _, item := range templates.Items() {
		provider := item.Spec
		kind := provider.Kind
		if kind == "" {
			kind = provider.ID
		}
		current, exists := byKind[kind]
		if !exists || (current.ID != kind && provider.ID == kind) {
			byKind[kind] = provider
		}
	}
	return byKind
}

func (c *ProviderCatalog) seedEmptyLocal() error {
	if err := os.MkdirAll(filepath.Dir(c.localPath), privateConfigDirMode); err != nil {
		return err
	}
	data, err := yaml.Marshal(ProviderConfig{Providers: []ProviderEntry{}})
	if err != nil {
		return err
	}
	return replacePrivateConfig(c.localPath, data)
}

func catalogFromEntry(p ProviderEntry) CatalogEntry {
	kind := p.Kind
	if kind == "" {
		kind = p.ID
	}
	label := p.Label
	if label == "" {
		label = p.ID
	}
	requires := p.RequiresKey()
	return CatalogEntry{
		ReasoningWire:                    p.ReasoningWire,
		AdaptiveOrchestrationEffort:      p.AdaptiveOrchestrationEffort,
		LocalAdaptiveOrchestrationEffort: p.AdaptiveOrchestrationEffort,
		ReasoningWireOverride:            p.ReasoningWire != "",
		ID:                               p.ID,
		Kind:                             kind,
		Label:                            label,
		BaseURL:                          p.BaseURL,
		EndpointStyle:                    p.EndpointStyle.Normalize(),
		LocalEndpointStyle:               p.EndpointStyle,
		APIKeyEnv:                        p.APIKeyEnv,
		RequiresAPIKey:                   requires,
		RequiresAPIKeyOverride:           p.RequiresAPIKey != nil,
		AmbientAuth:                      p.AmbientAuth,
		LocalAmbientAuth:                 p.AmbientAuth,
		Models:                           modelinfo.CloneEntries(p.Models),
		MaxConcurrentRequests:            cloneIntPtr(p.MaxConcurrentRequests),
		LocalFree:                        p.LocalFree,
		LocalFreeSet:                     p.LocalFree,
		SecretScreenTrust:                strings.TrimSpace(p.SecretScreenTrust),
		SecretScreenTrustOperation:       strings.TrimSpace(p.SecretScreenTrustOperation),
		Platforms:                        append([]string(nil), p.Platforms...),
		LocalPlatforms:                   append([]string(nil), p.Platforms...),
		HTTPRetryProfile:                 p.HTTPRetryProfile,
		HTTPRetry:                        p.HTTPRetry.Clone(),
		HTTPRetryOverride:                p.HTTPRetryOverride != nil,
		RejectionReasons:                 append([]ProviderRejectionRule(nil), p.RejectionReasons...),
		RejectionReasonsOverride:         len(p.RejectionReasons) > 0,
		PromptCacheProfile:               p.PromptCacheProfile,
		PromptCache:                      p.PromptCache,
		ToolCallRejectionProfile:         p.ToolCallRejectionProfile,
		ToolCallRejections:               p.ToolCallRejections,
		ModelIDNamespaceOverride:         p.ModelIDNamespaceOverride,
	}
}

// Get returns one live instance.
func (c *ProviderCatalog) Get(id string) (CatalogEntry, bool) {
	s := c.currentState()
	if s == nil || s.entries == nil {
		return CatalogEntry{}, false
	}
	item, ok := s.entries.Get(id)
	return cloneCatalogEntry(item.Spec), ok
}

// List returns live instances sorted by id.
func (c *ProviderCatalog) List() []CatalogEntry {
	s := c.currentState()
	if s == nil || s.entries == nil {
		return nil
	}
	return listCatalogEntries(s.entries)
}

func listCatalogEntries(entries *catalogruntime.Catalog[CatalogEntry]) []CatalogEntry {
	items := entries.Items()
	out := make([]CatalogEntry, 0, len(items))
	for _, item := range items {
		out = append(out, cloneCatalogEntry(item.Spec))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// ShipEntryForKind returns the preferred ship kind template (id==kind wins).
func (c *ProviderCatalog) ShipEntryForKind(kind string) (ProviderEntry, bool) {
	s := c.currentState()
	if s == nil || s.templates == nil {
		return ProviderEntry{}, false
	}
	kind = strings.TrimSpace(kind)
	if kind == "" {
		return ProviderEntry{}, false
	}
	provider, found := preferredProviderTemplates(s.templates)[kind]
	return cloneProviderEntry(provider), found
}

// ModelRuleWarnings lists the device model rules the current generation
// skipped, as a fresh slice that is never nil.
func (c *ProviderCatalog) ModelRuleWarnings() []api.ModelRuleWarning {
	out := []api.ModelRuleWarning{}
	if s := c.currentState(); s != nil {
		out = append(out, s.modelRuleWarnings...)
	}
	return out
}

// KindTemplates returns one preferred template per kind.
func (c *ProviderCatalog) KindTemplates() []ProviderKindTemplate {
	s := c.currentState()
	if s == nil || s.templates == nil {
		return nil
	}
	byKind := preferredProviderTemplates(s.templates)
	out := make([]ProviderKindTemplate, 0, len(byKind))
	for kind, p := range byKind {
		if !PlatformsSupportedHere(p.Platforms) {
			continue
		}
		label := p.Label
		if label == "" {
			label = kind
		}
		spec, _ := providerkind.Lookup(kind)
		out = append(out, ProviderKindTemplate{
			Kind:                kind,
			Label:               label,
			BaseURL:             p.BaseURL,
			EndpointStyle:       p.EndpointStyle.Normalize(),
			RequiresAPIKey:      p.RequiresKey(),
			AmbientAuth:         p.AmbientAuth,
			Platforms:           append([]string(nil), p.Platforms...),
			PickerGroup:         spec.PickerGroup,
			RequiresDeployments: spec.RequiresDeployments(),
			RequiresAccountID:   spec.RequiresAccountID,
			APIKeyOptional:      spec.APIKeyOptional,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Label < out[j].Label })
	return out
}

func cloneIntPtr(value *int) *int {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

func cloneCatalogEntry(entry CatalogEntry) CatalogEntry {
	entry.MaxConcurrentRequests = cloneIntPtr(entry.MaxConcurrentRequests)
	entry.RejectionReasons = append([]ProviderRejectionRule(nil), entry.RejectionReasons...)
	entry.Models = modelinfo.CloneEntries(entry.Models)
	entry.Platforms = append([]string(nil), entry.Platforms...)
	entry.HTTPRetry = entry.HTTPRetry.Clone()
	return entry
}

func cloneProviderEntry(entry ProviderEntry) ProviderEntry {
	entry.MaxConcurrentRequests = cloneIntPtr(entry.MaxConcurrentRequests)
	entry.RejectionReasons = append([]ProviderRejectionRule(nil), entry.RejectionReasons...)
	entry.Models = modelinfo.CloneEntries(entry.Models)
	entry.Platforms = append([]string(nil), entry.Platforms...)
	entry.HTTPRetry = entry.HTTPRetry.Clone()
	if entry.HTTPRetryOverride != nil {
		cloned := entry.HTTPRetryOverride.Clone()
		entry.HTTPRetryOverride = &cloned
	}
	if entry.RequiresAPIKey != nil {
		requires := *entry.RequiresAPIKey
		entry.RequiresAPIKey = &requires
	}
	return entry
}

// Remove deletes a live instance from the local file.
func (c *ProviderCatalog) Remove(id string) (bool, error) {
	if IsIncludedProvider(id) {
		return false, ErrCannotRemoveIncludedProvider
	}
	c.mutationMu.Lock()
	defer c.mutationMu.Unlock()
	data, err := os.ReadFile(c.localPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	cfg, _, err := decodeDeviceProviderConfig(data)
	if err != nil {
		return false, fmt.Errorf("parse local providers: %w", err)
	}
	filtered := cfg.Providers[:0]
	found := false
	for _, p := range cfg.Providers {
		if p.ID == id {
			found = true
			continue
		}
		filtered = append(filtered, p)
	}
	if !found {
		return false, nil
	}
	cfg.Providers = filtered
	out, err := yaml.Marshal(cfg)
	if err != nil {
		return true, err
	}
	return true, replacePrivateConfig(c.localPath, out)
}

// StoredEntry reads the raw local-file entry for id without merging shipped defaults.
func (c *ProviderCatalog) StoredEntry(id string) (ProviderEntry, bool, error) {
	c.mutationMu.Lock()
	defer c.mutationMu.Unlock()
	data, err := os.ReadFile(c.localPath)
	if err != nil {
		if os.IsNotExist(err) {
			return ProviderEntry{}, false, nil
		}
		return ProviderEntry{}, false, err
	}
	cfg, _, err := decodeDeviceProviderConfig(data)
	if err != nil {
		return ProviderEntry{}, false, fmt.Errorf("parse local providers: %w", err)
	}
	for _, p := range cfg.Providers {
		if p.ID == id {
			return p, true, nil
		}
	}
	return ProviderEntry{}, false, nil
}

// Put stores one complete live instance.
func (c *ProviderCatalog) Put(entry ProviderEntry) error {
	c.mutationMu.Lock()
	defer c.mutationMu.Unlock()
	var cfg ProviderConfig
	if data, err := os.ReadFile(c.localPath); err == nil {
		cfg, _, err = decodeDeviceProviderConfig(data)
		if err != nil {
			return fmt.Errorf("parse local providers: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	existingIndex := -1
	for i := range cfg.Providers {
		if cfg.Providers[i].ID == entry.ID {
			existingKind := providerEntryKind(cfg.Providers[i])
			incomingKind := providerEntryKind(entry)
			if existingKind != incomingKind {
				return fmt.Errorf(
					"provider %q: kind is immutable (%q to %q)",
					entry.ID, existingKind, incomingKind,
				)
			}
			existingIndex = i
			break
		}
	}
	kindSpec, _ := providerkind.Lookup(providerEntryKind(entry))
	if err := entry.resolveNamespace(kindSpec); err != nil {
		return err
	}
	if err := entry.validateThinkingControls(); err != nil {
		return fmt.Errorf("provider %q: %w", entry.ID, err)
	}
	retryOverride := entry.HTTPRetryOverride != nil
	if retryOverride {
		entry.HTTPRetry = entry.HTTPRetryOverride.Clone()
	}
	if !retryOverride {
		kind := entry.Kind
		if kind == "" {
			kind = entry.ID
		}
		if ship, ok := c.ShipEntryForKind(kind); ok {
			entry.HTTPRetry = ship.HTTPRetry.Clone()
		}
	}
	if retryOverride || !entry.HTTPRetry.IsZero() {
		if err := providerretry.ValidateHTTPRetry(entry.HTTPRetry); err != nil {
			return fmt.Errorf("provider %q: %w", entry.ID, err)
		}
	}
	if existingIndex < 0 {
		cfg.Providers = append(cfg.Providers, entry)
	} else {
		cfg.Providers[existingIndex] = entry
	}
	if err := os.MkdirAll(filepath.Dir(c.localPath), privateConfigDirMode); err != nil {
		return err
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}
	return replacePrivateConfig(c.localPath, data)
}

func providerEntryKind(entry ProviderEntry) string {
	kind := strings.TrimSpace(entry.Kind)
	if kind == "" {
		kind = strings.TrimSpace(entry.ID)
	}
	return kind
}

func replacePrivateConfig(path string, data []byte) error {
	_, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(path),
		Source:   bytes.NewReader(data),
		Mode:     privateConfigFileMode,
		DirMode:  privateConfigDirMode,
	})
	return err
}
