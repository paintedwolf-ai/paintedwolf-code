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

	svc := sourcenav.NewService(nil, nil, nil)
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

type reachPublisherFunc func(context.Context, sourcenav.ReachPublishRequest) sourcenav.PublishedReach

func (f reachPublisherFunc) PublishReach(ctx context.Context, req sourcenav.ReachPublishRequest) sourcenav.PublishedReach {
	return f(ctx, req)
}

// What ends a staged list is a recorded event: its note is not delivered, its
// session closes or its project is invalidated. Each of them ends it once.
func TestStagedListEndsWithItsNoteSessionOrScope(t *testing.T) {
	for _, mode := range []string{"suppressed", "cleared_before_settlement", "cleared_while_waiting", "invalidated_before_settlement"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { checkStagedListEnd(t, mode) })
		})
	}
}

func checkStagedListEnd(t *testing.T, mode string) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	withdrawn := make(chan struct{})
	publisher := reachPublisherFunc(func(context.Context, sourcenav.ReachPublishRequest) sourcenav.PublishedReach {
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
	pending, _ := svc.Prepare(t.Context(), sourcenav.EvaluateInput{SessionID: "session", TurnID: "turn", Observation: guidance.SourceNavObservation{
		AreaReads: []guidance.SourceNavAreaRead{{RootID: "r", ViewID: "primary", Path: "pkg/source.go", Dir: "pkg", FirstLine: 1, LastLine: 3, Language: "go", DeclaredCallables: []string{"Target"}}},
	}})
	if !pending.HasNote() || pending.Note.Pointer == "" {
		t.Fatalf("no authorized staged pointer: %+v", pending.Note)
	}
	switch mode {
	case "cleared_before_settlement":
		svc.ClearSession("session")
	case "invalidated_before_settlement":
		captures.InvalidateScope("scope")
	}
	svc.Settle(pending, true, mode != "suppressed")
	if mode == "cleared_while_waiting" {
		testutil.AwaitClosed(t, "admitted wait", started)
		svc.ClearSession("session")
		testutil.AwaitClosed(t, "wait cancellation", canceled)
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

// A list whose next generation cannot be written would claim to be indexing for
// ever. It is withdrawn, whichever generation fails.
func TestListThatCannotAdvanceIsWithdrawn(t *testing.T) {
	for _, build := range []string{"progress", "manifest_changed"} {
		t.Run(build, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ready := navcapture.CaptureManifest{ScopeID: "scope", RootID: "r", ViewID: "primary", Enumerated: true, Files: []navcapture.PinnedFile{
					{RootID: "r", Path: "caller/use.go", OverlayBytes: []byte("package user\nfunc Use(){Target()}\n")},
				}}
				indexing := ready
				indexing.Enumerated, indexing.Files, indexing.IncompleteReason = false, nil, "indexing"
				indexing.AwaitFirst = func(context.Context) (navcapture.CaptureManifest, bool) { return ready, build == "progress" }
				withdrawn := 0
				publisher := reachPublisherFunc(func(context.Context, sourcenav.ReachPublishRequest) sourcenav.PublishedReach {
					return sourcenav.PublishedReach{Path: "@output/reach/pinned.txt",
						Advance:  func(context.Context, string) bool { return false },
						Withdraw: func() { withdrawn++ }}
				})
				svc := sourcenav.NewService(navcapture.NewCaptureIndex(nil, nil, 32, 1<<20), stubManifests{ok: true, manifest: indexing}, publisher)
				svc.BeginTurn("session", "turn")
				defer svc.ClearSession("session")
				pending, _ := svc.Prepare(t.Context(), sourcenav.EvaluateInput{SessionID: "session", TurnID: "turn", Observation: guidance.SourceNavObservation{
					AreaReads: []guidance.SourceNavAreaRead{{RootID: "r", ViewID: "primary", Path: "pkg/source.go", Dir: "pkg", FirstLine: 1, LastLine: 3, Language: "go", DeclaredCallables: []string{"Target"}}},
				}})
				svc.Settle(pending, true, pending.HasNote())
				time.Sleep(time.Minute)
				synctest.Wait()
				if withdrawn != 1 {
					t.Fatalf("a list that cannot be written was withdrawn %d times", withdrawn)
				}
			})
		})
	}
}
