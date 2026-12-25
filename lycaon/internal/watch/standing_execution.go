package watch

import (
	"context"

	"github.com/lycaon/lycaon/pkg/api"
)

// Resolve a copy for this admission so a later project change still applies to an empty override.
func resolveStandingExecution(ctx context.Context, e *StandingEngine, sw StandingWatch, defaultModel string) (StandingWatch, error) {
	if sw.Target.Kind == api.StandingWatchTargetKindNewChat && sw.ModelID == "" {
		sw.ModelID = defaultModel
	}
	if resolve := e.callbacks().ResolveExecution; resolve != nil {
		model, err := resolve(ctx, sw)
		if err != nil {
			return StandingWatch{}, err
		}
		sw.ModelID = model
	}
	if !sw.AllowUnpriced {
		priced, err := checkModelPriced(ctx, e, sw.ProjectID, sw.ModelID)
		if err != nil {
			return StandingWatch{}, err
		}
		if !priced {
			return StandingWatch{}, &SpendUnenforceableError{ModelID: sw.ModelID}
		}
	}
	return sw, nil
}
