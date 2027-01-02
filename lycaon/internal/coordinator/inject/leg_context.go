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
	WorkspaceKind      api.WorkerWorkspaceKind
	RequiresIsolation  bool
	FailedLeaves       []string
	Checklist          []string
	// LegTools are the offered tools; they decide whether scan results are shown.
	LegTools          []string
	ScanDigest        []string
	HasPeerFindings   bool
	SiblingNotesMore  bool
	SiblingNotesAfter int64
	SiblingNotes      []SiblingNote
	ReservedPaths     []ReservedPath
	// ReservedPathsUnread says that the siblings' holds could not be read.
	ReservedPathsUnread bool
	// OtherWorkers says whether other workers of the chat are still open.
	OtherWorkers     OtherWorkers
	AgentsMDMessages []api.Message
	LayoutTopLevel   []string
	// ReviewHandle names the sealed result a reviewer reads; ReviewWorker
	// the worker that delivered it.
	ReviewHandle string
	ReviewWorker string
	ViewKind     string
}

// OtherWorkers is what a worker is told about the other workers of its chat.
type OtherWorkers string

const (
	OtherWorkersNone   OtherWorkers = ""
	OtherWorkersOpen   OtherWorkers = "open"
	OtherWorkersUnread OtherWorkers = "unread"
)

// SiblingNote is one cross-cutting finding from another worker, pushed into a
// worker's per-turn context so peers never poll for shared findings.
type SiblingNote struct {
	ID      int64
	HasBody bool
	Agent   string
	Summary string
	Ref     string
}

// ReservedPath is one path held by a sibling worker in path_reservations.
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

// SiblingNotePage is the bounded peer context prepared for one model request.
type SiblingNotePage struct {
	Notes  []SiblingNote
	Cursor int64
	More   bool
}
