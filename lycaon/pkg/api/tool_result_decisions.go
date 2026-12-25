package api

// NewestDecision returns the decision people see on the call.
func (r *ToolResult) NewestDecision() *CheckpointDecisionMeta {
	if r == nil {
		return nil
	}
	if r.LaterDecision != nil {
		return r.LaterDecision
	}
	return r.CheckpointDecision
}

// AsModelReads returns the result without what only people see, so a decision
// that comes later does not count as a change to what a request has carried.
func (r *ToolResult) AsModelReads() *ToolResult {
	if r == nil || r.LaterDecision == nil {
		return r
	}
	read := *r
	read.LaterDecision = nil
	return &read
}
