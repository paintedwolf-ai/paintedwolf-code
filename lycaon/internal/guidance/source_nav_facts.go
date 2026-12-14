package guidance

import "time"

// SourceNavReadWindow describes one exact contiguous source slice delivered to
// the model from one authorized file revision.
type SourceNavReadWindow struct {
	RootID      string
	ViewID      string
	Path        string
	Revision    string
	FirstLine   int
	LastLine    int
	Clipped     bool
	SourceBytes []byte
}

// SourceNavCommittedWrite describes one attributable committed source mutation
// from a pinned before revision to a committed after revision in the same view.
// Missing bytes (nil slice with Absent=false) are distinct from an authorized
// empty file (non-nil empty slice) and from a pinned absent file (Absent=true).
type SourceNavCommittedWrite struct {
	RootID         string
	ViewID         string
	Path           string
	BeforeRevision string
	AfterRevision  string
	BeforeAbsent   bool
	AfterAbsent    bool
	BeforeBytes    []byte
	AfterBytes     []byte
}

// SourceNavAreaRead describes one authorized source read observation used for
// first-area directory context, including guest-only Python reads.
type SourceNavAreaRead struct {
	RootID            string
	ViewID            string
	Dir               string
	Path              string
	Revision          string
	FirstLine         int
	LastLine          int
	ObservedLines     int
	Generated         bool
	DirectFiles       int
	DirectDirs        int
	CountsKnown       bool
	CountsTruncated   bool
	SampleNames       []string
	NearestGuides     []string
	Language          string
	DeclaredCallables []string
}

// SourceNavObservation carries typed source navigation facts from tool
// execution and settlement to post-invoke OAR evaluation. InvocationID binds
// attribution to one tool call; TurnID and CallerID scope per-turn read unions
// and deduplication independently of InvocationID.
type SourceNavObservation struct {
	InvocationID    string
	TurnID          string
	CallerID        string
	Reads           []SourceNavReadWindow
	Writes          []SourceNavCommittedWrite
	AreaReads       []SourceNavAreaRead
	CaptureDeadline time.Time
}

// Empty reports whether no source navigation observations were recorded.
func (o SourceNavObservation) Empty() bool {
	return len(o.Reads) == 0 && len(o.Writes) == 0 && len(o.AreaReads) == 0
}

// Merge combines observations from staged tool execution and settlement while
// preserving invocation-scoped facts without duplicating identical invocation IDs.
func (o SourceNavObservation) Merge(other SourceNavObservation) SourceNavObservation {
	if other.Empty() {
		return o
	}
	if o.Empty() {
		return other
	}
	if o.InvocationID != "" && other.InvocationID != "" && o.InvocationID == other.InvocationID {
		return o
	}
	out := SourceNavObservation{
		InvocationID:    o.InvocationID,
		TurnID:          o.TurnID,
		CallerID:        o.CallerID,
		Reads:           append(append([]SourceNavReadWindow(nil), o.Reads...), other.Reads...),
		Writes:          append(append([]SourceNavCommittedWrite(nil), o.Writes...), other.Writes...),
		AreaReads:       append(append([]SourceNavAreaRead(nil), o.AreaReads...), other.AreaReads...),
		CaptureDeadline: o.CaptureDeadline,
	}
	if out.InvocationID == "" {
		out.InvocationID = other.InvocationID
	}
	if out.TurnID == "" {
		out.TurnID = other.TurnID
	}
	if out.CallerID == "" {
		out.CallerID = other.CallerID
	}
	if out.CaptureDeadline.IsZero() {
		out.CaptureDeadline = other.CaptureDeadline
	}
	return out
}
