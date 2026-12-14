package sourcenav

import (
	"context"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
)

// Stable OAR post-invoke policy identifiers for CT04 source navigation notes.
const (
	PolicyReadContext = "SOURCE_READ_CONTEXT"
	PolicyWriteCalls  = "SOURCE_WRITE_CALLS"
	PolicyAreaContext = "SOURCE_AREA_CONTEXT"
)

// Note variant discriminators for structured telemetry and policy projection.
const (
	VariantMissingName     = "missing_name"
	VariantMissingBoundary = "missing_boundary"
	VariantWriteCalls      = "write_calls"
	VariantAreaContext     = "area_context"
)

// Hard work and rendering bounds from the CT04 runtime contract.
const (
	MaxNoteBytes            = 240
	MaxReadWindowLines      = 40
	MaxRevisionBytes        = 128 * 1024
	DefaultForegroundBudget = 25 * time.Millisecond
)

// Observation aliases the pure guidance carrier so tool execution, settlement,
// and sourcenav evaluation share one typed value without creating import cycles.
type (
	ReadWindow     = guidance.SourceNavReadWindow
	CommittedWrite = guidance.SourceNavCommittedWrite
	AreaRead       = guidance.SourceNavAreaRead
	Observation    = guidance.SourceNavObservation
)

// Note is the single winning source navigation note selected for one tool result.
type Note struct {
	Policy           string
	Variant          string
	Summary          string
	Pointer          string
	Path             string
	DedupKey         string
	UnitFirstLine    int
	UnitLastLine     int
	DistinctFiles    int
	DistinctSites    int
	CoverageComplete bool
	Ambiguous        bool
}

// ReachPublishRequest passes a formatted atomic progressive reach generation to
// the session output namespace publisher (bound to CT05 when available).
type ReachPublishRequest struct {
	SessionID        string
	ProjectID        string
	SessionOutputDir string
	Policy           string
	ScopeID          string
	ViewID           string
	Generation       uint64
	Body             string
}

// ReachPublisher publishes a read-only UTF-8 progressive reach list (e.g.
// @output/reach/<host-id>.txt) and returns its display pointer when permitted.
type ReachPublisher interface {
	PublishReach(ctx context.Context, req ReachPublishRequest) (pointer string, ok bool)
}

// ManifestProvider supplies the pinned snapshot manifest for an authorized
// scope and view without launching a synchronous repository walk.
type ManifestProvider interface {
	SnapshotManifest(ctx context.Context, rootID, viewID string) (navcapture.CaptureManifest, bool)
}

// EvaluateInput binds one post-invoke tool result to its caller, session, turn,
// typed source observations, and policy enablement state.
type EvaluateInput struct {
	SessionID        string
	ProjectID        string
	SessionOutputDir string
	TurnID           string
	CallerID         string
	Observation      Observation
	DisabledPolicies map[string]bool
	ForegroundBudget time.Duration
}
