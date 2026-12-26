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
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/workerrecords"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowcomposition "github.com/lycaon/lycaon/internal/workflow/composition"
	workflowdrafts "github.com/lycaon/lycaon/internal/workflow/drafts"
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

// ReviewSubjectFact is one structured fact inside a review subject, bound to
// its owning root when it references a repository path.
type ReviewSubjectFact struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	RootID string `json:"root_id,omitempty"`
	Path   string `json:"path,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// ReviewCandidateItem is one structured candidate entry bound to its root.
type ReviewCandidateItem struct {
	ID          string `json:"id,omitempty"`
	Disposition string `json:"disposition,omitempty"`
	RootID      string `json:"root_id,omitempty"`
	Path        string `json:"path,omitempty"`
	Note        string `json:"note,omitempty"`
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
	RenderSubject    func(facts []ReviewSubjectFact, candidate ReviewSubjectCandidate) string
}

// OverlayPathEntry is one root-resolved overlay path from the overlay plan owner.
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
	OverlayPaths(ctx context.Context, sessionID string) ([]OverlayPathEntry, error)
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

// WorkerStateRecord pairs a worker's ledger row with the board row derived from
// workerstate at the same snapshot.
type WorkerStateRecord struct {
	Worker workerrecords.Worker
	Board  api.BoardWorker
}

// WorkerRosterSource supplies the session's workers, rounds, jobs, and reservations.
type WorkerRosterSource interface {
	BoardWorkers(ctx context.Context, sessionID string) ([]api.BoardWorker, error)
	// BoardWorker returns one open worker's board row in sessionID without
	// reading sibling workers.
	BoardWorker(ctx context.Context, sessionID, workerID string) (api.BoardWorker, bool, error)
	// WorkerStates returns every worker in sessionID (open and closed) paired
	// with its board row derived from workerstate at the same snapshot.
	WorkerStates(ctx context.Context, sessionID string) ([]WorkerStateRecord, error)
	// WorkerState returns one worker's record in sessionID (open or closed)
	// paired with its board row without reading sibling workers.
	WorkerState(ctx context.Context, sessionID, workerID string) (WorkerStateRecord, bool, error)
	WorkerTasks(ctx context.Context, sessionID string) ([]api.WorkerTask, error)
	// WorkerTasksForWorker returns jobs belonging to one worker under
	// parentSessionID without reading sibling workers' jobs.
	WorkerTasksForWorker(ctx context.Context, parentSessionID, workerID string) ([]api.WorkerTask, error)
	WorkerRecords(ctx context.Context, sessionID string) ([]workerrecords.Worker, error)
	// WorkerRecord returns one worker's ledger row in sessionID without
	// reading sibling workers.
	WorkerRecord(ctx context.Context, sessionID, workerID string) (workerrecords.Worker, bool, error)
	// WorkerRounds returns one worker's rounds, messages, and per-message read
	// states captured at a single point in time.
	WorkerRounds(ctx context.Context, actor workerrecords.Actor, workerID string) (workerrecords.WorkerSnapshot, error)
	// WorkerMessageCounts returns a narrow single-transaction count of unread
	// messages, waiting replies, and message history revision for actor.
	WorkerMessageCounts(ctx context.Context, actor workerrecords.Actor, workerID string) (workerrecords.MessageCounts, error)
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
}

// SecretListSource lists managed secret metadata for a project/chat.
type SecretListSource interface {
	List(ctx context.Context, projectID, chatSessionID string) ([]secretcap.Metadata, error)
}

// Deps holds the host services that back coordination, catalog, cost, and
// secret relations for one invocation.
type Deps struct {
	SessionID       string
	ParentSessionID string
	RootSessionID   string
	ProjectID       string
	ChatSessionID   string
	ActiveRootPath  string
	IsWorker        bool
	WorkerID        string
	WorkerJobID     string
	ActiveRunID     string
	// ActiveRunErr says the active run is unknown. Reads that depend on it fail
	// rather than answer as if no run were active.
	ActiveRunErr      error
	Roots             []projectroot.RootRef
	VisibleRoots      map[string]bool
	ReviewAssignments map[string]bool

	Workers           WorkerRosterSource
	Overlays          OverlaySource
	Findings          findings.Store
	Reviews           ReviewSource
	Costs             CostSource
	WorkflowResolver  *workflowcatalog.Resolver
	WorkflowDrafts    workflowdrafts.Store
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
		target.Workers = recordrelations.CompleteReader(deps.readWorkers)
		target.WorkerRounds = recordrelations.CompleteReader(deps.readWorkerRounds)
		target.WorkerReports = recordrelations.CompleteReader(deps.readWorkerReports)
		target.WorkerPaths = recordrelations.CompleteReader(deps.readWorkerPaths)
		target.PathReservations = recordrelations.CompleteReader(deps.readPathReservations)
	}
	if deps.Overlays != nil {
		target.OverlayPaths = recordrelations.CompleteReader(deps.readOverlayPaths)
	}
	if deps.Findings != nil {
		target.SharedFindings = recordrelations.CompleteReader(deps.readSharedFindings)
	}
	if deps.Reviews != nil {
		target.ReviewRuns = recordrelations.CompleteReader(deps.readReviewRuns)
		target.ReviewAssignments = recordrelations.CompleteReader(deps.readReviewAssignments)
		target.ReviewSubjects = recordrelations.CompleteReader(deps.readReviewSubjects)
	}
	if deps.Costs != nil {
		target.Costs = recordrelations.CompleteReader(deps.readCosts)
		target.CostPricing = recordrelations.CompleteReader(deps.readCostPricing)
	}
	if deps.WorkflowResolver != nil || deps.WorkflowDrafts != nil || deps.WorkflowTemplates != nil {
		target.Workflows = recordrelations.CompleteReader(deps.readWorkflows)
	}
	if deps.WorkflowRuns != nil {
		target.WorkflowRunDetails = recordrelations.CompleteReader(deps.readWorkflowRunDetails)
		target.WorkflowPhases = recordrelations.CompleteReader(deps.readWorkflowPhases)
	}
	if deps.Secrets != nil {
		target.Secrets = recordrelations.CompleteReader(deps.readSecrets)
	}
	if deps.GitWorktree != nil {
		target.GitWorktree = recordrelations.CompleteReader(deps.readGitWorktree)
	}
}

func (d Deps) effectiveRootSession() string {
	if s := strings.TrimSpace(d.RootSessionID); s != "" {
		return s
	}
	return strings.TrimSpace(d.SessionID)
}

func (d Deps) readerSession() string {
	if s := strings.TrimSpace(d.SessionID); s != "" {
		return s
	}
	return d.effectiveRootSession()
}

func (d Deps) selfParentSession() string {
	if s := strings.TrimSpace(d.ParentSessionID); s != "" {
		return s
	}
	return d.effectiveRootSession()
}

func (d Deps) selfActor() workerrecords.Actor {
	id := d.readerSession()
	return workerrecords.Actor{SessionID: id, Role: workerrecords.RoleWorker, PrincipalID: id}
}

func (d Deps) coordinatorActor() workerrecords.Actor {
	id := d.readerSession()
	return workerrecords.Actor{SessionID: id, Role: workerrecords.RoleCoordinator, PrincipalID: id}
}

func strPtr(s string) *string {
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
