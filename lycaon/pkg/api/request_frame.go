package api

// RequestFrameRole identifies the purpose of a transient, host-assembled row.
type RequestFrameRole string

const (
	RequestFrameHistoryCoverage RequestFrameRole = "history_coverage"
	RequestFrameContextTrim     RequestFrameRole = "context_trim"
	RequestFrameSkillProcedure  RequestFrameRole = "skill_procedure"
	RequestFrameSkillPointer    RequestFrameRole = "skill_pointer"
	RequestFrameProjectGuidance RequestFrameRole = "project_guidance"
)

// RequestFrameProperties controls history fitting and placement around a cut.
type RequestFrameProperties struct {
	Metadata         bool
	ProjectedHistory bool
	HistoryBoundary  bool
}

var requestFrameRoles = map[RequestFrameRole]RequestFrameProperties{
	RequestFrameHistoryCoverage: {Metadata: true, ProjectedHistory: true, HistoryBoundary: true},
	RequestFrameContextTrim:     {Metadata: true, ProjectedHistory: true, HistoryBoundary: true},
	RequestFrameSkillProcedure:  {Metadata: true, ProjectedHistory: true},
	RequestFrameSkillPointer:    {Metadata: true, ProjectedHistory: true},
	RequestFrameProjectGuidance: {},
}

// Properties returns the declared request behavior. Ordinary rows have no frame properties.
func (r RequestFrameRole) Properties() RequestFrameProperties { return requestFrameRoles[r] }
