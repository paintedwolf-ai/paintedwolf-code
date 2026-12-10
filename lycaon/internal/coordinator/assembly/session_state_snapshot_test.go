package assembly

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPromptSurfaceSessionStateSnapshotOwnership(t *testing.T) {
	t.Parallel()

	sess := &api.Session{ID: "coord-snapshot", AgentType: "coordinator"}

	// Seeded state must be isolated from caller mutations before and after stamping.
	seeded := surface.ImplementSessionState{
		PendingOverlayIDs:   []string{"job-1", "job-2"},
		PendingOverlayPaths: []string{"a.go", "b.go"},
		BatchSeq:            3,
	}
	ps := &promptSurface{}
	ps.seedState(&seeded)

	seeded.PendingOverlayIDs[0] = "caller-mutated"
	seeded.PendingOverlayPaths[0] = "caller-mutated.go"

	got1 := ps.sessionState(t.Context(), sess)
	if !slices.Equal(got1.PendingOverlayIDs, []string{"job-1", "job-2"}) {
		t.Fatalf("seeded PendingOverlayIDs corrupted by caller mutation: %v", got1.PendingOverlayIDs)
	}
	if !slices.Equal(got1.PendingOverlayPaths, []string{"a.go", "b.go"}) {
		t.Fatalf("seeded PendingOverlayPaths corrupted by caller mutation: %v", got1.PendingOverlayPaths)
	}

	// Mutating a returned snapshot must not corrupt the cached reading.
	got1.PendingOverlayIDs[0] = "consumer-mutated"
	got1.PendingOverlayPaths[0] = "consumer-mutated.go"

	var stamped inject.CoordinatorTurnFrame
	ps.stampCurrentState(&stamped)
	if stamped.SessionState == nil {
		t.Fatal("stampCurrentState did not stamp loaded state")
	}
	if !slices.Equal(stamped.SessionState.PendingOverlayIDs, []string{"job-1", "job-2"}) {
		t.Fatalf("stamped PendingOverlayIDs corrupted: %v", stamped.SessionState.PendingOverlayIDs)
	}
	stamped.SessionState.PendingOverlayIDs[1] = "frame-mutated"
	stamped.SessionState.PendingOverlayPaths[1] = "frame-mutated.go"

	got2 := ps.sessionState(t.Context(), sess)
	if !slices.Equal(got2.PendingOverlayIDs, []string{"job-1", "job-2"}) {
		t.Fatalf("cached PendingOverlayIDs corrupted by frame mutation: %v", got2.PendingOverlayIDs)
	}
	if !slices.Equal(got2.PendingOverlayPaths, []string{"a.go", "b.go"}) {
		t.Fatalf("cached PendingOverlayPaths corrupted by frame mutation: %v", got2.PendingOverlayPaths)
	}

	// Lazily loaded readings must also be isolated from source and consumer mutations.
	sourceIDs := []string{"job-9"}
	sourcePaths := []string{"z.go"}
	calls := 0
	ps.invalidateState()
	ps.deps.ImplementSessionState = func(context.Context, *api.Session) surface.ImplementSessionState {
		calls++
		return surface.ImplementSessionState{
			PendingOverlayIDs:   sourceIDs,
			PendingOverlayPaths: sourcePaths,
			BatchSeq:            9,
		}
	}

	var stampedLazy inject.CoordinatorTurnFrame
	ps.stampSessionState(t.Context(), sess, &stampedLazy)
	if calls != 1 {
		t.Fatalf("ImplementSessionState calls = %d, want 1", calls)
	}
	sourceIDs[0] = "source-mutated"
	sourcePaths[0] = "source-mutated.go"
	stampedLazy.SessionState.PendingOverlayIDs[0] = "lazy-frame-mutated"

	got3 := ps.sessionState(t.Context(), sess)
	if calls != 1 {
		t.Fatalf("ImplementSessionState calls after cache hit = %d, want 1", calls)
	}
	if !slices.Equal(got3.PendingOverlayIDs, []string{"job-9"}) {
		t.Fatalf("lazy PendingOverlayIDs corrupted: %v", got3.PendingOverlayIDs)
	}
	if !slices.Equal(got3.PendingOverlayPaths, []string{"z.go"}) {
		t.Fatalf("lazy PendingOverlayPaths corrupted: %v", got3.PendingOverlayPaths)
	}
}
