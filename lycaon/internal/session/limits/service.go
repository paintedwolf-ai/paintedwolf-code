package limits

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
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
	_, derived := m.resolveForSession(rootPaths, sess)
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
	cfg, _ := m.resolveForSession(paths, sess)
	return cfg
}

func (m *Service) resolveForSession(projectDirs []string, sess *api.Session) (compaction.CompactionConfig, llm.SessionLimitFields) {
	cfg, derived := m.ResolveRoots(projectDirs)
	if sess == nil || sess.Model == "" {
		return cfg, derived
	}
	m.mu.RLock()
	lookup, fallbackConfig := m.windows, m.fallback
	m.mu.RUnlock()
	base := compaction.DefaultCompactionConfig()
	if fallbackConfig != nil {
		base = fallbackConfig.Config()
	}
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
	if policySource == nil {
		return fallbackBudget(fallbackConfig)
	}
	policy, err := policySource.GetForProjectRoots(projectDirs)
	if err != nil {
		return fallbackBudget(fallbackConfig)
	}
	base := compaction.DefaultCompactionConfig()
	if fallbackConfig != nil {
		base = fallbackConfig.Config()
	}
	cfg, derived, err := llm.ApplyLiveBudget(base, policy, lookup, modelinfo.DefaultModelContextWindows())
	if err != nil {
		return fallbackBudget(fallbackConfig)
	}
	return cfg, derived
}

func fallbackBudget(source ConfigSource) (compaction.CompactionConfig, llm.SessionLimitFields) {
	cfg := compaction.DefaultCompactionConfig()
	if source != nil {
		cfg = source.Config()
	}
	sizingWindow := llm.SizingWindowForBudget(modelinfo.DefaultFallbackTrueWindow, cfg.LiveBudgetPct, cfg.MaxLiveBudgetTokens)
	derived := llm.ScaleLimitsFromTrueWindow(sizingWindow)
	derived.MaxCoordinatorLoopCycles = llm.ScaleLimitsFromTrueWindow(modelinfo.DefaultFallbackTrueWindow).MaxCoordinatorLoopCycles
	if cfg.MaxWorkerSummaryChars <= 0 || cfg.MaxWorkerSummaryChars > derived.MaxWorkerSummaryChars {
		cfg.MaxWorkerSummaryChars = derived.MaxWorkerSummaryChars
	}
	return cfg, derived
}
