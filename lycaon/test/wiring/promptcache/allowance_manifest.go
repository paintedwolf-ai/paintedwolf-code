package promptcache

import (
	"fmt"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
)

// BuildAllowanceMatrix constructs the complete independent PC03 manifest
// across all 4 workloads × 6 window cells (24 cells). Every size bound comes
// from shipped YAML configs and route residual capacity — never from candidate
// serializers or measured candidate output.
func BuildAllowanceMatrix(cfg ConfigBudgetSnapshot) ([]AllowanceManifest, error) {
	workloads := ScriptedWorkloads()
	windows := WindowSweepCells(cfg)
	out := make([]AllowanceManifest, 0, len(workloads)*len(windows))
	for _, w := range workloads {
		for _, cell := range windows {
			m, err := buildCellManifest(cfg, w, cell)
			if err != nil {
				return nil, err
			}
			out = append(out, m)
		}
	}
	return out, nil
}

func buildCellManifest(cfg ConfigBudgetSnapshot, w WorkloadScript, cell WindowCell) (AllowanceManifest, error) {
	inventory, err := buildSendInventory(cfg, w, cell)
	if err != nil {
		return AllowanceManifest{}, err
	}
	return AllowanceManifest{
		WorkloadID:     w.ID,
		WindowCellID:   cell.ID,
		Script:         w,
		Window:         cell,
		Equivalence:    w.Equivalence,
		SendInventory:  inventory,
		SplitGroups:    buildSplitGroups(),
		LocalSummarize: buildLocalSummarizeExpectation(cfg, w),
		Assumptions:    defaultUnresolvedAssumptions(),
	}, nil
}

func buildSendInventory(cfg ConfigBudgetSnapshot, w WorkloadScript, cell WindowCell) ([]ProducerOccurrenceAllowance, error) {
	var out []ProducerOccurrenceAllowance
	// Derive every expected allowance independently from pinned YAML configs,
	// scripted route capacity, and fixture arithmetic—never from candidate
	// spec.ResolveBudget—so a defective production resolver fails verification.
	add := func(
		kind modelcall.SessionProducerKind,
		purpose string,
		isForeground bool,
		sends, refusals int,
		retrySteps []int,
		refusalCode string,
		cfgIn, cfgOut, instrTokens, framingTokens int,
		budgetSource string,
	) {
		outReserve := cfgOut
		if outReserve <= 0 {
			outReserve = cell.ExpectedOutputReserve
		}
		physicalResidual := max(0, cell.PhysicalWindowTokens-outReserve-cell.ExpectedHeadroom)
		usesResidual := false
		maxIn := cfgIn
		if isForeground {
			maxIn = min(cell.EffectiveLiveBudgetTokens, physicalResidual)
		} else if maxIn <= 0 {
			maxIn = physicalResidual
			usesResidual = true
		} else if maxIn > physicalResidual {
			maxIn = physicalResidual
		}
		payloadCap := max(0, maxIn-instrTokens-framingTokens)
		out = append(out, ProducerOccurrenceAllowance{
			Kind:                       kind,
			Purpose:                    purpose,
			CorrelationPrefix:          fmt.Sprintf("%s:%s:%s", w.ID, cell.ID, kind),
			ExpectedAttempts:           sends + refusals,
			ExpectedSends:              sends,
			ExpectedPreSendRefusals:    refusals,
			AllowedRetrySteps:          retrySteps,
			ExpectedRefusalCode:        refusalCode,
			MaxInputTokensPerSend:      maxIn,
			PayloadAllowanceTokens:     payloadCap,
			InstructionAllowanceTokens: instrTokens,
			FramingAllowanceTokens:     framingTokens,
			MaxOutputTokensPerSend:     outReserve,
			BudgetSource:               budgetSource,
			UsesResidualRouteCap:       usesResidual,
		})
	}

	coordInstr := cfg.CoordinatorTripartiteLimitBytes/4 + cfg.CoordinatorToolsLimitBytes/4
	workerInstr := cfg.WorkerPersonaLimitBytes/4 + cfg.WorkerToolsLimitBytes/4
	coordCalls := w.TotalModelCalls
	workerCalls := 0
	if w.WorkerCount > 0 {
		workerCalls = w.WorkerCount * 15
		coordCalls = w.TotalModelCalls - workerCalls
	}
	add(modelcall.ProducerCoordinator, "", true, coordCalls, 0, []int{2}, "", 0, cell.ExpectedOutputReserve, coordInstr, 256, "live_budget")
	if workerCalls > 0 {
		add(modelcall.ProducerWorker, "", true, workerCalls, 0, []int{2}, "", 0, cell.ExpectedOutputReserve, workerInstr, 192, "live_budget")
	}
	if w.FullReductionCount > 0 {
		add(modelcall.ProducerCompactionInitial, "compaction", false, w.FullReductionCount, 0, []int{1}, "", cfg.SummaryInputTokens, cfg.SummaryOutputTokens, 512, 128, "compaction.summary_input_tokens")
		add(modelcall.ProducerCompactionRetry, "compaction", false, 1, 0, nil, "", cfg.SummaryRetryInputTokens, cfg.SummaryOutputTokens, 512, 128, "compaction.summary_retry_input_tokens")
		add(modelcall.ProducerCompactionChunk, "compaction", false, w.FullReductionCount, 0, nil, "", cfg.ChunkTokenThreshold, cfg.ChunkTargetTokens, 384, 128, "compaction.chunk_token_threshold")
	}
	if w.LateEnrichmentCount > 0 {
		add(modelcall.ProducerCompactionEnrichment, "compaction", false, w.LateEnrichmentCount, 0, []int{1}, "", cfg.SummaryInputTokens, cfg.SummaryOutputTokens, 512, 128, "compaction.summary_input_tokens")
	}
	if w.WarmPredictionCount > 0 {
		add(modelcall.ProducerWarmSeed, "warm_seed", false, w.WarmPredictionCount, 1, nil, "provider_context_too_small", 0, 512, 512, 128, "route_residual_capacity")
	}
	add(modelcall.ProducerSessionTitle, "session_title", false, 1, 0, []int{1}, "", 0, 1024, 256, 64, "route_residual_capacity")
	if w.ConcurrentUtilityVariant {
		add(modelcall.ProducerCurate, "curate", false, 1, 0, []int{1}, "", 0, 1024, 512, 128, "route_residual_capacity")
	}
	if w.WorkerCount > 0 {
		add(modelcall.ProducerBriefingWorkerResult, "worker_result", false, w.WorkerCount, 0, nil, "", 0, 512, 384, 128, "route_residual_capacity")
	}
	return out, nil
}

func buildSplitGroups() []SplitGroupSpec {
	return []SplitGroupSpec{
		{
			RouteKind:               "direct_claude",
			GroupIDs:                []string{"tools_schema", "standing_system", "pre_history_agents_md", "canonical_history", "volatile_tail"},
			WrapperOverheadTokens:   192,
			RepeatedBlockCount:      2,
			EligibleCheckpointTiers: []string{"standing", "history"},
		},
		{
			RouteKind:               "automatic_prefix",
			GroupIDs:                []string{"tools_schema", "standing_system", "pre_history_agents_md", "canonical_history", "volatile_tail"},
			WrapperOverheadTokens:   128,
			RepeatedBlockCount:      1,
			EligibleCheckpointTiers: []string{"automatic_longest_prefix"},
		},
	}
}

func buildLocalSummarizeExpectation(cfg ConfigBudgetSnapshot, w WorkloadScript) LocalSummarizeExpectation {
	return LocalSummarizeExpectation{
		Activated:               w.LocalSummarizeInvoked,
		ActualProducerPath:      "internal/tools/native/summarize",
		InputBudgetTokens:       cfg.SummarizeInputBudgetTokens,
		WireBudgetTokens:        cfg.SummarizeWireBudgetTokens,
		ProviderSendCount:       0, // Local structural summarizer never emits a provider send.
		ModelVisiblePayloadMax:  cfg.SummarizeWireBudgetTokens,
		PreservesRecallPointers: true,
	}
}

func defaultUnresolvedAssumptions() []UnresolvedAssumption {
	return []UnresolvedAssumption{
		{
			ID:          "PC01-wire-attempt-provenance",
			Dependency:  "PC01",
			Description: "Per-attempt wire capture and source-range side table reconciling 1 serialization to N physical HTTP attempts (including inner retries and pre-send refusals) will bind into this manifest once PC01 merges.",
		},
		{
			ID:          "PC02-calibrated-cache-simulator",
			Dependency:  "PC02",
			Description: "Reference cumulative base-input-equivalent cost scoring (direct Claude 5m/1h write/read tiers and automatic prefix route) awaits PC02's calibrated cache simulator.",
		},
		{
			ID:          "PC03-loopback-fake-wiring",
			Dependency:  "PC01+PC02",
			Description: "Loopback fake endpoint transport, ManualClock wiring, and negative route-isolation fixture will execute these 4 workloads × 6 window cells once PC01 and PC02 land.",
		},
		{
			ID:          "PC08-cache-refresh-producer",
			Dependency:  "PC08",
			Description: "SessionProducerKind ProducerRefresh is registered and classified now; live refresh dispatch and refresh-vs-no-refresh savings assertions activate when optional cache refresh lands.",
		},
	}
}
