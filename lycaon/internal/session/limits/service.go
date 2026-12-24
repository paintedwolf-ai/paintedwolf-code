package limits

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/pkg/api"
)

type Provider interface {
	SessionLimits(string) (settings.SessionLimits, error)
}
type Roots interface {
	SettingsPath(context.Context, *api.Session) (string, error)
	SettingsRoots(context.Context, *api.Session) ([]string, error)
}
type ModelPolicySource interface {
	GetForProjectRoots([]string) (llm.ModelPolicy, error)
}
type ConfigSource interface {
	Config() compaction.CompactionConfig
}

type Service struct {
	mu       sync.RWMutex
	defaults settings.SessionLimits
	provider Provider
	roots    Roots
	policy   ModelPolicySource
	windows  llm.ContextLengthLookup
	fallback ConfigSource
}

func New(defaults settings.SessionLimits, roots Roots) *Service {
	return &Service{defaults: settings.NormalizeSessionLimits(defaults), roots: roots}
}
func (m *Service) Defaults() settings.SessionLimits {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.defaults
}

// ProviderNamespace returns the declared model_id_namespace for providerID when
// the configured window lookup knows the provider instance.
func (m *Service) ProviderNamespace(providerID string) (providerkind.ModelIDNamespace, bool) {
	if m == nil {
		return providerkind.ModelIDNamespaceNone, false
	}
	m.mu.RLock()
	lookup := m.windows
	m.mu.RUnlock()
	if nl, ok := lookup.(llm.ProviderNamespaceLookup); ok {
		return nl.ProviderNamespace(providerID)
	}
	return providerkind.ModelIDNamespaceNone, false
}
func (m *Service) SetDefaults(defaults settings.SessionLimits) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.defaults = settings.NormalizeSessionLimits(defaults)
}
func (m *Service) SetProvider(provider Provider) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.provider = provider
}
func (m *Service) SetModelSources(policy ModelPolicySource, windows llm.ContextLengthLookup) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.policy, m.windows = policy, windows
}
func (m *Service) SetFallback(config ConfigSource) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fallback = config
}
func (m *Service) SetMaxIterations(n int) {
	if n > 0 {
		m.mu.Lock()
		m.defaults.MaxIterations = n
		m.mu.Unlock()
	}
}

// Effective returns the limits that hold for a session. An error means the
// project's own limits are unknown, so the device's must not stand in for them.
func (m *Service) Effective(ctx context.Context, sess *api.Session) (settings.SessionLimits, error) {
	m.mu.RLock()
	lim, provider, roots := m.defaults, m.provider, m.roots
	m.mu.RUnlock()
	projectDir := ""
	var rootPaths []string
	if roots != nil {
		var err error
		if projectDir, err = roots.SettingsPath(ctx, sess); err != nil {
			return settings.SessionLimits{}, err
		}
		if rootPaths, err = roots.SettingsRoots(ctx, sess); err != nil {
			return settings.SessionLimits{}, err
		}
	}
	if provider != nil && sess != nil {
		var err error
		if lim, err = provider.SessionLimits(projectDir); err != nil {
			return settings.SessionLimits{}, err
		}
	}
	_, derived := m.resolveForSession(rootPaths, sess)
	return settings.ApplyDerivedSessionLimits(lim, derived), nil
}

// Compaction sizes the context budget. It limits nothing the project decides,
// so a project that cannot be read is sized from the device's model policy.
func (m *Service) Compaction(ctx context.Context, sess *api.Session) compaction.CompactionConfig {
	var paths []string
	if m.roots != nil {
		if own, err := m.roots.SettingsRoots(ctx, sess); err == nil {
			paths = own
		}
	}
	cfg, _ := m.resolveForSession(paths, sess)
	return cfg
}

// WorkerSummaryMaxChars bounds a worker brief by the live budget of the
// coordinator that receives it. Worker prompts and report checks both read it.
func (m *Service) WorkerSummaryMaxChars(ctx context.Context, parent *api.Session) int {
	return m.Compaction(ctx, parent).MaxWorkerSummaryChars
}

func (m *Service) resolveForSession(projectDirs []string, sess *api.Session) (compaction.CompactionConfig, llm.SessionLimitFields) {
	cfg, derived := m.ResolveRoots(projectDirs)
	if sess == nil || sess.Model == "" {
		return cfg, derived
	}
	m.mu.RLock()
	lookup, fallbackConfig := m.windows, m.fallback
	m.mu.RUnlock()
	base := baseConfig(fallbackConfig)
	policy := llm.ModelPolicy{Coordinator: llm.ModelRef{ProviderID: sess.ProviderID, Model: sess.Model}}
	if resolved, resolvedDerived, err := llm.ApplyLiveBudget(base, policy, lookup, modelinfo.DefaultModelContextWindows()); err == nil {
		return resolved, resolvedDerived
	}
	return cfg, derived
}

func (m *Service) ResolveRoots(projectDirs []string) (compaction.CompactionConfig, llm.SessionLimitFields) {
	var policySource ModelPolicySource
	var lookup llm.ContextLengthLookup
	var fallbackConfig ConfigSource
	if m != nil {
		m.mu.RLock()
		policySource, lookup, fallbackConfig = m.policy, m.windows, m.fallback
		m.mu.RUnlock()
	}
	base := baseConfig(fallbackConfig)
	if policySource == nil {
		return fallbackBudget(base)
	}
	policy, err := policySource.GetForProjectRoots(projectDirs)
	if err != nil {
		return fallbackBudget(base)
	}
	cfg, derived, err := llm.ApplyLiveBudget(base, policy, lookup, modelinfo.DefaultModelContextWindows())
	if err != nil {
		return fallbackBudget(base)
	}
	return cfg, derived
}

func baseConfig(source ConfigSource) compaction.CompactionConfig {
	if source != nil {
		return source.Config()
	}
	return compaction.DefaultCompactionConfig()
}

// fallbackBudget applies the live budget with no model policy, which sizes
// from the fallback true window. A base the derivation refuses falls back to
// the bundled defaults, which are validated when loaded.
func fallbackBudget(base compaction.CompactionConfig) (compaction.CompactionConfig, llm.SessionLimitFields) {
	windows := modelinfo.DefaultModelContextWindows()
	if cfg, derived, err := llm.ApplyLiveBudget(base, llm.ModelPolicy{}, nil, windows); err == nil {
		return cfg, derived
	}
	cfg, derived, _ := llm.ApplyLiveBudget(compaction.DefaultCompactionConfig(), llm.ModelPolicy{}, nil, windows)
	return cfg, derived
}
