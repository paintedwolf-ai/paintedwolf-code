// Package limitstest states test compaction budgets in the inputs sessions
// resolve them from.
package limitstest

import (
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/settings"
)

// Fixed is a limits provider that answers the same limits for every project.
type Fixed settings.SessionLimits

func (f Fixed) SessionLimits(string) settings.SessionLimits { return settings.SessionLimits(f) }

// Iterations states the default limits with another iteration cap.
func Iterations(n int) Fixed {
	limits := settings.DefaultSessionLimits()
	limits.MaxIterations = n
	return Fixed(limits)
}

// Window is a compaction budget as percentages of an explicit window. A zero
// percentage keeps the base config's.
type Window struct {
	Tokens, TriggerPct, HardCeilingPct, TargetPct int
}

type fixedConfig compaction.CompactionConfig

func (c fixedConfig) Config() compaction.CompactionConfig { return compaction.CompactionConfig(c) }

// Budget states base's budget as w and returns the config a session without a
// model resolves from it. Absolute ceiling and target tokens are not inputs:
// the live budget derives them from the window.
func Budget(t testing.TB, base compaction.CompactionConfig, w Window) compaction.CompactionConfig {
	t.Helper()
	base.WindowSource = compaction.WindowSourceExplicit
	base.ModelContextWindow = w.Tokens
	if w.TriggerPct > 0 {
		base.BudgetTriggerPct = w.TriggerPct
	}
	if w.HardCeilingPct > 0 {
		base.HardCeilingPct = w.HardCeilingPct
	}
	if w.TargetPct > 0 {
		base.TargetTokensPct = w.TargetPct
	}
	resolver := limits.New(settings.DefaultSessionLimits(), nil)
	resolver.SetFallback(fixedConfig(base))
	cfg, _ := resolver.ResolveRoots(nil)
	if cfg.WindowSource != compaction.WindowSourceExplicit || cfg.ModelContextWindow != w.Tokens {
		t.Fatalf("budget %+v resolved to %s window %d", w, cfg.WindowSource, cfg.ModelContextWindow)
	}
	return cfg
}
