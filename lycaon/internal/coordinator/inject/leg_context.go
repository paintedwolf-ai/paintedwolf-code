package inject

import "github.com/lycaon/lycaon/pkg/api"

// WorkerLegContext is host-built Layer 3 input for worker prompts.
type WorkerLegContext struct {
	LegID              string
	AgentType          string
	WorkflowID         string
	PhaseID            string
	TopologyPattern    string
	CompletionCriteria []string
	RequiresIsolation  bool
	FailedLeaves       []string
	Checklist          []string
	LegTools           []string
	ScanDigest         []string
	Findings           FindingCounts
	PeerRefusals       []PeerRefusal
	ReservedPaths      []ReservedPath
	AgentsMDMessage    api.Message
	LayoutTopLevel     []string
	// ReviewHandle names the sealed result a reviewer reads; ReviewWorker
	// the worker that delivered it.
	ReviewHandle string
	ReviewWorker string
	ViewKind     string
}

// FindingCounts counts the findings that other workers shared with a worker.
type FindingCounts struct {
	Total  int64
	Unread int64
}

// PeerRefusal is a refusal another worker met that this one can avoid.
type PeerRefusal struct {
	Agent   string
	Summary string
	Ref     string
}

// ReservedPath is one path held by a sibling worker via handoff_reserve.
type ReservedPath struct {
	Path string
	// Worker names the sibling holding the path.
	Worker   string
	LegLabel string
}

// BuildWorkerPromptContext returns the worker prompt context from leg input.
func BuildWorkerPromptContext(leg WorkerLegContext) WorkerLegContext {
	return leg
}
