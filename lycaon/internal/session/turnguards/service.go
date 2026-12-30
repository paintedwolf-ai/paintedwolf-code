package turnguards

import (
	"context"
	"errors"
	"log/slog"

	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/repoinfo"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/batchcontrol"
	"github.com/lycaon/lycaon/internal/session/closeouts"
	sessionlimits "github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
	"github.com/lycaon/lycaon/internal/session/policyfeedback"
	"github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/internal/session/progressclosure"
	sessionverification "github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/session/workflowfacts"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/pkg/api"
)

type Sessions interface {
	Get(context.Context, string) (*api.Session, error)
}
type Progress interface {
	Snapshot(context.Context, string) (progress.Snapshot, error)
}
type State interface {
	ForSession(context.Context, *api.Session) surface.ImplementSessionState
	ForSessionWithReading(context.Context, *api.Session) workeroutcomes.SessionReading
}
type Decisions interface {
	DecisionPending(context.Context, string) bool
}
type Surface interface{ PromptTurnSurfaceID(string) string }
type Workspace interface {
	ActivePath(context.Context, *api.Session) (string, error)
	SettingsPath(context.Context, *api.Session) string
	RootCount(context.Context, *api.Session) int
	SettingsRoots(context.Context, *api.Session) []string
	DatabaseFrame(context.Context, *api.Session, string) (*workspace.Frame, error)
}
type WorkflowDomains struct {
	Ambient WorkflowAmbient
	Policy  WorkflowPolicy
	Runs    WorkflowRuns
}
type WorkflowPolicy interface {
	PolicySnapshot(context.Context, string) (toolpolicy.WorkflowSnapshot, error)
	ActiveCloseoutGateState(ctx context.Context, sessionID string) (workflowfacts.WorkflowCloseoutGateState, error)
	AssertSessionCompletion(context.Context, string) error
	ActiveManifest(ctx context.Context, sessionID string) (workflowfacts.ActiveWorkflowManifest, bool)
	ReportPhase(ctx context.Context, sessionID string) (workflowfacts.ReportPhase, error)
	PendingObligations(ctx context.Context, sessionID string) (workflowfacts.PendingObligations, error)
	ActivePhaseHasReviewLoop(ctx context.Context, sessionID string) bool
	ActiveReviewVerdictPending(ctx context.Context, sessionID string) (bool, error)
	ScaffoldVarsForSession(ctx context.Context, sessionID string) (map[string]any, error)
}
type WorkflowAmbient interface {
	ParallelTaskMaxReadWorkers(ctx context.Context, sessionID string) int
	ParallelTaskMaxWorkers(ctx context.Context, sessionID string) int
	ParallelTaskMaxWriteWorkers(ctx context.Context, sessionID string) int
}
type WorkflowRuns interface {
	ActiveBySession(context.Context, string) (*api.WorkflowRun, error)
}
type PlanCloseoutChecker interface {
	CheckSessionCloseout(ctx context.Context, sessionID, workspacePath string) (workerplan.CloseoutVerdict, error)
}

type Service struct {
	PythonSource        func(context.Context, *api.Session) toolcontract.PythonSource
	RecordTopology      func(context.Context, *api.Session) (recordrelations.Topology, error)
	store               Sessions
	progress            Progress
	closeouts           *closeouts.Service
	ToolPolicy          *policyfacts.Service
	Verification        *sessionverification.Service
	Feedback            *policyfeedback.Service
	state               State
	decisions           Decisions
	Workspace           Workspace
	Batch               *batchcontrol.Service
	ProgressClosure     *progressclosure.Service
	surface             Surface
	workflows           *WorkflowDomains
	workspaceCheck      workercompletion.WorkspaceChangeChecker
	repoProvider        repoinfo.Provider
	toolLister          tools.ToolProfileLister
	rules               toolpolicy.RuleEvaluator
	Profiles            *profiles.Service
	Limits              *sessionlimits.Service
	toolRejectFormatter *guidance.ToolRejectFormatter
	profileRuntimeRules *toolpolicy.ProfileRuntimeRules
	Rejects             *guidance.StaticRejectFormatter
	coordinatorFrame    inject.CoordinatorTurnFrameSource
	workerQueue         workeroutcomes.CycleLedger
	taskIdentities      workeradmission.TaskIdentityResolver
	checkAskInstruction func(context.Context, string, map[string]any) error
	latestResultJob     LatestResultJobs
	resultJob           ResultJobs
	jobNames            JobNames
	planCloseout        PlanCloseoutChecker
}

func New(store Sessions, policy *policyfacts.Service, verification *sessionverification.Service, feedback *policyfeedback.Service, state State, decisions Decisions, workspace Workspace, batch *batchcontrol.Service, closure *progressclosure.Service, closeouts *closeouts.Service, profiles *profiles.Service, limits *sessionlimits.Service) *Service {
	return &Service{store: store, ToolPolicy: policy, Verification: verification, Feedback: feedback, state: state, decisions: decisions, Workspace: workspace, Batch: batch, ProgressClosure: closure, closeouts: closeouts, Profiles: profiles, Limits: limits}
}
func (m *Service) SetSurface(surface Surface)                    { m.surface = surface }
func (m *Service) SetWorkflow(workflow *WorkflowDomains)         { m.workflows = workflow }
func (m *Service) SetPlanCloseout(checker PlanCloseoutChecker)   { m.planCloseout = checker }
func (m *Service) SetWorkers(workers workeroutcomes.CycleLedger) { m.workerQueue = workers }
func (m *Service) SetProgress(progress Progress)                 { m.progress = progress }
func (m *Service) SetWorkspaceCheck(check workercompletion.WorkspaceChangeChecker) {
	m.workspaceCheck = check
}
func (m *Service) SetRepoProvider(provider repoinfo.Provider)     { m.repoProvider = provider }
func (m *Service) SetToolMetadata(lister tools.ToolProfileLister) { m.toolLister = lister }

// ProgramReach freezes a model turn's native programs.
func (m *Service) ProgramReach(ctx context.Context, profileID, surfaceID string) toolreach.Programs {
	source, ok := m.toolLister.(interface {
		ProgramReach(context.Context, platform.ToolFilter) (toolreach.Programs, error)
	})
	if !ok {
		return nil
	}
	filter, err := m.programFilter(ctx, profileID, surfaceID)
	if err != nil {
		return nil
	}
	programs, err := source.ProgramReach(ctx, filter)
	if err != nil {
		return nil
	}
	return programs
}

// ProgramTable freezes a model turn's native programs and effect modes. A
// failure reaches none: no answer is no evidence that a program can run.
func (m *Service) ProgramTable(ctx context.Context, profileID, surfaceID string) *toolreach.ProgramTable {
	source, ok := m.toolLister.(interface {
		ProgramTable(context.Context, platform.ToolFilter) (*toolreach.ProgramTable, error)
	})
	if !ok {
		return toolreach.TableFromPrograms(m.ProgramReach(ctx, profileID, surfaceID))
	}
	filter, err := m.programFilter(ctx, profileID, surfaceID)
	if err != nil {
		return nil
	}
	table, err := source.ProgramTable(ctx, filter)
	if err != nil {
		return nil
	}
	return table
}

// programFilter names the turn of the session in ctx, when there is one.
func (m *Service) programFilter(ctx context.Context, profileID, surfaceID string) (platform.ToolFilter, error) {
	filter := platform.ToolFilter{ProfileID: profileID, SurfaceID: surfaceID}
	sessionID := sandbox.SessionIDFromContext(ctx)
	if sessionID == "" {
		return filter, nil
	}
	sess, err := m.store.Get(ctx, sessionID)
	if err != nil {
		return filter, err
	}
	filter.ProjectID = sess.ProjectID
	filter.Rootless = m.Workspace.RootCount(ctx, sess) == 0
	if filter.ProjectDir, err = m.Workspace.ActivePath(ctx, sess); err != nil {
		return filter, err
	}
	if filter.RecordTopology, err = m.RecordTopology(ctx, sess); err != nil {
		return filter, err
	}
	databases, err := m.Workspace.DatabaseFrame(ctx, sess, profileID)
	if err != nil && !errors.Is(err, workspace.ErrUnavailable) {
		slog.WarnContext(ctx, "session databases not read for the program table", "session_id", sess.ID, "error", err)
	}
	filter.RecordsDatabase = databases.RecordsOperand()
	return filter, nil
}

func (m *Service) SetRules(rules toolpolicy.RuleEvaluator) { m.rules = rules }
func (m *Service) SetRejects(formatter *guidance.StaticRejectFormatter, toolFormatter *guidance.ToolRejectFormatter) {
	m.Rejects = formatter
	m.toolRejectFormatter = toolFormatter
}
func (m *Service) SetRuntimeRules(rules *toolpolicy.ProfileRuntimeRules) {
	m.profileRuntimeRules = rules
}
func (m *Service) SetFrame(frame inject.CoordinatorTurnFrameSource) { m.coordinatorFrame = frame }
func (m *Service) Policy() toolpolicy.Engine                        { return toolpolicy.NewEngine(m.PolicyDependencies()) }
