package sourcenav

import (
	"context"
	"time"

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

// ReadWindow describes one exact contiguous source slice delivered to the
// model from one authorized file revision.
type ReadWindow struct {
	RootID      string
	ViewID      string
	Path        string
	Revision    string
	FirstLine   int
	LastLine    int
	Clipped     bool
	SourceBytes []byte
}

// CommittedWrite describes one attributable committed source mutation from a
// pinned before revision to a committed after revision in the same view.
type CommittedWrite struct {
	RootID         string
	ViewID         string
	Path           string
	BeforeRevision string
	AfterRevision  string
	BeforeBytes    []byte
	AfterBytes     []byte
}

// AreaRead describes one authorized source read observation used for first-area
// directory context, including guest-only Python reads.
type AreaRead struct {
	RootID            string
	ViewID            string
	Dir               string
	Path              string
	ObservedLines     int
	Generated         bool
	DirectFiles       int
	DirectDirs        int
	SampleNames       []string
	NearestGuides     []string
	Language          string
	DeclaredCallables []string
}

// Observation carries typed source navigation facts from tool execution and
// settlement to the post-invoke OAR evaluation seam by invocation identity.
type Observation struct {
	InvocationID string
	Reads        []ReadWindow
	Writes       []CommittedWrite
	AreaReads    []AreaRead
}

// Empty reports whether no source navigation observations were recorded.
func (o Observation) Empty() bool {
	return len(o.Reads) == 0 && len(o.Writes) == 0 && len(o.AreaReads) == 0
}

// Merge combines observations from staged tool execution and settlement while
// preserving invocation-scoped facts without duplicating identical invocation IDs.
func (o Observation) Merge(other Observation) Observation {
	if other.Empty() {
		return o
	}
	if o.Empty() {
		return other
	}
	if o.InvocationID != "" && other.InvocationID != "" && o.InvocationID == other.InvocationID {
		return o
	}
	out := Observation{
		InvocationID: o.InvocationID,
		Reads:        append(append([]ReadWindow(nil), o.Reads...), other.Reads...),
		Writes:       append(append([]CommittedWrite(nil), o.Writes...), other.Writes...),
		AreaReads:    append(append([]AreaRead(nil), o.AreaReads...), other.AreaReads...),
	}
	if out.InvocationID == "" {
		out.InvocationID = other.InvocationID
	}
	return out
}

// Note is the single winning source navigation note selected for one tool result.
type Note struct {
	Policy   string
	Variant  string
	Summary  string
	Pointer  string
	Path     string
	DedupKey string
}

// ReachPublishRequest passes a formatted atomic progressive reach generation to
// the session output namespace publisher (bound to CT05 when available).
type ReachPublishRequest struct {
	SessionID  string
	Policy     string
	ScopeID    string
	ViewID     string
	Generation uint64
	Body       string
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
	TurnID           string
	CallerID         string
	Observation      Observation
	DisabledPolicies map[string]bool
	ForegroundBudget time.Duration
}
