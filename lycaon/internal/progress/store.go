package progress

import (
	"context"
	"strings"
)

// Observed is what was seen of the subject of a declared check.
type Observed struct {
	Observation VerificationObservation
	// Artifact is the subject as it was when it was observed.
	Artifact VerificationArtifact
	// Run is the run that made the observation, or nil when no program did.
	Run *RunEnd
}

// RowSpec is one item that the host puts into a new plan.
type RowSpec struct {
	Label string
	State string
}

// Store persists root-session progress rows and workflow run bindings.
type Store interface {
	Snapshot(ctx context.Context, sessionID string) (Snapshot, error)
	// Observe records an observation in the check it names and returns that check.
	Observe(ctx context.Context, sessionID string, observed Observed) (Check, error)
	BindRun(ctx context.Context, sessionID, runID string, resetOnTerminal bool) (bool, error)
	SeedIfMissing(ctx context.Context, sessionID, runID string, rows []RowSpec) (Snapshot, error)
	Clear(ctx context.Context, sessionID string) error
}

func normalizeKey(sessionID string) string {
	return strings.TrimSpace(sessionID)
}
