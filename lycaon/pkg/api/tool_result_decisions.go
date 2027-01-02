package api

// AddFurtherDecision shows people a decision that came after the one the
// result was recorded with. What the model reads of the result stays.
func (r *ToolResult) AddFurtherDecision(decision *CheckpointDecisionMeta) {
	if !r.FurtherDecision {
		r.RecordedDecision, r.FurtherDecision = r.CheckpointDecision, true
	}
	r.CheckpointDecision = decision
}

// AsModelReads returns the result with the decision it was recorded with, so
// a further one does not count as a change to what a request has carried.
func (r *ToolResult) AsModelReads() *ToolResult {
	if r == nil || !r.FurtherDecision {
		return r
	}
	read := *r
	read.CheckpointDecision, read.RecordedDecision, read.FurtherDecision = r.RecordedDecision, nil, false
	return &read
}
