package workeroutcomes

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/jsonvalue"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

// coordinatorAudience marks a policy whose copy is written for the coordinator.
const coordinatorAudience = "coordinator"

// reportCheck is what the host says about a report it did not accept. Its copy
// holds none of the worker's text: the references it rejected are kept apart.
type reportCheck struct {
	code, message, nextStep string
	rejected                *workercompletion.RejectedReferences
	rejectedCount           int
}

// reportCheckFor reads a check's frozen feedback, or the catalog's copy for a
// code that came without one. hints may be nil.
func reportCheckFor(ctx context.Context, hints *guidance.HintConfig, code string, feedback *api.WorkerPolicyFeedback) reportCheck {
	check := reportCheck{code: code}
	var entry guidance.HintEntry
	if hints != nil {
		entry = hints.HintCodes[code]
	}
	toCoordinator := slices.Contains(entry.XAudience, coordinatorAudience)
	if feedback == nil {
		check.message = strings.TrimSpace(entry.Message)
		if toCoordinator {
			_, _, fix := guidance.RenderHintFields(ctx, code, entry, nil, nil)
			check.nextStep = strings.TrimSpace(fix)
		}
	} else {
		check.message = strings.TrimSpace(cmp.Or(feedback.Copy["message"], feedback.Copy["what"]))
		if toCoordinator {
			check.nextStep = strings.TrimSpace(feedback.Copy["fix"])
		}
		if sample, _ := feedback.Details["offenders_sample"].(string); strings.TrimSpace(sample) != "" {
			check.rejected = &workercompletion.RejectedReferences{
				Sample: strings.TrimSpace(sample), Omitted: jsonvalue.Int(feedback.Details["offenders_omitted"]),
			}
			check.rejectedCount = jsonvalue.Int(feedback.Details["offender_count"])
		}
	}
	check.message = strings.TrimRight(check.message, ".")
	return check
}

// notice renders the check for the coordinator. reported is whether the worker
// wrote a brief.
func (c reportCheck) notice(ctx context.Context, reported bool) (string, error) {
	reach := toolreach.FromContext(ctx)
	if !reach.Known() {
		reach = toolreach.Offered(nil)
	}
	omitted := 0
	if c.rejected != nil {
		omitted = c.rejected.Omitted
	}
	notice, err := guidance.RenderGuidanceWithReach(ctx, reach, guidance.UtilityWorkerReportCheckRef, map[string]any{
		"code": c.code, "message": c.message, "reported": reported, "next_step": c.nextStep,
		"rejected_count": c.rejectedCount, "rejected_omitted": omitted,
	})
	if err != nil {
		return "", fmt.Errorf("say what the report check found: %w", err)
	}
	return strings.TrimSpace(notice), nil
}
