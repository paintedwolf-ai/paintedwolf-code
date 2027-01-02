package requestframe

// Role identifies the purpose of a transient, host-assembled request row.
type Role string

const (
	HistoryCoverage Role = "history_coverage"
	ContextTrim     Role = "context_trim"
	SkillProcedure  Role = "skill_procedure"
	SkillPointer    Role = "skill_pointer"
	ProjectGuidance Role = "project_guidance"
	RequestNotice   Role = "request_notice"
)

// Properties controls history fitting and placement around a cut.
type Properties struct {
	Metadata         bool
	ProjectedHistory bool
	HistoryBoundary  bool
}

// State holds transient prompt-assembly state outside HTTP and SSE.
type State struct {
	// Role is assigned by the producer during prompt assembly.
	Role Role
	// ModelProjected prevents repeated data marking within one request.
	ModelProjected bool
	// MessageStdoutDigest identifies the command stdout this projection presents
	// when the command's receipt names worker messages.
	MessageStdoutDigest string
	// NoticeMessageID preserves the persisted notice message ID on a projected
	// live tail kick without exposing it on the wire.
	NoticeMessageID string
	// OmittedFromOrd and OmittedThroughOrd carry the inclusive canonical
	// ordinal interval omitted by a HistoryCoverage frame.
	OmittedFromOrd    int64
	OmittedThroughOrd int64
	// OmittedReportOrds are the ordinals of the worker reports in that interval.
	OmittedReportOrds []int64
	// Inputs digests, by name, the host facts this row was rendered from, so a
	// later request can say which of them changed its text.
	Inputs map[string]string
	// HeldSource numbers, from one, this row's source locations in the capture
	// that keeps them while the request is out.
	HeldSource int
}

var roleProperties = map[Role]Properties{
	HistoryCoverage: {Metadata: true, ProjectedHistory: true, HistoryBoundary: true},
	ContextTrim:     {Metadata: true, ProjectedHistory: true, HistoryBoundary: true},
	SkillProcedure:  {Metadata: true, ProjectedHistory: true},
	SkillPointer:    {Metadata: true, ProjectedHistory: true},
	ProjectGuidance: {},
	RequestNotice:   {},
}

// ClearProjection resets per-request projection and notice state while
// preserving the producer-assigned frame Role.
func (s *State) ClearProjection() {
	s.ModelProjected = false
	s.MessageStdoutDigest = ""
	s.NoticeMessageID = ""
}

// Properties returns the declared request behavior. Ordinary rows have no frame properties.
func (r Role) Properties() Properties { return roleProperties[r] }
