package sourcenav_test

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPrepareReusesAuthorizedParseAcrossInterveningSettlementDelay(t *testing.T) {
	t.Parallel()

	svc := sourcenav.NewService(nil, nil, nil)
	src := []byte("package sample\n\nfunc Target() int {\n\treturn 42\n}\n")
	parsed := &guidance.SourceNavParsedUnits{
		RootID:   "r1",
		ViewID:   "primary",
		Path:     "sample.go",
		Revision: "rev-1",
		Units: []guidance.SourceNavStructuralUnit{
			{Kind: "function", Name: "Target", NameLine: 3, FirstLine: 3, LastLine: 5, Named: true},
		},
	}

	// Capture completed within 10ms of optional work, then intervening ordinary
	// tool/settlement time elapsed past CaptureDeadline. Because CaptureWorkElapsed
	// is still under the 25ms foreground budget and the authorized parse succeeded,
	// Prepare must reuse ParsedUnits and still deliver SOURCE_READ_CONTEXT.
	cand, ok := svc.Prepare(functionalContext(t), sourcenav.EvaluateInput{
		SessionID: "s-reuse",
		TurnID:    "t1",
		CallerID:  "coordinator",
		Observation: guidance.SourceNavObservation{
			InvocationID:       "inv-1",
			TurnID:             "t1",
			CallerID:           "coordinator",
			CaptureDeadline:    time.Now().Add(-50 * time.Millisecond),
			CaptureWorkElapsed: 10 * time.Millisecond,
			Reads: []guidance.SourceNavReadWindow{{
				RootID:      "r1",
				ViewID:      "primary",
				Path:        "sample.go",
				Revision:    "rev-1",
				FirstLine:   3,
				LastLine:    4,
				SourceBytes: src,
				ParsedUnits: parsed,
			}},
		},
	})
	if !ok || !cand.HasNote() {
		t.Fatalf("expected reused parse note, got ok=%v cand=%+v", ok, cand)
	}
	if cand.Note.Policy != sourcenav.PolicyReadContext {
		t.Fatalf("policy = %q, want %q", cand.Note.Policy, sourcenav.PolicyReadContext)
	}
	if !strings.Contains(cand.Note.Summary, "Target") {
		t.Fatalf("summary %q missing Target", cand.Note.Summary)
	}
	svc.Settle(cand, true, true)
}

func TestPrepareExhaustedBudgetAndExpiredDeadlineDoNotRetryAndPreserveSettlement(t *testing.T) {
	t.Parallel()

	src := []byte("package sample\n\nfunc Alpha() int {\n\tx := 1\n\treturn x\n}\n")

	cases := []struct {
		name string
		obs  guidance.SourceNavObservation
	}{
		{
			name: "exhausted optional work",
			obs: guidance.SourceNavObservation{
				InvocationID:       "inv-exhausted",
				CaptureWorkElapsed: sourcenav.DefaultForegroundBudget,
				Reads: []guidance.SourceNavReadWindow{{
					RootID: "r1", ViewID: "primary", Path: "sample.go", Revision: "rev-1",
					FirstLine: 3, LastLine: 4, SourceBytes: src,
				}},
			},
		},
		{
			name: "expired capture deadline",
			obs: guidance.SourceNavObservation{
				InvocationID:    "inv-expired",
				CaptureDeadline: time.Now().Add(-5 * time.Millisecond),
				Reads: []guidance.SourceNavReadWindow{{
					RootID: "r1", ViewID: "primary", Path: "sample.go", Revision: "rev-1",
					FirstLine: 3, LastLine: 4, SourceBytes: src,
				}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			svc := sourcenav.NewService(nil, nil, nil)
			cand, ok := svc.Prepare(functionalContext(t), sourcenav.EvaluateInput{
				SessionID:   "s-exp",
				TurnID:      "t1",
				CallerID:    "coordinator",
				Observation: tc.obs,
			})
			if !ok {
				t.Fatalf("expected ok=true to preserve delivered line settlement")
			}
			if cand.HasNote() {
				t.Fatalf("expected no note when budget exhausted/expired, got %+v", cand.Note)
			}
			svc.Settle(cand, true, false)

			// Reading the remaining line of Alpha in the same turn must see lines 3-4
			// as already delivered, so the union now covers 3-6 and suppresses the note.
			followUp, ok2 := svc.Prepare(functionalContext(t), sourcenav.EvaluateInput{
				SessionID: "s-exp",
				TurnID:    "t1",
				CallerID:  "coordinator",
				Observation: guidance.SourceNavObservation{
					InvocationID: "inv-follow",
					Reads: []guidance.SourceNavReadWindow{{
						RootID: "r1", ViewID: "primary", Path: "sample.go", Revision: "rev-1",
						FirstLine: 5, LastLine: 6, SourceBytes: src,
					}},
				},
			})
			if ok2 && followUp.HasNote() {
				t.Fatalf("expected follow-up note suppressed by settled prior lines, got %+v", followUp.Note)
			}
		})
	}
}

func TestPrepareRejectsStaleOrMismatchedParsedUnits(t *testing.T) {
	t.Parallel()

	src := []byte("package sample\n\nfunc RealSymbol() int {\n\tx := 1\n\ty := 2\n\treturn x + y\n}\n")
	bogus := []guidance.SourceNavStructuralUnit{
		{Kind: "function", Name: "MismatchedSentinel", NameLine: 3, FirstLine: 3, LastLine: 7, Named: true},
	}

	cases := []struct {
		name   string
		parsed *guidance.SourceNavParsedUnits
	}{
		{
			name:   "mismatched root",
			parsed: &guidance.SourceNavParsedUnits{RootID: "r-other", ViewID: "primary", Path: "sample.go", Revision: "rev-1", Units: bogus},
		},
		{
			name:   "mismatched view",
			parsed: &guidance.SourceNavParsedUnits{RootID: "r1", ViewID: "overlay-2", Path: "sample.go", Revision: "rev-1", Units: bogus},
		},
		{
			name:   "mismatched path",
			parsed: &guidance.SourceNavParsedUnits{RootID: "r1", ViewID: "primary", Path: "other.go", Revision: "rev-1", Units: bogus},
		},
		{
			name:   "stale revision",
			parsed: &guidance.SourceNavParsedUnits{RootID: "r1", ViewID: "primary", Path: "sample.go", Revision: "rev-stale", Units: bogus},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			svc := sourcenav.NewService(nil, nil, nil)
			cand, ok := svc.Prepare(functionalContext(t), sourcenav.EvaluateInput{
				SessionID: "s-mismatch",
				TurnID:    "t1",
				CallerID:  "coordinator",
				Observation: guidance.SourceNavObservation{
					InvocationID: "inv-mismatch",
					Reads: []guidance.SourceNavReadWindow{{
						RootID:      "r1",
						ViewID:      "primary",
						Path:        "sample.go",
						Revision:    "rev-1",
						FirstLine:   3,
						LastLine:    4,
						SourceBytes: src,
						ParsedUnits: tc.parsed,
					}},
				},
			})
			if ok && cand.HasNote() && strings.Contains(cand.Note.Summary, "MismatchedSentinel") {
				t.Fatalf("mismatched ParsedUnits (%s) was reused: %q", tc.name, cand.Note.Summary)
			}
		})
	}
}

func TestPrepareReusesNoUnitParsedResultWithoutReparsing(t *testing.T) {
	t.Parallel()

	svc := sourcenav.NewService(nil, nil, nil)
	// SourceBytes contains a function that would emit a note if reparsed, but
	// matching ParsedUnits explicitly records a completed parse with zero units.
	src := []byte("package sample\n\nfunc WouldEmitIfReparsed() int {\n\tx := 1\n\ty := 2\n\treturn x + y\n}\n")
	emptyParsed := &guidance.SourceNavParsedUnits{
		RootID:   "r1",
		ViewID:   "primary",
		Path:     "sample.go",
		Revision: "rev-empty",
		Units:    nil,
	}

	cand, ok := svc.Prepare(functionalContext(t), sourcenav.EvaluateInput{
		SessionID: "s-empty-units",
		TurnID:    "t1",
		CallerID:  "coordinator",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-empty-units",
			Reads: []guidance.SourceNavReadWindow{{
				RootID:      "r1",
				ViewID:      "primary",
				Path:        "sample.go",
				Revision:    "rev-empty",
				FirstLine:   3,
				LastLine:    4,
				SourceBytes: src,
				ParsedUnits: emptyParsed,
			}},
		},
	})
	if !ok {
		t.Fatalf("expected ok=true for delivered line settlement")
	}
	if cand.HasNote() {
		t.Fatalf("expected no note when matching empty ParsedUnits is reused, got %+v", cand.Note)
	}
}

func TestPrepareRejectsPostDeadlineEvaluationEvenWithParsedUnits(t *testing.T) {
	t.Parallel()

	svc := sourcenav.NewService(nil, nil, nil)
	src := []byte("package sample\n\nfunc Target() int {\n\tx := 1\n\ty := 2\n\treturn x + y\n}\n")
	parsed := &guidance.SourceNavParsedUnits{
		RootID:   "r1",
		ViewID:   "primary",
		Path:     "sample.go",
		Revision: "rev-1",
		Units: []guidance.SourceNavStructuralUnit{
			{Kind: "function", Name: "Target", NameLine: 3, FirstLine: 3, LastLine: 7, Named: true},
		},
	}

	// Once optional budget is exhausted, Prepare must never perform post-deadline
	// evaluation even when valid cached ParsedUnits exist; it preserves only
	// delivered-line settlement.
	cand, ok := svc.Prepare(functionalContext(t), sourcenav.EvaluateInput{
		SessionID: "s-no-post-deadline",
		TurnID:    "t1",
		CallerID:  "coordinator",
		Observation: guidance.SourceNavObservation{
			InvocationID:       "inv-exhausted-parsed",
			CaptureWorkElapsed: sourcenav.DefaultForegroundBudget,
			Reads: []guidance.SourceNavReadWindow{{
				RootID:      "r1",
				ViewID:      "primary",
				Path:        "sample.go",
				Revision:    "rev-1",
				FirstLine:   3,
				LastLine:    4,
				SourceBytes: src,
				ParsedUnits: parsed,
			}},
		},
	})
	if !ok {
		t.Fatalf("expected ok=true to preserve delivered-line settlement")
	}
	if cand.HasNote() {
		t.Fatalf("expected no post-deadline note when budget exhausted, got %+v", cand.Note)
	}
	svc.Settle(cand, true, false)
}

type reachPublisherFunc func(context.Context, sourcenav.ReachPublishRequest) sourcenav.PublishedReach

func (f reachPublisherFunc) PublishReach(ctx context.Context, req sourcenav.ReachPublishRequest) sourcenav.PublishedReach {
	return f(ctx, req)
}

func TestReachSettlementLifetimeAndDeadline(t *testing.T) {
	for _, mode := range []string{"deadline", "suppressed", "cleared_before_settlement", "cleared_while_waiting", "invalidated_before_settlement"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { checkSettlementLifetime(t, mode) })
		})
	}
}

func checkSettlementLifetime(t *testing.T, mode string) {
	entered := make(chan struct{})
	started := make(chan struct{})
	canceled := make(chan struct{})
	withdrawn := make(chan struct{})
	release := make(chan struct{})
	publisher := reachPublisherFunc(func(ctx context.Context, _ sourcenav.ReachPublishRequest) sourcenav.PublishedReach {
		close(entered)
		if mode == "deadline" {
			<-ctx.Done()
			<-release
		}
		return sourcenav.PublishedReach{Path: "@output/reach/pinned.txt",
			Advance:  func(context.Context, string) bool { t.Error("unsettled or revoked generation advanced"); return false },
			Withdraw: func() { close(withdrawn) }}
	})
	provider := stubManifests{ok: true, manifest: navcapture.CaptureManifest{ScopeID: "scope", RootID: "r", ViewID: "primary", IncompleteReason: "indexing",
		AwaitFirst: func(ctx context.Context) (navcapture.CaptureManifest, bool) {
			close(started)
			<-ctx.Done()
			close(canceled)
			return navcapture.CaptureManifest{}, false
		}}}
	captures := navcapture.NewCaptureIndex(nil, nil, 32, 1<<20)
	svc := sourcenav.NewService(captures, provider, publisher)
	defer svc.ClearSession("session")
	input := sourcenav.EvaluateInput{SessionID: "session", TurnID: "turn", ForegroundBudget: time.Second, Observation: guidance.SourceNavObservation{
		AreaReads: []guidance.SourceNavAreaRead{{RootID: "r", ViewID: "primary", Path: "pkg/source.go", Dir: "pkg", FirstLine: 1, LastLine: 3, Language: "go", DeclaredCallables: []string{"Target"}}},
	}}
	ready := make(chan struct{})
	var pending sourcenav.PendingNote
	go func() { pending, _ = svc.Prepare(t.Context(), input); close(ready) }()
	testutil.AwaitClosed(t, "publisher", entered)
	testutil.AwaitClosed(t, "bounded foreground return", ready)
	close(release)
	if mode == "deadline" {
		if pending.HasNote() {
			t.Fatalf("expired publisher delivered: %+v", pending.Note)
		}
	} else {
		if !pending.HasNote() || pending.Note.Pointer == "" {
			t.Fatalf("no authorized staged pointer: %+v", pending.Note)
		}
		if mode == "cleared_before_settlement" {
			svc.ClearSession("session")
		}
		if mode == "invalidated_before_settlement" {
			captures.InvalidateScope("scope")
		}
		svc.Settle(pending, true, mode != "suppressed")
		if mode == "cleared_while_waiting" {
			testutil.AwaitClosed(t, "admitted wait", started)
			svc.ClearSession("session")
			testutil.AwaitClosed(t, "wait cancellation", canceled)
		}
	}
	testutil.AwaitClosed(t, "withdrawal", withdrawn)
	if mode != "cleared_while_waiting" {
		select {
		case <-started:
			t.Fatal("unadmitted background work")
		default:
		}
	}
}

// The same invocation budget governs parser, area scan and post-invoke work.
// Drive real deadlines under virtual time, independent of machine speed.
func TestForegroundAdmissionAcrossStages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const total = sourcenav.DefaultForegroundBudget
		const tick = total / 5
		now := time.Now()
		// A deadline can elapse before its cancellation callback runs.
		// Even then no capture, child timer, or evidence may be admitted.
		parentBeforeCallback, clear := context.WithTimeout(t.Context(), tick)
		defer clear()
		late := sourcenav.WithForegroundClock(parentBeforeCallback, func() time.Time { return now.Add(tick) }, func(context.Context, time.Time) (context.Context, context.CancelFunc) {
			t.Fatal("started navigation after parent deadline")
			return nil, nil
		})
		unstarted := guidance.SourceNavObservation{}
		if _, drop, ok := (sourcenav.ForegroundBudget{}).Begin(late, &unstarted); ok {
			drop()
			t.Fatal("admitted expired parent")
		}
		if !unstarted.CaptureDeadline.IsZero() || late.Err() != nil {
			t.Fatal("unexpected timer or parent cancellation")
		}
		for _, c := range []context.Context{sourcenav.WithForegroundClock(late, nil, context.WithDeadline), sourcenav.WithForegroundClock(late, time.Now, nil)} {
			if sourcenav.ForegroundActive(c) {
				t.Fatal("partial clock replaced parent deadline authority")
			}
		}
		parent, stop := context.WithTimeout(t.Context(), tick)
		defer stop()
		// A child's configured limit cannot extend a parent's deadline.
		nav := guidance.SourceNavObservation{}
		ctx, cancel, ok := (sourcenav.ForegroundBudget{Total: total * 2}).Begin(parent, &nav)
		if !ok {
			t.Fatal("initial read refused")
		}
		defer cancel()
		if end, limited := ctx.Deadline(); !limited || !end.Equal(now.Add(tick)) || !nav.CaptureDeadline.Equal(now.Add(total)) {
			t.Fatalf("parent deadline %v, capture %v", end, nav.CaptureDeadline)
		}
		<-ctx.Done()
		if ctx.Err() != context.DeadlineExceeded || sourcenav.ForegroundActive(ctx) {
			t.Fatal("expired parse still active")
		}
		budget := sourcenav.ForegroundBudget{Total: 4 * tick, Reserve: tick, Limit: tick}
		nav.CaptureWorkElapsed = sourcenav.ForegroundElapsed(ctx)
		area, release, ok := budget.Begin(t.Context(), &nav)
		if !ok {
			t.Fatal("area scan refused")
		}
		defer release()
		if end, limited := area.Deadline(); !limited || !end.Equal(time.Now().Add(tick)) {
			t.Fatalf("area deadline %v", end)
		}
		<-area.Done()
		nav.CaptureWorkElapsed += sourcenav.ForegroundElapsed(area)
		time.Sleep(total)
		budget.Limit = 0
		evaluation, finish, ok := budget.Begin(t.Context(), &nav)
		if !ok {
			t.Fatal("idle settlement consumed active work")
		}
		finish()
		if end, limited := evaluation.Deadline(); !limited || !end.Equal(time.Now().Add(tick)) || evaluation.Err() != context.Canceled || !nav.CaptureDeadline.Equal(now.Add(total)) {
			t.Fatalf("lost cancellation, reserve or initial pin: %v %v %+v", end, evaluation.Err(), nav)
		}
		for _, charged := range []time.Duration{-tick, 0, 3 * tick, 4 * tick, total} {
			nav.CaptureWorkElapsed = charged
			if _, drop, admitted := budget.Begin(t.Context(), &nav); admitted {
				drop()
				t.Fatalf("admitted expired or invalid charge %v", charged)
			}
		}
	})
}

func TestForegroundAdmissionChargesDeadlineSetup(t *testing.T) {
	if elapsed := sourcenav.ForegroundElapsed(t.Context()); elapsed != 0 {
		t.Fatalf("unbound context charged %v", elapsed)
	}
	const setup = 3 * time.Millisecond
	now := time.Now()
	ctx := sourcenav.WithForegroundClock(t.Context(), func() time.Time { return now }, func(ctx context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
		if !deadline.Equal(now.Add(setup)) {
			t.Fatalf("deadline %v not pinned before setup", deadline)
		}
		now = now.Add(setup)
		return context.WithCancel(ctx)
	})
	nav := guidance.SourceNavObservation{}
	budget := sourcenav.ForegroundBudget{Total: setup}
	stage, release, ok := budget.Begin(ctx, &nav)
	if !ok {
		t.Fatal("first stage refused")
	}
	nav.CaptureWorkElapsed = sourcenav.ForegroundElapsed(stage)
	release()
	if nav.CaptureWorkElapsed != setup || stage.Err() != context.Canceled {
		t.Fatalf("charged %v, stage error %v", nav.CaptureWorkElapsed, stage.Err())
	}
	if _, cancel, admitted := budget.Begin(ctx, &nav); admitted {
		cancel()
		t.Fatal("deadline setup was charged twice as available time")
	}
}
