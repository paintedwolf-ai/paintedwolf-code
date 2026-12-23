package promptcache

import "fmt"

// WindowSweepCells returns the 6 required window × mode cells:
// 32K / 131K / 1M × auto / explicit.
func WindowSweepCells(cfg ConfigBudgetSnapshot) []WindowCell {
	windows := []struct {
		label  string
		tokens int
	}{
		{label: "32k", tokens: 32768},
		{label: "131k", tokens: 131072},
		{label: "1m", tokens: 1048576},
	}
	modes := []WindowSourceMode{WindowSourceAuto, WindowSourceExplicit}
	cells := make([]WindowCell, 0, len(windows)*len(modes))
	for _, w := range windows {
		for _, mode := range modes {
			live := w.tokens
			if mode == WindowSourceAuto {
				live = (w.tokens * cfg.LiveBudgetPct) / 100
				if cfg.MaxLiveBudgetTokens > 0 && live > cfg.MaxLiveBudgetTokens {
					live = cfg.MaxLiveBudgetTokens
				}
			}
			crossesMaxLive := mode == WindowSourceExplicit && live > cfg.MaxLiveBudgetTokens
			ceilings := []string{"chunk_token_threshold", "summary_input_tokens"}
			if w.tokens >= 131072 {
				ceilings = append(ceilings, "agents_md_root_18kb")
			}
			if crossesMaxLive {
				ceilings = append(ceilings, "max_live_budget_196608")
			}
			cells = append(cells, WindowCell{
				ID:                        fmt.Sprintf("%s_%s", w.label, mode),
				PhysicalWindowTokens:      w.tokens,
				Mode:                      mode,
				EffectiveLiveBudgetTokens: live,
				CrossesMaxLiveCeiling:     crossesMaxLive,
				CrossesContentCeilings:    ceilings,
				ExpectedOutputReserve:     4096,
				ExpectedHeadroom:          1024,
			})
		}
	}
	return cells
}

// ScriptedWorkloads returns the 4 canonical workloads.
func ScriptedWorkloads() []WorkloadScript {
	return []WorkloadScript{
		{
			ID:                       "implementation_long",
			Description:              "300-call implement workload with 18 KB root guidance, nested guidance, 1-40 KB tool results, wide batches, 2 full reductions + late enrichment, warm predictions, parked verification, and idle/concurrency variants",
			Mode:                     "implement",
			TotalModelCalls:          300,
			RootGuidanceBytes:        18 * 1024,
			NestedGuidanceDirs:       []string{"sub/AGENTS.md", "pkg/feature/AGENTS.md"},
			ToolResultMinBytes:       1 * 1024,
			ToolResultMaxBytes:       40 * 1024,
			WideBatchToolCount:       8,
			FullReductionCount:       2,
			LateEnrichmentCount:      2,
			WarmPredictionCount:      2,
			ParkedVerificationSteps:  1,
			WorkerCount:              0,
			RestartAtCall:            0,
			IdleGapMinutes:           10,
			ConcurrentUtilityVariant: true,
		},
		{
			ID:                       "review_short",
			Description:              "40-call Ask review workload verifying standing prefix reuse and read-only evidence recall without compaction",
			Mode:                     "ask",
			TotalModelCalls:          40,
			RootGuidanceBytes:        4 * 1024,
			NestedGuidanceDirs:       []string{"docs/AGENTS.md"},
			ToolResultMinBytes:       1 * 1024,
			ToolResultMaxBytes:       12 * 1024,
			WideBatchToolCount:       4,
			FullReductionCount:       0,
			LateEnrichmentCount:      0,
			WarmPredictionCount:      1,
			ParkedVerificationSteps:  0,
			WorkerCount:              0,
			RestartAtCall:            0,
			IdleGapMinutes:           0,
			ConcurrentUtilityVariant: false,
		},
		{
			ID:                       "worker_fanout",
			Description:              "Coordinator plus 3 concurrent workers exercising per-agent cache partitioning, worker result briefings, and overlay promotion",
			Mode:                     "implement",
			TotalModelCalls:          90,
			RootGuidanceBytes:        8 * 1024,
			NestedGuidanceDirs:       []string{"worker-a/AGENTS.md", "worker-b/AGENTS.md", "worker-c/AGENTS.md"},
			ToolResultMinBytes:       1 * 1024,
			ToolResultMaxBytes:       16 * 1024,
			WideBatchToolCount:       6,
			FullReductionCount:       1,
			LateEnrichmentCount:      1,
			WarmPredictionCount:      1,
			ParkedVerificationSteps:  1,
			WorkerCount:              3,
			RestartAtCall:            0,
			IdleGapMinutes:           0,
			ConcurrentUtilityVariant: true,
		},
		{
			ID:                       "restart_mid_session",
			Description:              "300-call session restarted at call 150 keeping resident provider cache independent of host tracker state",
			Mode:                     "implement",
			TotalModelCalls:          300,
			RootGuidanceBytes:        18 * 1024,
			NestedGuidanceDirs:       []string{"sub/AGENTS.md"},
			ToolResultMinBytes:       1 * 1024,
			ToolResultMaxBytes:       32 * 1024,
			WideBatchToolCount:       6,
			FullReductionCount:       2,
			LateEnrichmentCount:      2,
			WarmPredictionCount:      1,
			ParkedVerificationSteps:  1,
			WorkerCount:              0,
			RestartAtCall:            150,
			IdleGapMinutes:           5,
			ConcurrentUtilityVariant: true,
		},
	}
}
