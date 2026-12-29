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
	exhaustedIn := AmbientGroundingInput{
		LastAuditRepairExhausted: true,
		LastAuditCode:            "INVEST_HANDLE_NOT_OBSERVED",
	}
	cleanIn := AmbientGroundingInput{LastAuditTraced: true}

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

		// 3 non-consecutive exhausted turns separated by clean traced turns so total (3) crosses the limit, not streak (2).
		testutil.FailErr(t, "turn 1 exhausted", coord.checkCloseoutEscalation(t.Context(), sid, exhaustedIn))
		testutil.FailErr(t, "turn 2 clean", coord.checkCloseoutEscalation(t.Context(), sid, cleanIn))
		testutil.FailErr(t, "turn 3 exhausted", coord.checkCloseoutEscalation(t.Context(), sid, exhaustedIn))
		testutil.FailErr(t, "turn 4 clean", coord.checkCloseoutEscalation(t.Context(), sid, cleanIn))
		if coord.IsEscalated(sid) || len(notices) != 0 {
			t.Fatalf("should not escalate after 2 non-consecutive warnings: escalated=%v notices=%d", coord.IsEscalated(sid), len(notices))
		}

		err := coord.checkCloseoutEscalation(t.Context(), sid, exhaustedIn)
		if !errors.Is(err, guidance.ErrGroundingEscalated) || !coord.IsEscalated(sid) {
			t.Fatalf("expected escalation at 3 total non-consecutive warnings: err=%v escalated=%v", err, coord.IsEscalated(sid))
		}
		if len(notices) != 1 || notices[0].Code != policycode.CoordinatorGroundingEscalated {
			t.Fatalf("expected exactly 1 %s notice on crossing, got %+v", policycode.CoordinatorGroundingEscalated, notices)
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

		testutil.FailErr(t, "turn 1 exhausted", coord.checkCloseoutEscalation(t.Context(), sid, exhaustedIn))
		if coord.IsEscalated(sid) || len(notices) != 0 {
			t.Fatalf("should not escalate after 1 warning: escalated=%v notices=%d", coord.IsEscalated(sid), len(notices))
		}

		err := coord.checkCloseoutEscalation(t.Context(), sid, exhaustedIn)
		if !errors.Is(err, guidance.ErrGroundingEscalated) || !coord.IsEscalated(sid) {
			t.Fatalf("expected escalation at 2 consecutive warnings: err=%v escalated=%v", err, coord.IsEscalated(sid))
		}
		if len(notices) != 1 || notices[0].Code != policycode.CoordinatorGroundingEscalated {
			t.Fatalf("expected exactly 1 %s notice on crossing, got %+v", policycode.CoordinatorGroundingEscalated, notices)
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

		// Trip breaker at 2 consecutive exhausted turns.
		testutil.FailErr(t, "turn 1 exhausted", coord.checkCloseoutEscalation(t.Context(), sid, exhaustedIn))
		err1 := coord.checkCloseoutEscalation(t.Context(), sid, exhaustedIn)
		if !errors.Is(err1, guidance.ErrGroundingEscalated) || !coord.IsEscalated(sid) {
			t.Fatalf("turn 2: expected ErrGroundingEscalated, got err=%v escalated=%v", err1, coord.IsEscalated(sid))
		}
		if len(notices) != 1 || notices[0].Code != policycode.CoordinatorGroundingEscalated {
			t.Fatalf("expected exactly 1 %s notice on crossing, got %+v", policycode.CoordinatorGroundingEscalated, notices)
		}

		// Subsequent clean turn resets consecutive streak only, stays escalated, and emits no second notice.
		errClean := coord.checkCloseoutEscalation(t.Context(), sid, cleanIn)
		if !errors.Is(errClean, guidance.ErrGroundingEscalated) || !coord.IsEscalated(sid) {
			t.Fatalf("clean turn while escalated: expected ErrGroundingEscalated, got err=%v escalated=%v", errClean, coord.IsEscalated(sid))
		}
		if len(notices) != 1 {
			t.Fatalf("expected no second notice after clean turn while escalated, got %d notices", len(notices))
		}

		// Subsequent non-reset turn still returns ErrGroundingEscalated and emits no second notice.
		err2 := coord.AfterPrompt(t.Context(), sid, []string{"command"})
		if !errors.Is(err2, guidance.ErrGroundingEscalated) {
			t.Fatalf("subsequent turn: expected ErrGroundingEscalated, got %v", err2)
		}
		if len(notices) != 1 {
			t.Fatalf("expected no second notice on subsequent escalated turn, got %d notices", len(notices))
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
