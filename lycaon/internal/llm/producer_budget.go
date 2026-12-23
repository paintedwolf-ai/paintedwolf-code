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

// checkUtilityRequestBudget bounds every utility request by the selected
// route's residual capacity before send when the route window is known.
// Pack-bounded producers size their input from their own pack instead. A
// producer kind the registry does not declare is refused.
func (r *RegistrySummarizer) checkUtilityRequestBudget(ctx context.Context, p modelcall.Provider, model string, req modelcall.CompletionRequest) error {
	spec, ok := modelcall.LookupSessionProducer(req.Debug.ProducerKind)
	if !ok && req.Debug.ProducerKind != "" {
		return fmt.Errorf("utility request from unregistered session producer %q", req.Debug.ProducerKind)
	}
	if spec.PackBounded || r == nil || r.Registry == nil || p == nil {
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
	resolved := spec.ResolveBudget(modelcall.ProducerBudgetInput{
		RouteWindow:   window,
		OutputReserve: req.MaxTokens,
		Headroom:      summaryRequestHeadroom,
	})
	if estimated <= resolved.EffectiveInputCap {
		return nil
	}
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
