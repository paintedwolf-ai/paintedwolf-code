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
	SessionLimits(string) settings.SessionLimits
}
type Roots interface {
	SettingsPath(context.Context, *api.Session) string
	SettingsRoots(context.Context, *api.Session) []string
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
	runSpend func(ctx context.Context, sessionID string) (float64, bool)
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
func (m *Service) SetRunSpendLookup(fn func(ctx context.Context, sessionID string) (float64, bool)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.runSpend = fn
}
func (m *Service) SetMaxIterations(n int) {
	if n > 0 {
		m.mu.Lock()
		m.defaults.MaxIterations = n
		m.mu.Unlock()
	}
}

func (m *Service) Effective(ctx context.Context, sess *api.Session) settings.SessionLimits {
	m.mu.RLock()
	lim, provider, roots, runSpend := m.defaults, m.provider, m.roots, m.runSpend
	m.mu.RUnlock()
	projectDir := ""
	var rootPaths []string
	if roots != nil {
		projectDir = roots.SettingsPath(ctx, sess)
		rootPaths = roots.SettingsRoots(ctx, sess)
	}
	if provider != nil && sess != nil {
		lim = provider.SessionLimits(projectDir)
	}
	_, derived := m.ResolveRoots(rootPaths)
	eff := settings.ApplyDerivedSessionLimits(lim, derived)
	if runSpend != nil && sess != nil && sess.ID != "" {
		if runCeiling, ok := runSpend(ctx, sess.ID); ok && runCeiling > 0 {
			if !eff.SpendCeilingEnabled || eff.SessionSpendCeilingUSD <= 0 || runCeiling < eff.SessionSpendCeilingUSD {
				eff.SpendCeilingEnabled = true
				eff.SessionSpendCeilingUSD = runCeiling
			}
		}
	}
	return eff
}

func (m *Service) Compaction(ctx context.Context, sess *api.Session) compaction.CompactionConfig {
	var paths []string
	if m.roots != nil {
		paths = m.roots.SettingsRoots(ctx, sess)
	}
	cfg, _, configured := m.resolveRoots(paths)
	if sess == nil || sess.Model == "" {
		return cfg
	}
	m.mu.RLock()
	lookup := m.windows
	m.mu.RUnlock()
	// The session's window derives each limit configuration leaves unset, not
	// the window of the project's coordinator model.
	base := cfg
	base.MaxWorkerSummaryChars = configured.MaxWorkerSummaryChars
	policy := llm.ModelPolicy{Coordinator: llm.ModelRef{ProviderID: sess.ProviderID, Model: sess.Model}}
	if resolved, _, err := llm.ApplyLiveBudget(base, policy, lookup, modelinfo.DefaultModelContextWindows()); err == nil {
		return resolved
	}
	return cfg
}

// WorkerSummaryMaxChars bounds a worker brief by the live budget of the
// coordinator that receives it. Worker prompts and report checks both read it.
func (m *Service) WorkerSummaryMaxChars(ctx context.Context, parent *api.Session) int {
	return m.Compaction(ctx, parent).MaxWorkerSummaryChars
}

func (m *Service) ResolveRoots(projectDirs []string) (compaction.CompactionConfig, llm.SessionLimitFields) {
	cfg, derived, _ := m.resolveRoots(projectDirs)
	return cfg, derived
}

// resolveRoots also returns the configuration the budget was derived from.
func (m *Service) resolveRoots(projectDirs []string) (compaction.CompactionConfig, llm.SessionLimitFields, compaction.CompactionConfig) {
	var policySource ModelPolicySource
	var lookup llm.ContextLengthLookup
	var fallbackConfig ConfigSource
	if m != nil {
		m.mu.RLock()
		policySource, lookup, fallbackConfig = m.policy, m.windows, m.fallback
		m.mu.RUnlock()
	}
	if policySource == nil {
		return fallbackBudget(fallbackConfig)
	}
	policy, err := policySource.GetForProjectRoots(projectDirs)
	if err != nil {
		return fallbackBudget(fallbackConfig)
	}
	configured := compaction.DefaultCompactionConfig()
	cfg, derived, err := llm.ApplyLiveBudget(configured, policy, lookup, modelinfo.DefaultModelContextWindows())
	if err != nil {
		return fallbackBudget(fallbackConfig)
	}
	return cfg, derived, configured
}

func fallbackBudget(source ConfigSource) (compaction.CompactionConfig, llm.SessionLimitFields, compaction.CompactionConfig) {
	configured := compaction.DefaultCompactionConfig()
	if source != nil {
		configured = source.Config()
	}
	cfg := configured
	derived := llm.CappedSessionLimits(configured)
	if cfg.MaxWorkerSummaryChars <= 0 {
		cfg.MaxWorkerSummaryChars = derived.MaxWorkerSummaryChars
	}
	return cfg, derived, configured
}
