package promptcache

import (
	"github.com/lycaon/lycaon/internal/llm/modelcall"
)

// BuildAllowanceMatrix constructs the complete independent manifest
// across all 4 workloads × 6 window cells (24 cells). Every size bound comes
// from shipped YAML configs and route residual capacity — never from candidate
// serializers or measured candidate output.
func BuildAllowanceMatrix(cfg ConfigBudgetSnapshot) ([]AllowanceManifest, error) {
	workloads := ScriptedWorkloads()
	windows := WindowSweepCells(cfg)
	out := make([]AllowanceManifest, 0, len(workloads)*len(windows))
	for _, w := range workloads {
		for _, cell := range windows {
			out = append(out, buildCellManifest(cfg, w, cell))
		}
	}
	return out, nil
}

func buildCellManifest(cfg ConfigBudgetSnapshot, w WorkloadScript, cell WindowCell) AllowanceManifest {
	return AllowanceManifest{
		WorkloadID:    w.ID,
		WindowCellID:  cell.ID,
		Script:        w,
		Window:        cell,
		SendInventory: buildSendInventory(cfg, w, cell),
	}
}

func buildSendInventory(cfg ConfigBudgetSnapshot, w WorkloadScript, cell WindowCell) []ProducerOccurrenceAllowance {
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
		cfgIn, cfgOut int,
		budgetSource string,
	) {
		outReserve := cfgOut
		if outReserve <= 0 {
			outReserve = cell.ExpectedOutputReserve
		}
		physicalResidual := max(0, cell.PhysicalWindowTokens-outReserve-cell.ExpectedHeadroom)
		maxIn := cfgIn
		if isForeground {
			maxIn = min(cell.EffectiveLiveBudgetTokens, physicalResidual)
		} else if maxIn <= 0 || maxIn > physicalResidual {
			maxIn = physicalResidual
		}
		out = append(out, ProducerOccurrenceAllowance{
			Kind:                    kind,
			Purpose:                 purpose,
			ExpectedAttempts:        sends + refusals,
			ExpectedSends:           sends,
			ExpectedPreSendRefusals: refusals,
			AllowedRetrySteps:       retrySteps,
			MaxInputTokensPerSend:   maxIn,
			BudgetSource:            budgetSource,
		})
	}

	coordCalls := w.TotalModelCalls
	workerCalls := 0
	if w.WorkerCount > 0 {
		workerCalls = w.WorkerCount * 15
		coordCalls = w.TotalModelCalls - workerCalls
	}
	add(modelcall.ProducerCoordinator, "", true, coordCalls, 0, []int{2}, 0, cell.ExpectedOutputReserve, "live_budget")
	if workerCalls > 0 {
		add(modelcall.ProducerWorker, "", true, workerCalls, 0, []int{2}, 0, cell.ExpectedOutputReserve, "live_budget")
	}
	if w.FullReductionCount > 0 {
		add(modelcall.ProducerCompactionInitial, "compaction", false, w.FullReductionCount, 0, []int{1}, cfg.SummaryInputTokens, cfg.SummaryOutputTokens, "compaction.summary_input_tokens")
		add(modelcall.ProducerCompactionRetry, "compaction", false, 1, 0, nil, cfg.SummaryRetryInputTokens, cfg.SummaryOutputTokens, "compaction.summary_retry_input_tokens")
		add(modelcall.ProducerCompactionChunk, "compaction", false, w.FullReductionCount, 0, nil, cfg.ChunkTokenThreshold, cfg.ChunkTargetTokens, "compaction.chunk_token_threshold")
	}
	if w.LateEnrichmentCount > 0 {
		add(modelcall.ProducerCompactionEnrichment, "compaction", false, w.LateEnrichmentCount, 0, []int{1}, cfg.SummaryInputTokens, cfg.SummaryOutputTokens, "compaction.summary_input_tokens")
	}
	if w.WarmPredictionCount > 0 {
		add(modelcall.ProducerWarmSeed, "warm_seed", false, w.WarmPredictionCount, 1, nil, 0, 512, "route_residual_capacity")
	}
	add(modelcall.ProducerSessionTitle, "session_title", false, 1, 0, []int{1}, 0, 1024, "route_residual_capacity")
	if w.ConcurrentUtilityVariant {
		add(modelcall.ProducerCurate, "curate", false, 1, 0, []int{1}, 0, 1024, "route_residual_capacity")
	}
	if w.WorkerCount > 0 {
		add(modelcall.ProducerBriefingWorkerResult, "worker_result", false, w.WorkerCount, 0, nil, 0, 512, "route_residual_capacity")
	}
	return out
}
