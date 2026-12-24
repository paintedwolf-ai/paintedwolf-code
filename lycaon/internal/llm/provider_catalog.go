package llm

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/catalogruntime"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerauth"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/settingsfile"
	"github.com/lycaon/lycaon/pkg/api"
)

// CatalogEntry is a live AI provider instance (from providers.local.yaml).
type CatalogEntry struct {
	MaxConcurrentRequests  *int
	ID                     string
	Kind                   string
	Label                  string
	BaseURL                string
	EndpointStyle          EndpointStyle
	APIKeyEnv              string
	RequiresAPIKey         bool
	RequiresAPIKeyOverride bool
	// ReasoningWireOverride distinguishes a local choice from the kind default.
	ReasoningWire                    providerprofile.ReasoningWireStyle
	ReasoningWireOverride            bool
	AdaptiveOrchestrationEffort      string
	LocalAdaptiveOrchestrationEffort string
	// AmbientAuth names the inherited credential chain.
	AmbientAuth string
	Models      []modelinfo.Entry
	// LocalFree marks zero-cost local inference.
	LocalFree bool
	// SecretScreenTrust is the destination identity this instance was trusted
	// with credentials under; see SecretScreenTrusted.
	SecretScreenTrust string
	// SecretScreenTrustOperation is the approval operation that installed the
	// trust; empty for a person's Settings choice.
	SecretScreenTrustOperation string
	// Empty Platforms supports every host.
	Platforms []string
	// HTTPRetry controls chat request retries.
	HTTPRetry providerretry.ProviderHTTPRetry
	// HTTPRetryOverride distinguishes a locally authored complete policy from
	// the provider kind's resolved profile.
	HTTPRetryOverride        bool
	RejectionReasons         []ProviderRejectionRule
	RejectionReasonsOverride bool
	// PromptCache is the provider kind's prompt-cache policy.
	PromptCache providerprofile.PromptCachePolicy
	// ToolCallRejections is the provider kind's parser rejection policy.
	ToolCallRejections providerprofile.ToolCallRejectionPolicy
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
	// version is the providers file these entries were resolved from.
	version settingsfile.Version
}

// ProviderCatalog holds ship kind templates and local live instances.
type ProviderCatalog struct {
	mutationMu sync.Mutex
	localPath  string
	state      atomic.Pointer[catalogState]
	// basis is the providers file as this catalog last read or saved it; a save
	// on any other content is refused.
	basis settingsfile.Version
}

// Changed reports whether the providers file is no longer the one in use.
func (c *ProviderCatalog) Changed() (bool, error) {
	state := c.currentState()
	if state == nil {
		return false, nil
	}
	return c.localFile().Changed(state.version)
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

	present, err := c.localFile().Read()
	if err == nil && !present.Exists() {
		present, err = c.localFile().Save(settingsfile.Absent, &deviceProviders{ProviderConfig: ProviderConfig{Providers: []ProviderEntry{}}})
	}
	if err != nil {
		return err
	}
	local := present.Value.ProviderConfig
	unreadable := func(err error) error { return &settingsfile.UnreadableError{Path: c.localPath, Err: err} }
	for _, notice := range present.Value.retired {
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
		return unreadable(err)
	}
	localCutoff := supportedDeviceRules(&warnings, api.ModelRuleTableModelCutoff, local.ModelCutoff)
	if err := modelinfo.ValidateCutoffRules(localCutoff); err != nil {
		return unreadable(err)
	}
	if len(local.PromptCacheProfiles) > 0 {
		return unreadable(errors.New("prompt_cache_profiles belong to the provider kind catalog"))
	}
	if len(local.ToolCallRejectionProfiles) > 0 {
		return unreadable(errors.New("tool_call_rejection_profiles belong to the provider kind catalog"))
	}
	localPromptCache := supportedDeviceRules(&warnings, api.ModelRuleTableModelPromptCache, local.ModelPromptCache)
	if err := providerprofile.ValidatePromptCache(ship.PromptCacheProfiles, localPromptCache); err != nil {
		return unreadable(err)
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
			return unreadable(err)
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
		return existing, fmt.Errorf("duplicate id %q", incoming.ID)
	})
	if err != nil {
		return unreadable(err)
	}
	thinkingRules = append(append([]modelinfo.ThinkingRule(nil), localThinking...), thinkingRules...)
	cutoffRules = append(append([]modelinfo.CutoffRule(nil), localCutoff...), cutoffRules...)

	capacity, err := ship.Capacity.Policy()
	if err != nil {
		return fmt.Errorf("provider kind catalog: %w", err)
	}
	capacity, err = local.Capacity.Over(capacity)
	if err != nil {
		return unreadable(err)
	}

	namespaces := kinds.ModelIDNamespaces()
	rules := providerprofile.PublishCatalogRules(namespaces, thinkingRules, cutoffRules, promptCacheRules)
	c.state.Store(&catalogState{
		modelRuleWarnings: warnings,
		templates:         templates,
		entries:           entries,
		capacity:          capacity,
		rules:             rules,
		version:           present.Version,
	})
	c.basis = present.Version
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
		APIKeyEnv:                        p.APIKeyEnv,
		RequiresAPIKey:                   requires,
		RequiresAPIKeyOverride:           p.RequiresAPIKey != nil,
		AmbientAuth:                      p.AmbientAuth,
		Models:                           modelinfo.CloneEntries(p.Models),
		MaxConcurrentRequests:            p.MaxConcurrentRequests,
		LocalFree:                        p.LocalFree,
		SecretScreenTrust:                strings.TrimSpace(p.SecretScreenTrust),
		SecretScreenTrustOperation:       strings.TrimSpace(p.SecretScreenTrustOperation),
		Platforms:                        append([]string(nil), p.Platforms...),
		HTTPRetry:                        p.HTTPRetry.Clone(),
		HTTPRetryOverride:                p.HTTPRetryOverride != nil,
		RejectionReasons:                 append([]ProviderRejectionRule(nil), p.RejectionReasons...),
		RejectionReasonsOverride:         len(p.RejectionReasons) > 0,
		PromptCache:                      p.PromptCache,
		ToolCallRejections:               p.ToolCallRejections,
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

func cloneCatalogEntry(entry CatalogEntry) CatalogEntry {
	entry.RejectionReasons = append([]ProviderRejectionRule(nil), entry.RejectionReasons...)
	entry.Models = modelinfo.CloneEntries(entry.Models)
	entry.Platforms = append([]string(nil), entry.Platforms...)
	entry.HTTPRetry = entry.HTTPRetry.Clone()
	return entry
}

func cloneProviderEntry(entry ProviderEntry) ProviderEntry {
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
	found := false
	err := c.save(func(cfg *ProviderConfig) error {
		before := len(cfg.Providers)
		cfg.Providers = slices.DeleteFunc(cfg.Providers, func(p ProviderEntry) bool { return p.ID == id })
		found = len(cfg.Providers) != before
		return nil
	})
	return found, err
}

// deviceProviders is the providers file with the retired keys it still carries.
type deviceProviders struct {
	ProviderConfig `yaml:",inline"`
	retired        []RetiredKeyNotice
}

func (c *ProviderCatalog) localFile() settingsfile.File[deviceProviders] {
	return settingsfile.File[deviceProviders]{Path: c.localPath, Decode: func(data []byte) (deviceProviders, error) {
		cfg, retired, err := decodeDeviceProviderConfig(data)
		return deviceProviders{ProviderConfig: cfg, retired: retired}, err
	}}
}

// save changes the providers file the entries in use came from.
func (c *ProviderCatalog) save(change func(*ProviderConfig) error) error {
	saved, err := c.localFile().Update(func(present settingsfile.Content[deviceProviders]) (*deviceProviders, error) {
		if present.Version != c.basis {
			return nil, settingsfile.ErrChanged
		}
		if err := change(&present.Value.ProviderConfig); err != nil {
			return nil, err
		}
		return &present.Value, nil
	})
	if err != nil {
		return err
	}
	c.basis = saved.Version
	return nil
}

// Put stores one complete live instance.
func (c *ProviderCatalog) Put(entry ProviderEntry) error {
	c.mutationMu.Lock()
	defer c.mutationMu.Unlock()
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
	return c.save(func(cfg *ProviderConfig) error {
		at := slices.IndexFunc(cfg.Providers, func(p ProviderEntry) bool { return p.ID == entry.ID })
		if at < 0 {
			cfg.Providers = append(cfg.Providers, entry)
			return nil
		}
		if existing, incoming := providerEntryKind(cfg.Providers[at]), providerEntryKind(entry); existing != incoming {
			return fmt.Errorf("provider %q: kind is immutable (%q to %q)", entry.ID, existing, incoming)
		}
		cfg.Providers[at] = entry
		return nil
	})
}

func providerEntryKind(entry ProviderEntry) string {
	kind := strings.TrimSpace(entry.Kind)
	if kind == "" {
		kind = strings.TrimSpace(entry.ID)
	}
	return kind
}
