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
	RootID, RootPath string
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

// A publisher may authorize deferral when it can actually issue a usable
// progressive pointer. Other publishers keep ordinary bounded parsing.
type progressivePublisher interface {
	CanProgressReach(context.Context, EvaluateInput) bool
}

// ManifestProvider supplies the pinned snapshot manifest for an authorized
// scope and view without launching a synchronous repository walk.
type ManifestProvider interface {
	SnapshotManifest(ctx context.Context, rootID, viewID string) (navcapture.CaptureManifest, bool)
}

// EvaluateInput binds one post-invoke tool result to its caller, session, turn,
// typed source observations, and policy enablement state.
type EvaluateInput struct {
	coldParseReserve time.Duration
	SessionID        string
	ProjectID        string
	SessionOutputDir string
	TurnID           string
	CallerID         string
	Observation      guidance.SourceNavObservation
	// EnabledPolicies, when non-nil, is the authoritative allowlist of enabled
	// source-navigation policy IDs from the session's effective rule set. Any
	// policy absent from EnabledPolicies fails closed.
	EnabledPolicies  map[string]bool
	DisabledPolicies map[string]bool
	ForegroundBudget time.Duration
}

func (in EvaluateInput) policyEnabled(id string) bool {
	if in.DisabledPolicies[id] {
		return false
	}
	if in.EnabledPolicies != nil {
		return in.EnabledPolicies[id]
	}
	return true
}
