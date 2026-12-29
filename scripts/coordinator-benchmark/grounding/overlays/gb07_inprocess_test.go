package coordgrounding

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/grounding"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/limits"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/closeouts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestGB07InProcessCircuitBreakerAndFriction covers the 5 coordgrounding/closeouts
// GB07 in-process state checks (no assistant prose boundary is exercised here):
// - G04-06-inprocess-block-mode-3-total-escalates
// - G04-07-inprocess-block-mode-2-consecutive-escalates
// - G04-08-inprocess-block-mode-stays-tripped
// - G04-09-inprocess-ambient-escalation-code
// - G04-11-inprocess-shared-friction-budget-exhaustion
func TestGB07InProcessCircuitBreakerAndFriction(t *testing.T) {
	t.Run("G04-06-inprocess-block-mode-3-total-escalates", func(t *testing.T) {
		cfg := grounding.DefaultGroundingConfig()
		cfg.CircuitBreaker.EscalateMode = "block"
		cfg.CircuitBreaker.MaxUngroundedWarnings = 3
		cfg.CircuitBreaker.MaxConsecutiveUngrounded = 2

		stateStore := grounding.NewStateStore()
		coord := NewAmbientGroundingCoordinator(nil, nil, cfg, stateStore, nil)
		coord.Pipeline = groundingTestPipeline(t)

		sid := "gb07-g04-06"
		var notices []*oar.Decision
		coord.Pipeline.SetAdvisorySink(func(_ context.Context, _ string, _ string, d *oar.Decision) error {
			notices = append(notices, d)
			return nil
		})

		// 3 non-consecutive ungrounded warnings separated by streak resets.
		st := stateStore.Get(sid)
		grounding.ApplyUngroundedWarning(&st, 3, 2, true)
		grounding.ResetUngroundedStreak(&st)
		grounding.ApplyUngroundedWarning(&st, 3, 2, true)
		grounding.ResetUngroundedStreak(&st)
		stateStore.Set(sid, st)
		if coord.IsEscalated(sid) {
			t.Fatalf("should not escalate after 2 non-consecutive warnings")
		}

		grounding.ApplyUngroundedWarning(&st, 3, 2, true)
		stateStore.Set(sid, st)
		if !coord.IsEscalated(sid) {
			t.Fatalf("expected escalation at 3 total non-consecutive warnings")
		}

		err := coord.AfterPrompt(t.Context(), sid, nil)
		var code policycode.Code
		if len(notices) > 0 {
			code = notices[len(notices)-1].Code
		}
		if !errors.Is(err, guidance.ErrGroundingEscalated) || code != policycode.CoordinatorGroundingEscalated {
			t.Fatalf("err=%v code=%q want ErrGroundingEscalated + %s",
				err, code, policycode.CoordinatorGroundingEscalated)
		}
	})

	t.Run("G04-07-inprocess-block-mode-2-consecutive-escalates", func(t *testing.T) {
		cfg := grounding.DefaultGroundingConfig()
		cfg.CircuitBreaker.EscalateMode = "block"
		cfg.CircuitBreaker.MaxUngroundedWarnings = 3
		cfg.CircuitBreaker.MaxConsecutiveUngrounded = 2

		stateStore := grounding.NewStateStore()
		coord := NewAmbientGroundingCoordinator(nil, nil, cfg, stateStore, nil)
		coord.Pipeline = groundingTestPipeline(t)

		sid := "gb07-g04-07"
		var notices []*oar.Decision
		coord.Pipeline.SetAdvisorySink(func(_ context.Context, _ string, _ string, d *oar.Decision) error {
			notices = append(notices, d)
			return nil
		})

		st := stateStore.Get(sid)
		grounding.ApplyUngroundedWarning(&st, 3, 2, true)
		stateStore.Set(sid, st)
		if coord.IsEscalated(sid) {
			t.Fatalf("should not escalate after 1 warning")
		}

		grounding.ApplyUngroundedWarning(&st, 3, 2, true)
		stateStore.Set(sid, st)
		if !coord.IsEscalated(sid) {
			t.Fatalf("expected escalation at 2 consecutive warnings")
		}

		err := coord.AfterPrompt(t.Context(), sid, nil)
		var code policycode.Code
		if len(notices) > 0 {
			code = notices[len(notices)-1].Code
		}
		if !errors.Is(err, guidance.ErrGroundingEscalated) || code != policycode.CoordinatorGroundingEscalated {
			t.Fatalf("err=%v code=%q want ErrGroundingEscalated + %s",
				err, code, policycode.CoordinatorGroundingEscalated)
		}
	})

	t.Run("G04-08-inprocess-block-mode-stays-tripped", func(t *testing.T) {
		cfg := grounding.DefaultGroundingConfig()
		cfg.CircuitBreaker.EscalateMode = "block"
		cfg.CircuitBreaker.MaxUngroundedWarnings = 3
		cfg.CircuitBreaker.MaxConsecutiveUngrounded = 2

		stateStore := grounding.NewStateStore()
		coord := NewAmbientGroundingCoordinator(nil, nil, cfg, stateStore, nil)
		coord.Pipeline = groundingTestPipeline(t)

		sid := "gb07-g04-08"
		var notices []*oar.Decision
		coord.Pipeline.SetAdvisorySink(func(_ context.Context, _ string, _ string, d *oar.Decision) error {
			notices = append(notices, d)
			return nil
		})

		// Trip breaker at 2 consecutive warnings.
		st := stateStore.Get(sid)
		grounding.ApplyUngroundedWarning(&st, 3, 2, true)
		grounding.ApplyUngroundedWarning(&st, 3, 2, true)
		// Subsequent clean turn resets consecutive streak only, NOT Escalated.
		grounding.ResetUngroundedStreak(&st)
		stateStore.Set(sid, st)

		if !coord.IsEscalated(sid) {
			t.Fatalf("tripped breaker must stay tripped after ResetUngroundedStreak")
		}

		if err := coord.AfterPrompt(t.Context(), sid, nil); !errors.Is(err, guidance.ErrGroundingEscalated) {
			t.Fatalf("turn 1: expected ErrGroundingEscalated, got %v", err)
		}
		err2 := coord.AfterPrompt(t.Context(), sid, []string{"command"})
		var code2 policycode.Code
		if len(notices) > 0 {
			code2 = notices[len(notices)-1].Code
		}
		if !errors.Is(err2, guidance.ErrGroundingEscalated) || code2 != policycode.CoordinatorGroundingEscalated {
			t.Fatalf("turn 2: err=%v code=%q want ErrGroundingEscalated + %s",
				err2, code2, policycode.CoordinatorGroundingEscalated)
		}

		if err := coord.AfterPrompt(t.Context(), sid, []string{"instruct_worker"}); err != nil {
			t.Fatalf("explicit reset failed: %v", err)
		}
		if coord.IsEscalated(sid) {
			t.Fatalf("explicit reset must clear escalated state")
		}
	})

	t.Run("G04-09-inprocess-ambient-escalation-code", func(t *testing.T) {
		cfg := grounding.DefaultGroundingConfig()
		cfg.CircuitBreaker.MaxUngroundedWarnings = 3
		cfg.CircuitBreaker.MaxConsecutiveUngrounded = 2

		const projID = "84a676a3-ccd2-5967-97ed-fd384c0b9003"
		hub := events.NewMemoryHub()
		pub := &events.Publisher{
			Hub: hub,
			SessionProject: func(_ context.Context, sessionID string) (string, bool) {
				return projID, sessionID != ""
			},
		}
		ch, unsub, err := hub.Subscribe(t.Context(), events.Subscription{
			Project: projID,
			Viewer:  testutil.HostOwner(),
		})
		testutil.FailErr(t, "hub.Subscribe", err)
		defer unsub()

		coord := NewAmbientGroundingCoordinator(nil, nil, cfg, nil, nil)
		coord.Pipeline = groundingTestPipeline(t)
		coord.Events = pub
		coord.Pipeline.SetAdvisorySink(func(_ context.Context, _ string, _ string, _ *oar.Decision) error {
			return nil
		})

		sid := "gb07-g04-09"
		in := AmbientGroundingInput{
			SessionID: sid,
			ProjectID: projID,
			Jobs:      []api.WorkerTask{{ID: "job-1", Status: api.WorkerStatusComplete}},
		}
		verdict := grounding.GroundingVerdict{
			OK:   false,
			Code: policycode.AmbientUngroundedCompletion.String(),
		}
		if err := coord.applyOARAmbientGrounding(t.Context(), sid, ambientStateKey(sid), in, verdict); err != nil {
			t.Fatalf("ambient 1: %v", err)
		}
		if err := coord.applyOARAmbientGrounding(t.Context(), sid, ambientStateKey(sid), in, verdict); err != nil {
			t.Fatalf("ambient 2: %v", err)
		}

		if !grounding.Flagged(coord.State.Get(ambientStateKey(sid)), cfg) {
			t.Fatalf("expected ambient state to be flagged after 2 consecutive warnings")
		}

		emittedCode := ""
		for len(ch) > 0 {
			env := <-ch
			if env.Topic == api.EventTopicGrounding {
				var payload api.GroundingEvent
				if json.Unmarshal(env.Data, &payload) == nil && payload.Code != "" {
					emittedCode = payload.Code
				}
			}
		}
		if emittedCode != policycode.AmbientGroundingEscalated.String() {
			t.Fatalf("emitted grounding code = %q, want %q", emittedCode, policycode.AmbientGroundingEscalated)
		}

		gc := oar.NewGuardContext()
		grounding.ObserveVerdict(gc, grounding.GroundingVerdict{
			OK:   false,
			Code: policycode.AmbientGroundingEscalated.String(),
		})
		if !gc.Grounding.GroundingEscalated || gc.Grounding.ClaimsCompletion {
			t.Fatalf("ObserveVerdict(AMBIENT_GROUNDING_ESCALATED): escalated=%v claims=%v",
				gc.Grounding.GroundingEscalated, gc.Grounding.ClaimsCompletion)
		}
	})

	t.Run("G04-11-inprocess-shared-friction-budget-exhaustion", func(t *testing.T) {
		svc := closeouts.New(nil)
		ctx := t.Context()
		sid := "gb07-g04-11"
		capLimit := min(limits.DefaultGroundingRejectsPerTurn, limits.DefaultGroundingRejectsPerCycle)

		exhaustedAtCap := false
		for i := 1; i <= capLimit; i++ {
			fr := svc.RecordGroundingFriction(ctx, sid)
			wantRem := capLimit - i
			if fr.Remaining != wantRem {
				t.Fatalf("step %d: remaining=%d want=%d", i, fr.Remaining, wantRem)
			}
			if i < capLimit && fr.Exhausted() {
				t.Fatalf("step %d/%d exhausted early: %+v", i, capLimit, fr)
			}
			if i == capLimit {
				exhaustedAtCap = fr.Exhausted()
			}
		}
		if !exhaustedAtCap {
			t.Fatalf("expected budget exhausted at cap=%d", capLimit)
		}

		svc.BeginWorkflowPhase(ctx, sid)
		svc.BeginIntent(ctx, sid)
		afterReset := svc.RecordGroundingFriction(ctx, sid)
		if afterReset.Exhausted() || afterReset.Remaining != capLimit-1 {
			t.Fatalf("expected fresh budget after phase/intent reset, got %+v", afterReset)
		}
	})
}
