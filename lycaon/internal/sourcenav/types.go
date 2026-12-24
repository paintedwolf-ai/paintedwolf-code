package sourcenav

import "github.com/lycaon/lycaon/internal/guidance"

// Stable OAR post-invoke policy identifiers for source navigation notes.
const (
	PolicyCallers     = "SOURCE_WRITE_CALLS"
	PolicyReadContext = "SOURCE_READ_CONTEXT"
	PolicyAreaContext = "SOURCE_AREA_CONTEXT"
)

// Note variant discriminators for structured telemetry and policy projection.
const (
	VariantCallers         = "callers"
	VariantManyFiles       = "many_files"
	VariantMissingName     = "missing_name"
	VariantMissingBoundary = "missing_boundary"
	VariantAreaContext     = "area_context"
)

// Bounds on the work and the text of one note.
const (
	MaxReadWindowLines = 40
	MaxRevisionBytes   = 128 * 1024
	// MaxInvocationParseBytes bounds the source one tool call's notes parse for
	// each kind of note.
	MaxInvocationParseBytes = 4 * MaxRevisionBytes
	// MaxCallerFiles and MaxCallerBytes bound what is read to find the callers
	// of the functions that one tool call changed.
	MaxCallerFiles = 16
	MaxCallerBytes = 256 * 1024
)

// Note is the single winning source navigation note selected for one tool result.
type Note struct {
	Policy  string
	Variant string
	Summary string
	Path    string
}

// EvaluateInput binds one post-invoke tool result to its caller, session, turn,
// typed source observations, and policy enablement state.
type EvaluateInput struct {
	SessionID   string
	TurnID      string
	CallerID    string
	Observation guidance.SourceNavObservation
	// EnabledPolicies holds the source navigation policies that the session's
	// rules enable.
	EnabledPolicies map[string]bool
}
