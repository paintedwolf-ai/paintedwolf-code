package turnguards

import (
	"context"
	"math/rand/v2"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/closeouts"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/pkg/api"
)

type countingState struct {
	state    surface.ImplementSessionState
	progress Progress
	readings int
}

func (c *countingState) WorkflowForSession(context.Context, *api.Session) surface.ImplementSessionState {
	c.readings++
	return c.state
}

func (c *countingState) ForSessionWithReading(ctx context.Context, sess *api.Session) workeroutcomes.SessionReading {
	c.readings++
	sr := workeroutcomes.SessionReading{
		State:  c.state,
		Parent: readingFromImplementState(c.state),
	}
	if c.progress != nil && sess != nil {
		sr.Progress, sr.ProgressErr = c.progress.Snapshot(ctx, sess.ID)
	}
	return sr
}

// TestGuardEntryTakesExactlyOneStateReading verifies I8: BeforeFinish and
// AssertCompletion each take exactly one state reading per call across
// generated coordinator states.
func TestGuardEntryTakesExactlyOneStateReading(t *testing.T) {
	testutil.FailErr(t, "install anchors", anchorcatalog.InstallBundled())
	loader, err := oar.NewLoader(filepath.Join("..", "..", "..", "..", "schemas"))
	testutil.FailErr(t, "oar.NewLoader", err)
	rs, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "oar.LoadEffectivePolicy", err)
	pipeline := oar.NewGuardPipeline(rs, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorCoordinatorCloseoutCheck)

	policy := policyfacts.New(stubProfiles{})
	policy.SetSources(nil, nil, nil, stubFeedback{}, nil)
	policy.SetPipeline(pipeline)

	surfaces := []string{
		"implement_routing",
		"implement_investigate",
		surface.SurfaceImplementDispatch,
		surface.SurfaceImplementPark,
		"implement_synthesis",
		"review_adjudicate",
	}
	rng := rand.New(rand.NewPCG(7, 20261206))

	for trial := 0; trial < 64; trial++ {
		var pendingOverlays []string
		switch rng.IntN(3) {
		case 1:
			pendingOverlays = []string{"job-1"}
		case 2:
			pendingOverlays = []string{"job-1", "job-2"}
		}
		state := &countingState{
			state: surface.ImplementSessionState{
				WorkersInFlight:        rng.IntN(3),
				PendingOverlayIDs:      pendingOverlays,
				ProgressOpenCount:      rng.IntN(3),
				BatchReadyForSynthesis: rng.IntN(2) == 1,
				WrapupGatesLoaded:      rng.IntN(2) == 1,
			},
		}

		sess := &api.Session{ID: "coord-i8", ProjectID: "proj-1", Posture: api.SessionPostureBuild}
		store := stubSessions{sess: sess}
		prog := &stubProgress{snap: progress.Snapshot{
			Rows: []progress.Row{{ID: "p1", State: progress.ProgressStatePending, Label: "open"}},
		}.WithDocumentVersion(1)}
		state.progress = prog
		svc := New(store, policy, nil, nil, state, nil, stubWorkspace{path: "/tmp/ws"}, nil, nil, closeouts.New(store), nil, nil)
		svc.SetProgress(prog)
		if rng.IntN(2) == 0 {
			svc.SetPlanCloseout(stubPlanCloseout{verdict: workerplan.CloseoutVerdict{OK: true}})
		} else {
			svc.SetPlanCloseout(stubPlanCloseout{verdict: workerplan.CloseoutVerdict{
				Code: policycode.CoordinatorCriteriaUnmet.String(),
				Gap:  workerplan.GapCriteriaUnmet,
			}})
		}

		surfaceID := surfaces[rng.IntN(len(surfaces))]
		workersIdle := state.state.WorkersInFlight == 0
		invokeAllowed := rng.IntN(2) == 1
		history := []api.Message{
			{Role: api.MessageRoleUser, Content: "task"},
			{Role: api.MessageRoleAssistant, Content: "summary"},
		}

		state.readings = 0
		_, _ = svc.BeforeFinish(
			t.Context(), sess, history, "summary", guidance.CloseoutDraft{}, surfaceID, workersIdle, nil, invokeAllowed,
		)
		if state.readings != 1 {
			t.Fatalf("trial %d (surface=%s pending=%d inFlight=%d openProgress=%d invoke=%v): BeforeFinish took %d state readings, want 1",
				trial, surfaceID, len(pendingOverlays), state.state.WorkersInFlight, state.state.ProgressOpenCount, invokeAllowed, state.readings)
		}

		state.readings = 0
		_ = svc.AssertCompletion(t.Context(), sess, promptresult.CompletionBarrierOrdinary)
		if state.readings != 1 {
			t.Fatalf("trial %d (pending=%d inFlight=%d): AssertCompletion took %d state readings, want 1",
				trial, len(pendingOverlays), state.state.WorkersInFlight, state.readings)
		}
	}
}
