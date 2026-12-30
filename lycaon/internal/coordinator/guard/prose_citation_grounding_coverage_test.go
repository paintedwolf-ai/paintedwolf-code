package guard_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every catalog surface that delivers a report must reject an invalid citation
// when evaluated through EvaluateCoordinatorCloseoutGrounding.
func TestProseFinishSurfacesAreAlwaysGrounded(t *testing.T) {
	t.Parallel()

	catalog, err := surfacecatalog.Load()
	testutil.FailErr(t, "load surface catalog", err)

	sess := &api.Session{ID: "sess-grounding-coverage", Posture: api.SessionPostureBuild}
	draft := guidance.ParseCloseoutDraft("Claim [read#999:1].", guidance.DraftParseOptions(evidence.CitationRoots{}, evidence.InitLedger()))

	checked := 0
	for _, surfaceID := range catalog.SurfaceIDs() {
		if !surface.SurfaceDeliversReport(surfaceID) {
			continue
		}
		checked++
		t.Run(surfaceID, func(t *testing.T) {
			verdict, err := guard.EvaluateCoordinatorCloseoutGrounding(t.Context(), nil, sess, nil, surfaceID, draft, evidence.CitationRoots{})
			testutil.FailErr(t, "EvaluateCoordinatorCloseoutGrounding", err)
			if verdict.Code == "" || len(verdict.UnobservedHandles) == 0 {
				t.Fatalf("surface %q accepted invalid citation without refusal: %+v", surfaceID, verdict)
			}
			if verdict.Grounding != nil && verdict.Grounding.Traced {
				t.Fatalf("surface %q marked invalid citation as traced: %+v", surfaceID, verdict.Grounding)
			}
		})
	}
	if checked == 0 {
		t.Fatal("no catalog surface delivers a report — the coverage property is checking nothing")
	}

	// Tool-based completion is outside the report-delivering predicate.
	if surface.SurfaceDeliversReport(surface.SurfaceImplementOverlayPromote) {
		t.Fatal("overlay-promote closes via a tool, not a report — it must not be a citation-grounding surface")
	}
}
