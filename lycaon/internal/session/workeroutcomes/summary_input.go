package workeroutcomes

import (
	"time"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/pkg/api"
)

// SummaryInput is metadata for a parent-visible worker summary.
type SummaryInput struct {
	Summary         string
	ChangeReport    *api.WorkerChangeReport
	Report          workercompletion.WorkerCompletionReport
	DelegationID    string
	LegID           string
	WorkerRecordID  string
	Round           int
	ResultHandle    string
	NextRound       int
	NextRefused     api.WorkerRoundNextRefused
	Provenance      api.WorkerResultProvenance
	JobID           string
	Attempt         int
	AgentType       string
	ChildSessionID  string
	ParentSessionID string
	ProjectDir      string
	ProjectRoots    []projectroot.RootRef
	ActiveRootID    string
	ProjectID       string
	Status          string
	HintCode        string
	PolicyFeedback  *api.WorkerPolicyFeedback
	ReportEvaluated bool
	CompletedAt     *time.Time
	GroundingOut    *api.CitationGrounding
}
