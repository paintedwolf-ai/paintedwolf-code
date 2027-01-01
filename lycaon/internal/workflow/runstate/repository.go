package runstate

import (
	"context"
	"database/sql"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/pkg/api"
)

// Repository binds the actual persistence domains used by workflow services.
type Repository struct {
	Assignments  AssignmentsRepository
	Runs         RunsRepository
	State        StateRepository
	Starts       StartsRepository
	Commands     CommandsRepository
	Blueprints   BlueprintsRepository
	Teardowns    TeardownsRepository
	Verdicts     VerdictsRepository
	Transactions TransactionsRepository
}

type RunsRepository interface {
	RunManifest(context.Context, string) (string, error)
	Get(ctx context.Context, id string) (*api.WorkflowRun, error)
	ActiveBySession(ctx context.Context, sessionID string) (*api.WorkflowRun, error)
	ActiveStateBySession(ctx context.Context, sessionID string) (*api.WorkflowRun, map[string]any, error)
	ActiveByProjectForBlueprint(ctx context.Context, projectID, blueprintPath string) (*api.WorkflowRun, error)
	ListBySession(ctx context.Context, sessionID string, limit int, statusFilter []api.WorkflowRunStatus) ([]api.WorkflowRun, error)
	ListRunning(ctx context.Context) ([]api.WorkflowRun, error)
	ListPausedOnChild(ctx context.Context) ([]api.WorkflowRun, error)
	ListPausedHoldingWorkers(ctx context.Context) ([]api.WorkflowRun, error)
	HoldsWorkers(ctx context.Context, workflowRunID string) (bool, error)
	ListPageBySession(ctx context.Context, sessionID string, limit int, statusFilter []string, cursor string) (api.WorkflowRunPage, error)
	LatestChildByParentRunID(ctx context.Context, parentRunID string) (*api.WorkflowRun, error)
	GetScaffoldVars(ctx context.Context, workflowRunID string) (map[string]any, error)
}

type StateRepository interface {
	UpdateVars(ctx context.Context, run *api.WorkflowRun, projectDir string, vars map[string]any) error
	ActiveVarsTx(ctx context.Context, tx *sql.Tx, sessionID string) (*api.WorkflowRun, map[string]any, error)
	UpdateVarsTx(ctx context.Context, tx *sql.Tx, run *api.WorkflowRun, vars map[string]any) error
	AcknowledgeWake(ctx context.Context, run *api.WorkflowRun, vars map[string]any) error
	UpdateTopologyVars(ctx context.Context, run *api.WorkflowRun, projectDir string, vars map[string]any, outputs map[string]string, workerIDs map[string][]string, designForkCriterion string) error
}

type StartsRepository interface {
	StartChild(ctx context.Context, parent, child *api.WorkflowRun, mutation ChildStartMutation) error
	ReplayStart(ctx context.Context, operationID, sessionID, inputDigest string) (*api.WorkflowRun, bool, error)
	ActivateStart(ctx context.Context, operationID, inputDigest string, active, replacement *api.WorkflowRun, mutation StartMutation) ([]api.WorkflowRun, error)
}

type CommandsRepository interface {
	CancelActiveTree(ctx context.Context, target *api.WorkflowRun, reason string, posture api.SessionPosture, teardowns map[string]*TeardownIntent) ([]api.WorkflowRun, error)
	ReplayCommand(ctx context.Context, runID string, sourceRevision int64, kind, inputDigest string) (*api.WorkflowRun, bool, error)
	ReplayCommandOperation(ctx context.Context, operationID, kind, inputDigest string) (*api.WorkflowRun, bool, error)
	CommitCommand(ctx context.Context, run *api.WorkflowRun, mutation CommandMutation) error
	CommitCommandTx(ctx context.Context, tx *sql.Tx, run *api.WorkflowRun, mutation CommandMutation) error
	Announce()
}

type BlueprintsRepository interface {
	RelocateBlueprintPath(ctx context.Context, projectID, from, to string) (sessionIDs []string, err error)
	CommitBlueprintApproval(ctx context.Context, run *api.WorkflowRun, projectDir string, vars map[string]any, digest, channel string) error
	BlueprintApprovalMatches(ctx context.Context, projectID, path, runID string, revision int64, digest string) (bool, error)
}

type TeardownsRepository interface {
	PendingTeardowns(ctx context.Context) ([]TeardownIntent, error)
	CompleteTeardown(ctx context.Context, operationID string) error
	FailTeardown(ctx context.Context, operationID, detail string) error
}

type VerdictsRepository interface {
	ReadVerdictReceipts(context.Context, string) ([]VerdictReceipt, error)
	GetVerdictOperation(ctx context.Context, toolCallID string) (*VerdictOperation, bool, error)
	PrepareVerdictOperation(ctx context.Context, op VerdictOperation) (*VerdictOperation, bool, error)
	MarkVerdictEvidencePublished(ctx context.Context, toolCallID string) error
	PendingVerdictOperations(ctx context.Context) ([]VerdictOperation, error)
	CommitVerdictOperation(ctx context.Context, op VerdictOperation, run *api.WorkflowRun, projectDir string, vars map[string]any, outcome ReviewOutcome) error
	RecordVerdictTx(ctx context.Context, tx *sql.Tx, op VerdictOperation, run *api.WorkflowRun, projectDir string, vars map[string]any, outcome ReviewOutcome) (VerdictOperation, error)
	Announce()
	ResolveVerdictOperationDiverged(ctx context.Context, toolCallID, reason string) error
	RebaseVerdictOperation(ctx context.Context, toolCallID string, sourceRevision int64) error
}

type TransactionsRepository interface {
	MutationEventsOutboxed() bool
	SetEventOutbox(*eventoutbox.Outbox)
	SetWorkerRunnableNotifier(RunnableNotifier)
	SetSessionPersistence(Sessions, Transcript)
	SetAuthzRecorder(authzledger.TransactionalRecorder)
}

type Sessions interface {
	AdmitModeInTx(context.Context, *sql.Tx, string, *api.SessionMode, func(api.SessionMode) error) error
	Get(ctx context.Context, id string) (*api.Session, error)
	SetPostureTx(ctx context.Context, tx *sql.Tx, sessionID string, posture api.SessionPosture) error
}

type Transcript interface {
	AppendMessagesTx(ctx context.Context, tx *sql.Tx, id string, msgs ...api.Message) error
}

type RunnableNotifier interface{ NotifyRunnable() }

type AssignmentsRepository interface {
	RecordReviewBindingTx(context.Context, *sql.Tx, reviewcoverage.Reservation) error
	ReviewBinding(context.Context, string) (*reviewcoverage.Binding, error)
	ReviewBindings(context.Context, string, string, string, int) ([]reviewcoverage.Binding, error)
	ReviewInputRevision(context.Context, string) (int64, error)
}
