package settings_test

import (
	"math"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSessionLimitsKimiDerived(t *testing.T) {
	derived := llm.ScaleLimitsFromTrueWindow(262144)
	got := settings.ApplyDerivedSessionLimits(settings.SessionLimits{}, derived)
	if got.MaxToolResultBytes != 524288 {
		t.Fatalf("MaxToolResultBytes = %d want 524288", got.MaxToolResultBytes)
	}
	if got.MaxCoordinatorLoopCycles != 256 {
		t.Fatalf("MaxCoordinatorLoopCycles = %d want 256", got.MaxCoordinatorLoopCycles)
	}
	if derived.MaxWorkerSummaryChars != 16384 {
		t.Fatalf("MaxWorkerSummaryChars = %d want 16384", derived.MaxWorkerSummaryChars)
	}
}

func TestSessionLimits32kDerived(t *testing.T) {
	derived := llm.ScaleLimitsFromTrueWindow(32768)
	got := settings.ApplyDerivedSessionLimits(settings.SessionLimits{}, derived)
	if got.MaxToolResultBytes != 65536 {
		t.Fatalf("MaxToolResultBytes = %d want 65536", got.MaxToolResultBytes)
	}
	if got.MaxCoordinatorLoopCycles != 32 {
		t.Fatalf("MaxCoordinatorLoopCycles = %d want 32", got.MaxCoordinatorLoopCycles)
	}
	if derived.MaxWorkerSummaryChars != 2048 {
		t.Fatalf("MaxWorkerSummaryChars = %d want 2048", derived.MaxWorkerSummaryChars)
	}
}

func TestSessionLimitsOverlayCappedByDerivedCeiling(t *testing.T) {
	derived262 := llm.ScaleLimitsFromTrueWindow(262144)
	overlay := settings.SessionLimits{MaxToolResultBytes: 99999}
	got := settings.ApplyDerivedSessionLimits(overlay, derived262)
	if got.MaxToolResultBytes != 99999 {
		t.Fatalf("MaxToolResultBytes = %d want smaller positive override 99999", got.MaxToolResultBytes)
	}
	if got.MaxCoordinatorLoopCycles != 256 {
		t.Fatalf("MaxCoordinatorLoopCycles = %d want derived 256", got.MaxCoordinatorLoopCycles)
	}
	// At 32k (derived 65536), a larger configured override is capped to the derived ceiling
	// while preserving the caller's stored preference struct untouched.
	got32 := settings.ApplyDerivedSessionLimits(overlay, llm.ScaleLimitsFromTrueWindow(32768))
	if got32.MaxToolResultBytes != 65536 {
		t.Fatalf("MaxToolResultBytes = %d want derived ceiling 65536 at 32k", got32.MaxToolResultBytes)
	}
	if overlay.MaxToolResultBytes != 99999 {
		t.Fatalf("stored preference mutated: %d want 99999", overlay.MaxToolResultBytes)
	}
	// Persisted legacy value above 524288 is capped at 524288.
	legacy := settings.SessionLimits{MaxToolResultBytes: 2_000_000}
	gotLegacy := settings.ApplyDerivedSessionLimits(legacy, derived262)
	if gotLegacy.MaxToolResultBytes != 524288 {
		t.Fatalf("legacy MaxToolResultBytes = %d want derived ceiling 524288", gotLegacy.MaxToolResultBytes)
	}
	if legacy.MaxToolResultBytes != 2_000_000 {
		t.Fatalf("legacy stored preference mutated: %d", legacy.MaxToolResultBytes)
	}
}

func TestSessionLimitsSkipsUnlistedFields(t *testing.T) {
	base := settings.DefaultSessionLimits()
	wantTimeout := base.LLMTurnTimeoutSec
	wantStall := base.LLMStreamStallTimeoutSec
	wantAwait := base.AwaitParentWorkersTimeoutSec
	got := settings.ApplyDerivedSessionLimits(base, llm.ScaleLimitsFromTrueWindow(32768))
	if got.LLMTurnTimeoutSec != wantTimeout {
		t.Fatalf("LLMTurnTimeoutSec changed: %d → %d", wantTimeout, got.LLMTurnTimeoutSec)
	}
	if got.LLMStreamStallTimeoutSec != wantStall {
		t.Fatalf("LLMStreamStallTimeoutSec changed: %d → %d", wantStall, got.LLMStreamStallTimeoutSec)
	}
	if got.AwaitParentWorkersTimeoutSec != wantAwait {
		t.Fatalf("AwaitParentWorkersTimeoutSec changed: %d → %d", wantAwait, got.AwaitParentWorkersTimeoutSec)
	}
}

func TestApplyLiveBudgetWorkerSummaryCappedByDerivedCeiling(t *testing.T) {
	windows := modelinfo.DefaultModelContextWindows()
	policy := llm.ModelPolicy{
		Coordinator: llm.ModelRef{Model: "accounts/fireworks/models/kimi-k2p7-code"},
	}

	// Override above derived ceiling (16384) is capped to 16384.
	cfgAbove := compaction.DefaultCompactionConfig()
	cfgAbove.MaxWorkerSummaryChars = 99999
	outAbove, limAbove, err := llm.ApplyLiveBudget(cfgAbove, policy, nil, windows)
	testutil.FailErr(t, "llm.ApplyLiveBudget above ceiling failed", err)
	if outAbove.MaxWorkerSummaryChars != 16384 || limAbove.MaxWorkerSummaryChars != 16384 {
		t.Fatalf("MaxWorkerSummaryChars = %d (limits=%d) want capped 16384", outAbove.MaxWorkerSummaryChars, limAbove.MaxWorkerSummaryChars)
	}
	if cfgAbove.MaxWorkerSummaryChars != 99999 {
		t.Fatalf("stored preference mutated: %d", cfgAbove.MaxWorkerSummaryChars)
	}

	// Smaller positive override remains effective.
	cfgBelow := compaction.DefaultCompactionConfig()
	cfgBelow.MaxWorkerSummaryChars = 4096
	outBelow, _, err := llm.ApplyLiveBudget(cfgBelow, policy, nil, windows)
	testutil.FailErr(t, "llm.ApplyLiveBudget below ceiling failed", err)
	if outBelow.MaxWorkerSummaryChars != 4096 {
		t.Fatalf("MaxWorkerSummaryChars = %d want smaller override 4096", outBelow.MaxWorkerSummaryChars)
	}

	// Explicit 1M window preserves 1M session window and 1024 loop cycles while
	// capping sizingWindow to 262144 (524288 bytes / 16384 chars).
	cfgExplicit := compaction.DefaultCompactionConfig()
	cfgExplicit.WindowSource = compaction.WindowSourceExplicit
	cfgExplicit.ModelContextWindow = 1048576
	cfgExplicit.MaxWorkerSummaryChars = 50000
	outExp, limExp, err := llm.ApplyLiveBudget(cfgExplicit, policy, nil, windows)
	testutil.FailErr(t, "llm.ApplyLiveBudget explicit 1M failed", err)
	if outExp.ModelContextWindow != 1048576 {
		t.Fatalf("explicit 1M ModelContextWindow = %d want 1048576", outExp.ModelContextWindow)
	}
	if limExp.MaxToolResultBytes != 524288 {
		t.Fatalf("explicit 1M MaxToolResultBytes = %d want 524288", limExp.MaxToolResultBytes)
	}
	if limExp.MaxWorkerSummaryChars != 16384 || outExp.MaxWorkerSummaryChars != 16384 {
		t.Fatalf("explicit 1M MaxWorkerSummaryChars = %d (limits=%d) want 16384", outExp.MaxWorkerSummaryChars, limExp.MaxWorkerSummaryChars)
	}
	if limExp.MaxCoordinatorLoopCycles != 1024 {
		t.Fatalf("explicit 1M MaxCoordinatorLoopCycles = %d want 1024 (from trueWindow)", limExp.MaxCoordinatorLoopCycles)
	}
}

func TestSizingWindowAndApplyLiveBudgetOverflowSafeNearMaxInt(t *testing.T) {
	// Near-MaxInt trueWindow and maxLive must never overflow in SizingWindowForBudget or ApplyLiveBudget.
	if got := llm.SizingWindowForBudget(math.MaxInt, 75, 196608); got != 262144 {
		t.Fatalf("SizingWindowForBudget(MaxInt, 75, 196608) = %d want 262144", got)
	}
	if got := llm.SizingWindowForBudget(1048576, 75, math.MaxInt); got != 1048576 {
		t.Fatalf("SizingWindowForBudget(1M, 75, MaxInt) = %d want 1048576", got)
	}
	if got := llm.SizingWindowForBudget(math.MaxInt, 100, math.MaxInt); got != math.MaxInt {
		t.Fatalf("SizingWindowForBudget(MaxInt, 100, MaxInt) = %d want MaxInt", got)
	}
	if scaled := llm.ScaleLimitsFromTrueWindow(math.MaxInt); scaled.MaxToolResultBytes != math.MaxInt || scaled.MaxToolResultBytes <= 0 {
		t.Fatalf("ScaleLimitsFromTrueWindow(MaxInt) overflowed: %+v", scaled)
	}

	// ApplyLiveBudget auto mode with near-MaxInt trueWindow must clamp cleanly to maxLive without overflowing.
	cfg := compaction.DefaultCompactionConfig()
	cfg.WindowSource = compaction.WindowSourceAuto
	cfg.LiveBudgetPct = 75
	cfg.MaxLiveBudgetTokens = 196608
	policy := llm.ModelPolicy{Coordinator: llm.ModelRef{ProviderID: "p", Model: "huge"}}
	out, lim, err := llm.ApplyLiveBudget(cfg, policy, maxIntWindowLookup{}, modelinfo.DefaultModelContextWindows())
	testutil.FailErr(t, "ApplyLiveBudget near MaxInt", err)
	if out.ModelContextWindow != 196608 {
		t.Fatalf("auto near-MaxInt ModelContextWindow = %d want 196608", out.ModelContextWindow)
	}
	if lim.MaxToolResultBytes != 524288 || lim.MaxWorkerSummaryChars != 16384 {
		t.Fatalf("auto near-MaxInt content limits = %+v want 524288/16384", lim)
	}
}

type maxIntWindowLookup struct{}

func (maxIntWindowLookup) ContextLength(string, string) int { return math.MaxInt }
