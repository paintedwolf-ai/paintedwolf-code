package promptloop

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/closeouts"
)

// TestGB07InProcessPresentationRepairZeroFriction covers G04-10 as a state check:
// Presentation repair increments closeout retry_count without charging shared friction_units,
// whereas citation refusal charges shared friction_units.
func TestGB07InProcessPresentationRepairZeroFriction(t *testing.T) {
	t.Run("G04-10-inprocess-presentation-repair-zero-friction", func(t *testing.T) {
		budgetSvc := closeouts.New(nil)
		frictionCalls := 0
		tc := &turnCloseout{
			Deps: CloseoutDeps{
				CloseoutTrackingDeps: CloseoutTrackingDeps{
					RecordGroundingFriction: func(ctx context.Context, sid string) guidance.GroundingFriction {
						frictionCalls++
						return budgetSvc.RecordGroundingFriction(ctx, sid)
					},
				},
			},
		}
		sid := "gb07-g04-10"
		st := &promptLoopTurnState{}
		draft := guidance.CloseoutDraft{}

		// 1. Presentation refusal (markdown embed) -> retry_count increments, 0 friction.
		bEmbed := tc.closeoutRetryBudget(t.Context(), sid, st, policycode.PresentMarkdownEmbed.String(), draft)
		if bEmbed.kick != anchor.CoordinatorPresentationRepair || bEmbed.friction != nil || frictionCalls != 0 || st.closeoutRetry.attempt != 1 {
			t.Fatalf("embed presentation refusal: budget=%+v attempt=%d frictionCalls=%d",
				bEmbed, st.closeoutRetry.attempt, frictionCalls)
		}

		// 2. Presentation refusal (unobserved image) -> retry_count increments, still 0 friction.
		bImage := tc.closeoutRetryBudget(t.Context(), sid, st, policycode.PresentImageUnobserved.String(), draft)
		if bImage.kick != anchor.CoordinatorPresentationRepair || bImage.friction != nil || frictionCalls != 0 || st.closeoutRetry.attempt != 2 {
			t.Fatalf("image presentation refusal: budget=%+v attempt=%d frictionCalls=%d",
				bImage, st.closeoutRetry.attempt, frictionCalls)
		}

		// 3. Contrast: citation refusal DOES charge shared friction_units.
		bCite := tc.closeoutRetryBudget(t.Context(), sid, st, policycode.SynthHandleNotInLegs.String(), draft)
		if bCite.kick != anchor.CoordinatorCitationGrounding || bCite.friction == nil || frictionCalls != 1 || st.closeoutRetry.attempt != 3 {
			t.Fatalf("citation refusal: budget=%+v attempt=%d frictionCalls=%d",
				bCite, st.closeoutRetry.attempt, frictionCalls)
		}
	})
}
