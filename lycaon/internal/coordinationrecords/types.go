// Package coordinationrecords backs the coordination, review, overlay, cost,
// workflow, secret, and root worktree record relations over existing host
// services without duplicating state collection.
package coordinationrecords

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/planrows"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/workerrecords"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowcomposition "github.com/lycaon/lycaon/internal/workflow/composition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// ReviewRunRecord is the typed projection of an active review run.
type ReviewRunRecord struct {
	RunID              string
	Phase              string
	Revision           string
	WorkIDs            map[string]string
	Questions          any
	ReviewPrerequisite any
}

// ReviewAssignmentRecord is the typed projection of one review assignment.
type ReviewAssignmentRecord struct {
	AssignmentID      string
	RunID             string
	WorkID            string
	Agent             string
	Purpose           string
	JobStatus         string
	Revision          string
	PredecessorJobIDs []string
}

// ReviewPath is a path of a review with its folder, or alone when that is not
// recorded. The fields outside the JSON only decide who may read it.
type ReviewPath struct {
	RootID string `json:"root_id,omitempty"`
	Path   string `json:"path,omitempty"`
	// Folders are the recorded folders of the tasks and scans behind a path
	// without a RootID.
	Folders []string `json:"-"`
	// Withheld marks a path in no folder, or one the reader's profile hides.
	Withheld bool `json:"-"`
}

// ReviewSubjectFact is one structured fact of a review subject.
type ReviewSubjectFact struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	ReviewPath
	Detail string `json:"detail,omitempty"`
}

// ReviewCandidateItem is one structured candidate entry bound to its root.
type ReviewCandidateItem struct {
	ID          string `json:"id,omitempty"`
	Disposition string `json:"disposition,omitempty"`
	ReviewPath
	Note string `json:"note,omitempty"`
}

// ReviewSubjectCandidate is the structured candidate summary of a review subject.
type ReviewSubjectCandidate struct {
	Revision string                `json:"revision,omitempty"`
	Summary  string                `json:"summary,omitempty"`
	Items    []ReviewCandidateItem `json:"items,omitempty"`
}

// ReviewSubjectRecord is the typed projection of one review subject.
// Authorization projects Facts and Candidate by root before rendering Subject.
type ReviewSubjectRecord struct {
	AssignmentID     string
	RunID            string
	JobID            string
	Purpose          string
	CoverageRequired bool
	Revision         string
	Facts            []ReviewSubjectFact
	Candidate        ReviewSubjectCandidate
}

// OverlayPathEntry is one root-resolved overlay path from the overlay plan owner.
// For an overlay of a worker the reader may not see it holds only the ids known.
type OverlayPathEntry struct {
	OverlayID  string
	WorkerID   string
	RootID     string
	Path       string
	ChangeKind string
	Complete   bool
}

// OverlaySource supplies root-resolved overlay paths from the overlay owner.
type OverlaySource interface {
	OverlayPaths(ctx context.Context, sessionID, overlayID, workerID string) ([]OverlayPathEntry, []recordrelations.Incomplete, error)
}

// OverlayDataUnavailableError reports that an authorized overlay's durable
// result, round, or checkpoint manifest could not be loaded, distinguishing
// unavailable overlay data from a legitimately empty result.
type OverlayDataUnavailableError struct {
	OverlayID string
	Stage     string
	Cause     error
}

func (e *OverlayDataUnavailableError) Error() string {
	if e == nil {
		return "overlay data unavailable"
	}
	if e.Cause != nil {
		return "overlay " + e.OverlayID + " " + e.Stage + " unavailable: " + e.Cause.Error()
	}
	return "overlay " + e.OverlayID + " " + e.Stage + " unavailable"
}

func (e *OverlayDataUnavailableError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// WorkflowPhaseRecord is one phase of a workflow run's resolved manifest.
type WorkflowPhaseRecord struct {
	RunID                 string
	PhaseID               string
	Ordinal               int64
	IsCurrent             bool
	Terminal              bool
	NextPhase             string
	HumanApproval         bool
	AdvancesAutomatically bool
}

// ReviewSource supplies review runs, assignments, and subjects for a session.
type ReviewSource interface {
	Runs(ctx context.Context, sessionID string) ([]ReviewRunRecord, error)
	Assignments(ctx context.Context, sessionID string) ([]ReviewAssignmentRecord, error)
	Subjects(ctx context.Context, sessionID string) ([]ReviewSubjectRecord, error)
}

// WorkerRosterSource supplies the session's workers, rounds, jobs, and reservations.
type WorkerRosterSource interface {
	BoardWorkers(ctx context.Context, sessionID string) ([]api.BoardWorker, error)
	WorkerTasks(ctx context.Context, sessionID string) ([]api.WorkerTask, error)
	JobStop(ctx context.Context, jobID string) (*workerrecords.JobStop, error)
	WorkerRecords(ctx context.Context, sessionID string) ([]workerrecords.Worker, error)
	WorkerRounds(ctx context.Context, workerID string) ([]workerrecords.Round, []workerrecords.Message, error)
	WorkerTouchedPaths(ctx context.Context, jobID string) (paths []layeredfs.QualifiedPath, complete bool, err error)
	// MessageStates returns each of a worker's messages' standing with its
	// recipient, keyed by sequence.
	MessageStates(ctx context.Context, workerID string) (map[int64]workerrecords.MessageState, error)
	Reservations(ctx context.Context, sessionID string) ([]api.BoardReservationEntry, error)
}

// CostSource supplies the session's cost summary.
type CostSource interface {
	Summary(ctx context.Context, scope api.CostScope, sessionID, projectID string) (api.CostSummary, error)
}

// WorkflowRunSource supplies active workflow runs and their resolved phases.
type WorkflowRunSource interface {
	Runs(ctx context.Context, sessionID string) ([]api.WorkflowRun, error)
	Phases(ctx context.Context, runID string) ([]WorkflowPhaseRecord, error)
	// Latest is the session's run that started last, also when it has ended, or nil.
	Latest(ctx context.Context, sessionID string) (*api.WorkflowRun, error)
	Plans(ctx context.Context, runID string) ([]runstate.FanoutPlan, error)
	Verdicts(ctx context.Context, runID string) ([]runstate.VerdictReceipt, error)
	// Refused is the last refused verdict of the run's phase, or nil.
	Refused(ctx context.Context, run *api.WorkflowRun) (*runstate.ReviewRepair, error)
}

// SecretListSource lists managed secret metadata for a project/chat.
type SecretListSource interface {
	List(ctx context.Context, projectID, chatSessionID string) ([]secretcap.Metadata, error)
}

// Deps holds the host services that back coordination, catalog, cost, and
// secret relations for one invocation.
type Deps struct {
	SessionID      string
	RootSessionID  string
	ProjectID      string
	ChatSessionID  string
	ActiveRootPath string
	IsWorker       bool
	WorkerID       string
	WorkerJobID    string
	ActiveRunID    string
	// ActiveRunErr says the active run is unknown. Reads that depend on it fail
	// rather than answer as if no run were active.
	ActiveRunErr      error
	Roots             []projectroot.RootRef
	VisibleRoots      map[string]bool
	ReviewAssignments map[string]bool

	Workers    WorkerRosterSource
	Deliveries DeliverySource
	// Results is nil for a worker, which decides on nobody's result.
	Results  ResultSource
	Overlays OverlaySource
	Findings findings.Store
	// Plan is nil for a worker, which has no plan of its own.
	Plan planrows.Source
	// CheckContent reads what a check of the plan is about.
	CheckContent      progress.ContentNow
	Reviews           ReviewSource
	Costs             CostSource
	WorkflowResolver  *workflowcatalog.Resolver
	WorkflowTemplates workflowcomposition.TemplateCatalog
	WorkflowRuns      WorkflowRunSource
	Secrets           SecretListSource
	GitWorktree       func(ctx context.Context) (*api.BoardGitWorktree, error)
}

// Bind wires every coordination, review, overlay, cost, workflow, secret, and
// worktree reader present in deps onto target.
func Bind(target *recordrelations.Readers, deps Deps) {
	if target == nil {
		return
	}
	if deps.Workers != nil {
		target.Workers = deps.readWorkers
		target.WorkerRounds = deps.readWorkerRounds
		target.Notes = deps.readNotes
		target.Instructions = deps.readInstructions
		target.WorkerReports = deps.readWorkerReports
		target.WorkerPaths = deps.readWorkerPaths
		target.PathReservations = deps.readPathReservations
	}
	if deps.Deliveries != nil {
		target.Deliveries = deps.readDeliveries
	}
	if deps.Results != nil {
		target.ResultChanges = recordrelations.CompleteReader(deps.readResultChanges)
		target.Landings = recordrelations.CompleteReader(deps.readLandings)
		target.Rejections = recordrelations.CompleteReader(deps.readRejections)
		target.Shelvings = recordrelations.CompleteReader(deps.readShelvings)
	}
	if deps.Overlays != nil {
		target.OverlayPaths = deps.readOverlayPaths
	}
	if deps.Findings != nil {
		target.SharedFindings = deps.readSharedFindings
	}
	if deps.Plan != nil {
		planrows.Bind(target, deps.Plan, deps.effectiveRootSession(), deps.CheckContent)
	}
	if deps.Reviews != nil {
		target.ReviewRuns = deps.readReviewRuns
		target.ReviewAssignments = deps.readReviewAssignments
		target.ReviewSubjects = deps.readReviewSubjects
	}
	if deps.Costs != nil {
		target.Costs = deps.readCosts
		target.CostPricing = deps.readCostPricing
	}
	if deps.WorkflowResolver != nil || deps.WorkflowTemplates != nil {
		target.Workflows = deps.readWorkflows
		// Composed, proposed, and saved workflows are read back from workflows.
		target.WorkflowCompositions = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.WorkflowCompositionsRow, []recordrelations.Incomplete, error) {
			if _, _, err := deps.readWorkflows(ctx, req); err != nil {
				return nil, nil, err
			}
			return nil, nil, nil
		}
		target.WorkflowProposals = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.WorkflowProposalsRow, []recordrelations.Incomplete, error) {
			if _, _, err := deps.readWorkflows(ctx, req); err != nil {
				return nil, nil, err
			}
			return nil, nil, nil
		}
		target.WorkflowSaves = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.WorkflowSavesRow, []recordrelations.Incomplete, error) {
			if _, _, err := deps.readWorkflows(ctx, req); err != nil {
				return nil, nil, err
			}
			return nil, nil, nil
		}
	}
	if deps.WorkflowRuns != nil {
		target.WorkflowRunDetails = deps.readWorkflowRunDetails
		target.WorkflowPhases = deps.readWorkflowPhases
		target.FanoutLegs = deps.readFanoutLegs
		target.Verdicts = deps.readVerdicts
		// An exit is read back from workflow_phases.
		target.PhaseExits = func(ctx context.Context, _ recordrelations.Request) ([]recordrelations.PhaseExitsRow, []recordrelations.Incomplete, error) {
			if _, err := deps.WorkflowRuns.Latest(ctx, deps.effectiveRootSession()); err != nil {
				return nil, nil, err
			}
			return nil, nil, nil
		}
	}
	if deps.Secrets != nil {
		target.Secrets = deps.readSecrets
	}
	if deps.GitWorktree != nil {
		target.GitWorktree = deps.readGitWorktree
	}
}

func (d Deps) effectiveRootSession() string {
	if s := strings.TrimSpace(d.RootSessionID); s != "" {
		return s
	}
	return strings.TrimSpace(d.SessionID)
}

func (d Deps) topology() recordrelations.Topology {
	return recordrelations.Topology{
		IsWorker:          d.IsWorker,
		WorkerID:          strings.TrimSpace(d.WorkerID),
		ReviewAssignments: d.ReviewAssignments,
	}
}

func strPtr[T ~string](s T) *T {
	if s == "" {
		return nil
	}
	v := s
	return &v
}

func int64Ptr(v int64) *int64 {
	return &v
}

func boolInt64(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func boolInt64Ptr(b bool) *int64 {
	v := boolInt64(b)
	return &v
}

func jsonPtr(v any) *string {
	if v == nil {
		return nil
	}
	raw, err := json.Marshal(v)
	if err != nil || len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	s := string(raw)
	return &s
}

func formatRFC3339(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func formatRFC3339Ptr(t *time.Time) *string {
	if t == nil || t.IsZero() {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}
