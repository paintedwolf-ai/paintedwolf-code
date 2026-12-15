package runstate

import (
	"github.com/lycaon/lycaon/internal/toolrejection"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

// PhaseVerdict is one review phase's last decided record, with the schema it
// was recorded under.
type PhaseVerdict struct {
	Phase  string                    `json:"phase"`
	Label  string                    `json:"label"`
	Def    workflowdef.ReviewLoopDef `json:"def"`
	Record evidence.Record           `json:"record"`
}

// VerdictRepair retains each refusal's code and facts in the same response.
type VerdictRepair struct {
	Code    string         `json:"code"`
	Details map[string]any `json:"details"`
}

type VerdictOperation struct {
	EvidencePublished bool
	ToolCallID        string
	RunID             string
	SourceRevision    int64
	Phase             string
	InputDigest       string
	EvidenceRecordID  string
	EvidenceJSON      string
	Status            string
	ResponseJSON      string
	Error             string
	// CreatedAt is when the verdict was submitted; recovery replays keep it.
	CreatedAt time.Time
}

// ReviewOutcome reports what RecordReviewLoopVerdict did, for tool results.
type ReviewOutcome struct {
	// Applied reports whether the active phase accepts review verdicts.
	Applied bool
	// Valid reports schema validity against the phase verdict_schema.
	Valid bool
	// Terminal reports the gate was satisfied and the host is advancing.
	Terminal bool
	// Attempt is the review round counter after this submission.
	Attempt int
	// EvidenceAttempt identifies the round judged by this submission.
	EvidenceAttempt int
	Phase           string
	EvidenceKey     string
	// MissingAgents lists required reviewers without succeeded envelopes.
	MissingAgents  []string
	InventoryIssue *InventoryIssue
	// CoverageIssue is the structured refusal of a coverage assessment.
	CoverageIssue *toolrejection.ToolReject
	QuestionIssue *toolrejection.ToolReject
	// IterationCapExceeded reports a non-terminal verdict rejected because the
	// phase already reached iteration_cap on a prior attempt.
	IterationCapExceeded bool
	// AcceptedWorkerJobs binds the exact worker job IDs covered and accepted by
	// this verdict operation so idempotent publication replay accounts them even
	// if the workflow phase advances before publication completes.
	AcceptedWorkerJobs []string `json:"accepted_worker_jobs,omitempty"`
	// GroundingCode is the citation-audit reject on a terminal verdict.
	GroundingCode    string
	UngroundedCount  int
	UngroundedSample []string
	UncitedReviewers []string
	ObservedHandles  []string
	// Grounding is the validated citation provenance of an accepted terminal verdict.
	Grounding *api.CitationGrounding
}
