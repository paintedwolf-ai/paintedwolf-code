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

	svc := functionalService(nil, nil, nil)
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
	svc.BeginTurn("s-reuse", "t1")
	cand, ok := svc.Prepare(t.Context(), sourcenav.EvaluateInput{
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

			svc := functionalService(nil, nil, nil)
			svc.BeginTurn("s-exp", "t1")
			cand, ok := svc.Prepare(t.Context(), sourcenav.EvaluateInput{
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
			followUp, ok2 := svc.Prepare(t.Context(), sourcenav.EvaluateInput{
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

			svc := functionalService(nil, nil, nil)
			svc.BeginTurn("s-mismatch", "t1")
			cand, ok := svc.Prepare(t.Context(), sourcenav.EvaluateInput{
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

	svc := functionalService(nil, nil, nil)
	svc.BeginTurn("s-empty-units", "t1")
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

	cand, ok := svc.Prepare(t.Context(), sourcenav.EvaluateInput{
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

	svc := functionalService(nil, nil, nil)
	svc.BeginTurn("s-no-post-deadline", "t1")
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
	cand, ok := svc.Prepare(t.Context(), sourcenav.EvaluateInput{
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
	svc.BeginTurn("session", "turn")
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
