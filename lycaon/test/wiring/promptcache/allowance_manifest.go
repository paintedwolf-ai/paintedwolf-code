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
	add := func(kind modelcall.SessionProducerKind, sends, refusals, retries int, refusalCode string, cfgIn, cfgOut int) error {
		spec, ok := modelcall.LookupSessionProducer(kind)
		if !ok {
			return fmt.Errorf("unregistered producer kind %q", kind)
		}
		resolved := spec.ResolveBudget(modelcall.ProducerBudgetInput{
			RouteWindow:           cell.PhysicalWindowTokens,
			OutputReserve:         cell.ExpectedOutputReserve,
			Headroom:              cell.ExpectedHeadroom,
			ConfigInputCapTokens:  cfgIn,
			ConfigOutputCapTokens: cfgOut,
		})
		maxIn := resolved.EffectiveInputCap
		if spec.IsForeground {
			maxIn = cell.EffectiveLiveBudgetTokens
			if cell.CrossesMaxLiveCeiling {
				// Legal explicit request above maxLive (196608) up to physical residual.
				maxIn = min(cell.EffectiveLiveBudgetTokens, cell.PhysicalWindowTokens-cell.ExpectedOutputReserve-cell.ExpectedHeadroom)
			}
		}
		out = append(out, ProducerOccurrenceAllowance{
			Kind:                    kind,
			Purpose:                 spec.Purpose,
			CorrelationPrefix:       fmt.Sprintf("%s:%s:%s", w.ID, cell.ID, kind),
			ExpectedAttempts:        sends + refusals,
			ExpectedSends:           sends,
			ExpectedPreSendRefusals: refusals,
			AllowedRetries:          retries,
			ExpectedRefusalCode:     refusalCode,
			MaxInputTokensPerSend:   maxIn,
			MaxOutputTokensPerSend:  resolved.OutputReserve,
			BudgetSource:            resolved.Source,
			UsesResidualRouteCap:    resolved.UsesResidualCap,
		})
		return nil
	}

	coordCalls := w.TotalModelCalls
	workerCalls := 0
	if w.WorkerCount > 0 {
		workerCalls = w.WorkerCount * 15
		coordCalls = w.TotalModelCalls - workerCalls
	}
	if err := add(modelcall.ProducerCoordinator, coordCalls, 0, 1, "", 0, cell.ExpectedOutputReserve); err != nil {
		return nil, err
	}
	if workerCalls > 0 {
		if err := add(modelcall.ProducerWorker, workerCalls, 0, 1, "", 0, cell.ExpectedOutputReserve); err != nil {
			return nil, err
		}
	}
	if w.FullReductionCount > 0 {
		if err := add(modelcall.ProducerCompactionInitial, w.FullReductionCount, 0, 1, "", cfg.SummaryInputTokens, cfg.SummaryOutputTokens); err != nil {
			return nil, err
		}
		if err := add(modelcall.ProducerCompactionRetry, 1, 0, 0, "", cfg.SummaryRetryInputTokens, cfg.SummaryOutputTokens); err != nil {
			return nil, err
		}
		if err := add(modelcall.ProducerCompactionChunk, w.FullReductionCount, 0, 0, "", cfg.ChunkTokenThreshold, cfg.ChunkTargetTokens); err != nil {
			return nil, err
		}
	}
	if w.LateEnrichmentCount > 0 {
		if err := add(modelcall.ProducerCompactionEnrichment, w.LateEnrichmentCount, 0, 1, "", cfg.SummaryInputTokens, cfg.SummaryOutputTokens); err != nil {
			return nil, err
		}
	}
	if w.WarmPredictionCount > 0 {
		if err := add(modelcall.ProducerWarmSeed, w.WarmPredictionCount, 1, 0, "provider_context_too_small", 0, 512); err != nil {
			return nil, err
		}
	}
	if err := add(modelcall.ProducerSessionTitle, 1, 0, 1, "", 0, 1024); err != nil {
		return nil, err
	}
	if w.ConcurrentUtilityVariant {
		if err := add(modelcall.ProducerCurate, 1, 0, 1, "", 0, 1024); err != nil {
			return nil, err
		}
	}
	if w.WorkerCount > 0 {
		if err := add(modelcall.ProducerBriefingWorkerResult, w.WorkerCount, 0, 0, "", 0, 512); err != nil {
			return nil, err
		}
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
