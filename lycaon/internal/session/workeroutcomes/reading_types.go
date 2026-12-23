package workeroutcomes

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// ReadUnknownKind classifies why a parent worker reading is unknown rather than
// satisfied or idle.
type ReadUnknownKind string

const (
	ReadUnknownNone                ReadUnknownKind = ""
	ReadUnknownMissingDependencies ReadUnknownKind = "missing_dependencies"
	ReadUnknownReadFailed          ReadUnknownKind = "read_failed"
	ReadUnknownRecoveryRequired    ReadUnknownKind = "recovery_required"
)

// ReadUnknownError is returned whenever a worker-enabled parent session cannot
// produce a complete, trustworthy worker reading. Callers must treat this as
// unknown and never as satisfied or idle.
type ReadUnknownError struct {
	Kind      ReadUnknownKind
	ProjectID string
	SessionID string
	WorkerID  string
	Detail    string
	Err       error
}

func (e *ReadUnknownError) Error() string {
	if e == nil {
		return ""
	}
	base := fmt.Sprintf("worker reading unknown (%s)", e.Kind)
	if e.Detail != "" {
		base += ": " + e.Detail
	}
	if e.Err != nil {
		base += ": " + e.Err.Error()
	}
	return base
}

func (e *ReadUnknownError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// IsReadUnknown reports whether err is a typed ReadUnknownError.
func IsReadUnknown(err error) (*ReadUnknownError, bool) {
	var target *ReadUnknownError
	if errors.As(err, &target) && target != nil {
		return target, true
	}
	return nil, false
}

// WorkerRoundKey uniquely identifies a worker's current round under a
// coordinator parent session.
type WorkerRoundKey struct {
	ProjectID            string
	CoordinatorSessionID string
	WorkerID             string
	WorkerName           string
	Ordinal              int64
	JobID                string
}

// OverlayDisposition names the disposition of a worker's isolated overlay.
type OverlayDisposition string

const (
	OverlayNone     OverlayDisposition = ""
	OverlayPending  OverlayDisposition = "pending"
	OverlayLanded   OverlayDisposition = "landed"
	OverlayRejected OverlayDisposition = "rejected"
	OverlayShelved  OverlayDisposition = "shelved"
)

// ProducerDisposition describes one prerequisite producer of a held worker.
type ProducerDisposition struct {
	WorkerID   string
	WorkerName string
	JobID      string
	State      workerstate.State
	JobStatus  api.WorkerStatus
	Ready      bool
	Active     bool
	Blocked    bool
}

// PrerequisiteState captures why a worker is held on prerequisites and whether
// any producer still owns forward progress.
type PrerequisiteState struct {
	Held              bool
	Producers         []ProducerDisposition
	HasActiveProducer bool
	ActionableFailure bool
}

// WorkerReading is the derived state of one worker (latest round plus any
// outstanding older deliveries or unresolved overlays).
type WorkerReading struct {
	Key                 WorkerRoundKey
	ChildSessionID      string
	AgentType           string
	ScopeMode           api.TaskScopeMode
	Isolated            bool
	Role                workerstate.Role
	State               workerstate.State
	Reason              workerstate.Reason
	Ops                 []workerstate.Operation
	JobStatus           api.WorkerStatus
	OutcomeStatus       string
	ResultID            string
	LatestResultJobID   string
	LatestResultOrdinal int64
	Accounted           bool
	Unaccounted         bool
	UnaccountedJobs     []string
	DeliveryOutstanding bool
	PendingDeliveryJobs []string
	Overlay             OverlayDisposition
	PendingOverlayJobs  []string
	Prerequisite        PrerequisiteState
	DecisionPending     bool
	ApprovalWait        bool
	Parked              bool
	Queued              bool
	RecoveryRequired    bool
	Reusable            bool
	Closed              bool
	Planned             bool
	// Need is what the latest round asks of the coordinator.
	Need CoordinatorNeed
	// job is retained internally for capacity projection compatibility.
	job *api.WorkerTask
}

// ParentReading is the single parent-scoped reading of worker state shared by
// cycle checks, waits, watches, surface selection, workflow conditions, board,
// kicks, and continuation/settlement admission.
type ParentReading struct {
	ProjectID               string
	CoordinatorSessionID    string
	Generation              int64
	Known                   bool
	Unknown                 *ReadUnknownError
	Workers                 []WorkerReading
	PendingDeliveryJobs     []string
	NonTerminalDeliveryJobs []string
	PendingOverlayJobs      []string
}

// ErrTornWorkerRead indicates that concurrent mutations advanced the parent's
// durable generation on every bounded consistency attempt so no untorn
// snapshot could be observed.
var ErrTornWorkerRead = errors.New("parent worker generation changed during read")

// BoundedParentLedger exposes parent-scoped, unresolved-only queries so parent
// readings never hydrate unrelated parents' pending outcomes or historical
// completed jobs.
type BoundedParentLedger interface {
	ListPendingOutcomesForParent(ctx context.Context, projectID, parentSessionID string) ([]api.WorkerTask, error)
	ListPendingOverlaysForParent(ctx context.Context, projectID, parentSessionID string) ([]api.WorkerTask, error)
}

// ParentGenerationReader exposes the durable monotonic parent generation.
type ParentGenerationReader interface {
	ParentGeneration(ctx context.Context, parentSessionID string) (int64, error)
}

// ChildDecisions reads a child session's pending decision.
type ChildDecisions interface {
	Get(ctx context.Context, childSessionID string) (api.WorkerDecisionRequest, bool, error)
}

// WorkerReadiness reports whether a worker's lane or latest landing requires recovery.
type WorkerReadiness func(ctx context.Context, actor workerrecords.Actor, workerID string) (recovery bool, err error)

// WorkerFactsPort supplies the durable worker records, decision, approval, and
// recovery facts for parent-scoped reading without coupling workeroutcomes to
// workerops.
type WorkerFactsPort struct {
	Records      *workerrecords.Store
	Decisions    ChildDecisions
	Readiness    WorkerReadiness
	ApprovalWait func(ctx context.Context, childSessionID string) bool
	// RoundByJob overrides Records.RoundByJob when set (used by tests to inject lookup errors).
	RoundByJob func(ctx context.Context, jobID string) (workerrecords.Round, bool, error)
}

// ReadParentRequest configures one bounded, generation-consistent parent read.
type ReadParentRequest struct {
	ProjectID            string
	CoordinatorSessionID string
	// WorkerEnabled distinguishes a worker-enabled coordinator session (where
	// missing dependencies yield ReadUnknownMissingDependencies) from a known
	// session without worker support (which yields an empty Known reading).
	WorkerEnabled bool
	Ledger        CycleLedger
	BoundedLedger BoundedParentLedger
	Facts         WorkerFactsPort
	Generations   ParentGenerationReader
}
