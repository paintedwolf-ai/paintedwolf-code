package sourcenav

import (
	"context"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
)

// Stable OAR post-invoke policy identifiers for source navigation notes.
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

// Bounds on the work and the text of one note.
const (
	MaxReadWindowLines = 40
	MaxRevisionBytes   = 128 * 1024
	// MaxInvocationParseBytes bounds the source one tool call's notes parse, for
	// the files it read and, apart from those, for the files it wrote.
	MaxInvocationParseBytes = 4 * MaxRevisionBytes
)

// Note is the single winning source navigation note selected for one tool result.
type Note struct {
	Policy           string
	Variant          string
	Summary          string
	Pointer          string
	Path             string
	DistinctFiles    int
	DistinctSites    int
	CoverageComplete bool
	Ambiguous        bool
}

// ReachPublishRequest passes a formatted atomic progressive reach generation to
// the session output namespace publisher.
type ReachPublishRequest struct {
	RootID, RootPath string
	PathRules        string
	SessionID        string
	ProjectID        string
	SessionOutputDir string
	Policy           string
	ScopeID          string
	ViewID           string
	Generation       uint64
	Body             string
}

// PublishedReach binds one occurrence to a stable path. Advance is serialized
// by the subscriber. Withdraw may race it and must fence all future updates.
type PublishedReach struct {
	Path     string
	Advance  func(context.Context, string) bool
	Withdraw func()
}

// ReachPublisher publishes a read-only UTF-8 progressive reach list (e.g.
// @output/reach/<host-id>.txt) and returns its display pointer when permitted.
type ReachPublisher interface {
	PublishReach(ctx context.Context, req ReachPublishRequest) PublishedReach
}

// ManifestProvider supplies the pinned snapshot manifest for an authorized
// scope and view without launching a synchronous repository walk.
type ManifestProvider interface {
	SnapshotManifest(ctx context.Context, rootID, viewID string) (navcapture.CaptureManifest, bool)
}

// CallerQuery returns the command that lists the resolved callers of the one
// function a file declares under name, or an empty string when no command
// answers that.
type CallerQuery func(path, name string) string

// callerQueries is a ManifestProvider that can also word caller queries for the
// reader of ctx. It returns nil when that reader cannot run them.
type callerQueries interface {
	CallerQuery(ctx context.Context, manifest navcapture.CaptureManifest) CallerQuery
}

// EvaluateInput binds one post-invoke tool result to its caller, session, turn,
// typed source observations, and policy enablement state.
type EvaluateInput struct {
	SessionID        string
	ProjectID        string
	SessionOutputDir string
	TurnID           string
	CallerID         string
	Observation      guidance.SourceNavObservation
	// EnabledPolicies holds the source navigation policies that the session's
	// rules enable.
	EnabledPolicies map[string]bool
}
