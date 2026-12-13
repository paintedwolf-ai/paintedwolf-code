package llm

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/tokenest"
)

// checkUtilityRequestBudget enforces the selected route's residual usable
// capacity before provider send for utility producers when the route window is
// known. Producers with declared config caps are already bounded by their
// caller; this gate prevents any unbounded utility request from exhausting the
// route window on the wire.
func (r *RegistrySummarizer) checkUtilityRequestBudget(ctx context.Context, p modelcall.Provider, model string, req modelcall.CompletionRequest) error {
	if r == nil || r.Registry == nil || p == nil {
		return nil
	}
	window := r.Registry.ContextLength(p.ID(), model)
	if window <= 0 {
		return nil
	}
	estimated := modelcall.EstimateRequestInput(req)
	if req.ResponseFormat != nil {
		encoded, err := json.Marshal(req.ResponseFormat)
		if err != nil {
			return fmt.Errorf("encode utility response format: %w", err)
		}
		estimated += tokenest.EstimateDefault(string(encoded))
	}
	outputReserve := max(0, req.MaxTokens)
	spec, ok := modelcall.LookupSessionProducer(req.Debug.ProducerKind)
	if ok && !spec.IsForeground {
		resolved := spec.ResolveBudget(modelcall.ProducerBudgetInput{
			RouteWindow:   window,
			OutputReserve: outputReserve,
			Headroom:      summaryRequestHeadroom,
		})
		if resolved.UsesResidualCap && estimated > resolved.EffectiveInputCap {
			source := "utility-request-budget"
			if compaction.SummaryFormatRequested(ctx) {
				source = "summary-request-estimate"
			}
			return &failure.ProviderContextTooSmallError{
				ProviderID:        p.ID(),
				Model:             model,
				PromptTokens:      estimated + resolved.Headroom,
				CompletionReserve: resolved.OutputReserve,
				MaxContext:        window,
				Source:            source,
			}
		}
	}
	return nil
}
