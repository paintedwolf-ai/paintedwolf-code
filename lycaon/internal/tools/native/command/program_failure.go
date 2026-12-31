package command

import (
	"context"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func beginProgramAttempt(ctx context.Context, ft *CommandFailureTracker, tc tools.ToolContext, args map[string]any, cwd string) (*commandFailureAttempt, *programVerificationSource, error) {
	observeSource, reader := commandSourceReaders(ctx, tc, cwd)
	attempt, reject := ft.begin(tc.Identity.SessionID, commandFailureApproachKey(CanonicalToolArgs(tc, args)), CanonicalCommandKey(tc, args), observeSource)
	if reject != nil {
		return nil, nil, reject
	}
	if !tc.Execution.VerificationCheck {
		return attempt, nil, nil
	}
	verification := &programVerificationSource{
		identity:  reader(),
		startSnap: captureVerificationStart(ctx, tc),
		capture: func(ctx context.Context) commandSourceIdentity {
			return captureVerificationSource(ctx, tc)
		},
		captureStartGen: func(ctx context.Context) tools.VerificationStartSnapshot {
			return captureVerificationStart(ctx, tc)
		},
	}
	return attempt, verification, nil
}

// A native comparison can complete with a nonzero status. Only the
// producer knows when the status is an answer rather than a failure.
func completedComparison(result toolcontract.ProducerResult) bool {
	return result.Terminal == toolcontract.ProducerCompleted && result.PublicationEligible && result.PublicationBasis == toolcontract.NativeComparisonPublication
}

// recordProgramAttempt records completed non-refused outcomes before call cleanup cancels ctx.
func recordProgramAttempt(ft *CommandFailureTracker, attempt *commandFailureAttempt, ctx context.Context, outcome ProgramOutcome, comparison bool) {
	if ctx.Err() != nil || outcome.State != api.CommandProgramStateCompleted || outcome.Refusal != nil {
		return
	}
	ft.record(attempt, outcome.Status == 0 || comparison)
}
