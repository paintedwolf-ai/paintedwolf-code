package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/workercloseout"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/worker/taskbrief"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type WorkerRunContext struct {
	ProjectDir string
}

type WorkerExecutor interface {
	Execute(ctx context.Context, task api.WorkerTask, run WorkerRunContext) (api.WorkerResult, error)
	AbortWorkerRuntime(ctx context.Context, task api.WorkerTask) error
}

// AbortWorkerRuntime releases the child runtime, including parked processes.
func (e *LocalWorkerExecutor) AbortWorkerRuntime(ctx context.Context, task api.WorkerTask) error {
	if task.ChildSessionID == "" {
		return nil
	}
	if e.WorkerCancellations == nil {
		return fmt.Errorf("worker runtime stop is not configured")
	}
	return e.WorkerCancellations.StopRuntime(ctx, task.ChildSessionID)
}

type LocalWorkerExecutor struct {
	Sessions            WorkerExecutionSessions
	Prompts             WorkerPromptExecution
	Transcripts         workercloseout.WorkerSummaryResolver
	Cancellations       WorkerPromptCancellation
	Stops               WorkerStops
	WorkerCancellations WorkerCancellationRuntime
	ChildSessions       WorkerChildSessionBinder
	Workspace           WorkerProjectRoots
	Injects             *prompts.InjectRenderer
	TouchPaths          session.WorkerPhaseTouchPathsSource
	Reports             ChangeReportDeps
	Waits               *awaitstore.Store
	Questions           OpenQuestions
	Touches             interface{ BeginJob(string) }
	SettlementRounds    SettlementRoundReader
	Scratch             ScratchHandover
}

// SettlementRoundReader reports where a job's round comes from: whether it was
// admitted at settlement (an earlier round's next_round names this round) and by
// what, and whether its worker was assigned copied text.
type SettlementRoundReader interface {
	SettlementRoundStartedBy(ctx context.Context, jobID string) (api.WorkerRoundStartedBy, bool, error)
	TextCopied(ctx context.Context, jobID string) (bool, error)
}

type WorkerExecutionSessions interface {
	SpawnChild(context.Context, string, api.SpawnChildRequest) (*api.Session, error)
	workercloseout.WorkerSummaryFinalizeBounds
	SessionByID(ctx context.Context, id string) (*api.Session, error)
	// WorkerRequestReader projects the worker child's first request.
	WorkerRequestReader(ctx context.Context, parentID, childSessionID, agentType string) (prompts.Reader, error)
}

// OpenQuestions reads the question a job's worker still waits to have answered.
type OpenQuestions interface {
	GetByJob(ctx context.Context, jobID string) (api.WorkerDecisionRequest, bool, error)
}

// WorkerStops reads the coordinator's stop that a child session's round has yet
// to close out for.
type WorkerStops interface {
	RequestedStop(ctx context.Context, childSessionID string) (reason string, requested bool, err error)
}
type WorkerPromptCancellation interface{ Cancel(string) }

type WorkerPromptExecution interface {
	Prompt(context.Context, string, string) (*promptresult.Result, error)
	PromptWorker(context.Context, string, string, string) (*promptresult.Result, error)
	PromptWorkerContinuation(context.Context, string, string, string) (*promptresult.Result, error)
	workercloseout.HostTurnRunner
	PromptWorkerResume(context.Context, string, string, string, awaitstore.Condition, func() error) (*promptresult.Result, error)
}

type WorkerProjectRoots interface {
	ProjectRoots(context.Context, string) ([]projectroot.RootRef, error)
}

// WorkerChildSessionBinder records the child session associated with a worker job.
type WorkerChildSessionBinder interface {
	SetChildSessionID(ctx context.Context, jobID, childSessionID string) error
}

var workerExecLog = observability.LazyComponent("worker_executor")

func NewLocalWorkerExecutor(sessions WorkerExecutionSessions, childSessions WorkerChildSessionBinder, workspace WorkerProjectRoots, prompts WorkerPromptExecution, transcripts workercloseout.WorkerSummaryResolver, cancellation WorkerPromptCancellation, stops WorkerStops, workerCancellations WorkerCancellationRuntime) *LocalWorkerExecutor {
	return &LocalWorkerExecutor{Sessions: sessions, Prompts: prompts, Transcripts: transcripts, Cancellations: cancellation, Stops: stops, WorkerCancellations: workerCancellations, ChildSessions: childSessions, Workspace: workspace}
}

func (e *LocalWorkerExecutor) SetPromptInjects(renderer *prompts.InjectRenderer) {
	if e != nil {
		e.Injects = renderer
	}
}

func (e *LocalWorkerExecutor) SetPhaseTouchPaths(src session.WorkerPhaseTouchPathsSource) {
	if e != nil {
		e.TouchPaths = src
	}
}

var parkedResult = api.WorkerResult{Status: string(api.WorkerStatusWaiting), Response: "parked"}

// isWaiting reports whether the job's session waits on something.
func (e *LocalWorkerExecutor) isWaiting(ctx context.Context, jobID, sessionID string) (bool, error) {
	if e.Waits == nil || sessionID == "" {
		return false, nil
	}
	lease, armed, err := e.Waits.ForSession(ctx, sessionID)
	return armed && lease.WorkerJobID == jobID, err
}

func (e *LocalWorkerExecutor) Execute(ctx context.Context, task api.WorkerTask, run WorkerRunContext) (api.WorkerResult, error) {
	if e.Sessions == nil {
		return api.WorkerResult{}, &PermanentExecutionError{Err: errors.New("session manager not configured")}
	}
	if e.ChildSessions == nil {
		return api.WorkerResult{}, &PermanentExecutionError{Err: errors.New("worker child-session binder not configured")}
	}
	if strings.TrimSpace(task.ID) == "" {
		return api.WorkerResult{}, &PermanentExecutionError{Err: errors.New("worker task missing id")}
	}
	parentID := strings.TrimSpace(task.ParentSessionID)
	if parentID == "" {
		return api.WorkerResult{}, &PermanentExecutionError{Err: errors.New("worker task missing parent_session_id")}
	}

	agentType := strings.TrimSpace(task.AgentType)
	if agentType == "" {
		return api.WorkerResult{}, &PermanentExecutionError{Err: errors.New("worker task missing agent_type")}
	}
	// An attempt that ended before its job was parked leaves the wait open.
	if parked, err := e.isWaiting(ctx, task.ID, task.ChildSessionID); err != nil || parked {
		return parkedResult, err
	}
	preambleReader, err := e.Sessions.WorkerRequestReader(workercontext.WithJob(ctx, task.ID), parentID, task.ChildSessionID, agentType)
	if err != nil {
		return api.WorkerResult{}, fmt.Errorf("worker task preamble reader: %w", err)
	}
	startedBy, isContinuation, err := e.settlementRoundStartedBy(ctx, task.ID)
	if err != nil {
		return api.WorkerResult{}, fmt.Errorf("worker settlement round lookup: %w", err)
	}
	var prompt string
	if isContinuation {
		rendered, err := RenderWorkerContinuationEntry(ctx, e.Injects, preambleReader, parentID, startedBy)
		if err != nil {
			return api.WorkerResult{}, fmt.Errorf("worker continuation entry: %w", err)
		}
		prompt = rendered
	} else {
		prompt = guidance.StripHostBlocks(task.Prompt)
		if prompt == "" {
			return api.WorkerResult{}, &PermanentExecutionError{Err: errors.New("worker task missing prompt")}
		}
		var touchPaths []string
		if e.TouchPaths != nil {
			var err error
			touchPaths, err = e.TouchPaths.PhaseTouchPaths(ctx, parentID)
			if err != nil {
				return api.WorkerResult{}, fmt.Errorf("worker task phase touch paths: %w", err)
			}
		}
		builtPrompt, err := taskbrief.BuildPrompt(ctx, e.Injects, preambleReader, parentID, run.ProjectDir, touchPaths, task.Scope, prompt)
		if err != nil {
			return api.WorkerResult{}, fmt.Errorf("worker task preamble: %w", err)
		}
		prompt = builtPrompt
	}

	child, reused, err := e.resolveChildSession(ctx, task, parentID, agentType, prompt)
	if err != nil {
		return api.WorkerResult{}, err
	}
	if !reused {
		if err := e.deliverHandover(ctx, task, child.ID); err != nil {
			return api.WorkerResult{}, err
		}
	}
	if err := e.ChildSessions.SetChildSessionID(ctx, task.ID, child.ID); err != nil {
		return api.WorkerResult{}, fmt.Errorf("persist worker child session: %w", err)
	}
	stopCancelWatch := watchWorkerPromptCancel(ctx, e.Cancellations, child.ID)
	defer stopCancelWatch()

	finalizeOpts, err := e.workerFinalizeOpts(ctx, task, child, run.ProjectDir)
	if err != nil {
		return api.WorkerResult{}, err
	}
	// A job claimed again whose report was accepted needs no turn. It only settles.
	delivered := false
	if reused {
		if _, delivered, err = finalizeOpts.Deliveries.Get(ctx, task.ID); err != nil {
			return api.WorkerResult{}, err
		}
	}

	var turn *promptresult.Result
	var waitLeaseID string
	var condition awaitstore.Condition
	var resumedWait bool
	if e.Waits != nil {
		waitLeaseID, condition, resumedWait, err = e.Waits.PendingWorkerResume(ctx, task.ID)
	}
	if err != nil {
		return api.WorkerResult{}, err
	}
	if delivered {
		// Its wait, if it has one, ends with the job.
	} else if resumedWait {
		turn, err = e.Prompts.PromptWorkerResume(ctx, child.ID, task.ID, waitLeaseID, condition, func() error {
			return e.Waits.MarkResumeDelivered(ctx, waitLeaseID)
		})
	} else {
		if task.Attempt <= 1 && e.Touches != nil {
			e.Touches.BeginJob(task.ID)
		}
		assignment, settles := "", false
		if reused {
			assignment, settles, err = e.resumeReusedChild(ctx, child.ID, task.ID, prompt)
			if err != nil {
				return api.WorkerResult{}, err
			}
		}
		switch {
		case settles:
		case isContinuation:
			turn, err = e.Prompts.PromptWorkerContinuation(ctx, child.ID, task.ID, assignment)
		default:
			turn, err = e.Prompts.PromptWorker(ctx, child.ID, task.ID, assignment)
		}
	}
	if err != nil {
		return api.WorkerResult{}, err
	}
	if !delivered {
		if parked, err := e.isWaiting(ctx, task.ID, child.ID); err != nil || parked {
			return parkedResult, err
		}
	}

	finalizeOpts.Reach = turn.RequestReach()
	finalizeOpts.SpendLimitReached = turn != nil && turn.Outcome == promptresult.OutcomeSpendLimit
	reason, stopped, err := e.Stops.RequestedStop(ctx, child.ID)
	if err != nil {
		return api.WorkerResult{}, err
	}
	if stopped {
		return e.completeGracefulStop(ctx, task, child, reason, finalizeOpts)
	}

	outcome, err := workercloseout.FinalizeWorkerSummaryForChild(ctx, e.Transcripts, e.Prompts, child.ID, agentType, finalizeOpts)
	if err != nil {
		return api.WorkerResult{}, err
	}
	workerExecLog.Info("worker summary resolved",
		"job_id", task.ID,
		"agent_type", agentType,
		"status", outcome.Status,
		"provenance", outcome.Provenance,
		"hint_code", outcome.HintCode,
		"summary_len", len(strings.TrimSpace(outcome.Summary)),
	)
	return api.WorkerResult{
		Summary:          outcome.Summary,
		CompletionReport: workercompletion.ReportWire(outcome.Report),
		Response:         "completed",
		Status:           outcome.Status,
		HintCode:         outcome.HintCode,
		Provenance:       outcome.Provenance,
		PolicyFeedback:   outcome.PolicyFeedback,
		Grounding:        outcome.Grounding,
		ReportEvaluated:  outcome.ReportEvaluated,
	}, nil
}

func (e *LocalWorkerExecutor) settlementRoundStartedBy(ctx context.Context, jobID string) (api.WorkerRoundStartedBy, bool, error) {
	if e.SettlementRounds == nil {
		return "", false, nil
	}
	return e.SettlementRounds.SettlementRoundStartedBy(ctx, jobID)
}

// resumeReusedChild reads what a job claimed again still needs. A job whose
// question is still open needs no turn: settles is true.
//
// Retries reuse the job's persisted assignment or continuation entry, found by its declared kind.
// A row released builds wrote carries no kind and reads as an ordinary user
// row, which never stands in for the assignment: the host sends the job's own
// assignment again rather than trust an undeclared row.
func (e *LocalWorkerExecutor) resumeReusedChild(ctx context.Context, childID, jobID, prompt string) (assignment string, settles bool, err error) {
	messages, err := e.Transcripts.GetWorkerJobMessages(ctx, childID, jobID)
	if err != nil {
		return "", false, fmt.Errorf("read worker job history: %w", err)
	}
	if e.Questions != nil {
		if _, asked, err := e.Questions.GetByJob(ctx, jobID); err != nil || asked {
			return "", asked, err
		}
	}
	for _, message := range messages {
		if message.Kind == api.MessageKindWorkerAssignment || message.Kind == api.MessageKindWorkerContinuation {
			return "", false, nil
		}
	}
	return prompt, false, nil
}

func (e *LocalWorkerExecutor) workerFinalizeOpts(
	ctx context.Context,
	task api.WorkerTask,
	child *api.Session,
	projectDir string,
) (workercloseout.WorkerSummaryFinalizeOpts, error) {
	opts, err := e.Sessions.WorkerSummaryFinalizeOpts(ctx, child)
	if err != nil {
		return opts, err
	}
	opts.AgentType = strings.TrimSpace(task.AgentType)
	opts.WorkerJobID = strings.TrimSpace(task.ID)
	opts.ProjectDir = strings.TrimSpace(projectDir)
	opts.ActiveRootID = strings.TrimSpace(child.WorkspaceRootID)
	if strings.TrimSpace(task.ProjectID) != "" && e.Workspace != nil {
		opts.ProjectRoots, err = e.Workspace.ProjectRoots(ctx, task.ProjectID)
		if err != nil {
			return opts, err
		}
	}
	return opts, nil
}

func watchWorkerPromptCancel(ctx context.Context, cancellation WorkerPromptCancellation, sessionID string) func() {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		cancellation.Cancel(sessionID)
		close(done)
	})
	return func() {
		if !stop() {
			<-done
		}
	}
}

func (e *LocalWorkerExecutor) resolveChildSession(
	ctx context.Context,
	task api.WorkerTask,
	parentID, agentType, prompt string,
) (*api.Session, bool, error) {
	childID := strings.TrimSpace(task.ChildSessionID)
	if childID != "" {
		child, err := e.Sessions.SessionByID(ctx, childID)
		if err != nil {
			return nil, false, err
		}
		if child == nil {
			return nil, false, fmt.Errorf("child session %s not found", childID)
		}
		if strings.TrimSpace(child.ParentSessionID) != parentID {
			return nil, false, fmt.Errorf("child session %s does not belong to parent %s", childID, parentID)
		}
		workerExecLog.Debug("worker reusing child session",
			"job_id", task.ID,
			"parent_session_id", parentID,
			"child_session_id", child.ID,
			"agent_type", agentType,
		)
		return child, true, nil
	}
	copied := false
	if e.SettlementRounds != nil {
		var err error
		if copied, err = e.SettlementRounds.TextCopied(ctx, task.ID); err != nil {
			return nil, false, fmt.Errorf("read the origin of the assignment: %w", err)
		}
	}
	child, err := e.Sessions.SpawnChild(ctx, parentID, api.SpawnChildRequest{
		AgentType:   agentType,
		Prompt:      prompt,
		Files:       task.Files,
		WorkerJobID: task.ID,
		Copied:      copied,
	})
	if err != nil {
		return nil, false, err
	}
	if child == nil {
		return nil, false, fmt.Errorf("spawn child returned no session")
	}
	workerExecLog.Debug("worker child session spawned",
		"job_id", task.ID,
		"parent_session_id", parentID,
		"child_session_id", child.ID,
		"agent_type", agentType,
	)
	return child, false, nil
}

// RunContextForTask builds local project binding from a claimed task.
func RunContextForTask(task api.WorkerTask, fallbackPath string) WorkerRunContext {
	dir := task.PrimaryRootPath()
	if dir == "" {
		dir = strings.TrimSpace(fallbackPath)
	}
	return WorkerRunContext{ProjectDir: dir}
}

func DefaultExecutionTarget(cfg WorkersConfig) api.ExecutionTarget {
	switch strings.TrimSpace(cfg.Executor.DefaultExecutionTarget) {
	case string(api.ExecutionTargetRunner):
		return api.ExecutionTargetRunner
	default:
		return api.ExecutionTargetLocal
	}
}

// ApplyEnqueueDefaults validates and fills queue-provided task fields.
func ApplyEnqueueDefaults(task *api.WorkerTask, scope project.ProjectScope, cfg WorkersConfig) error {
	if task == nil {
		return fmt.Errorf("task required")
	}
	if err := normalizeWorkerInstructions(task, false); err != nil {
		return err
	}
	if strings.TrimSpace(scope.ProjectID) == "" {
		return fmt.Errorf("project_id required")
	}
	if strings.TrimSpace(task.AgentType) == "" {
		return fmt.Errorf("agent_type required")
	}
	if strings.TrimSpace(task.ProjectID) == "" {
		task.ProjectID = scope.ProjectID
	}
	if strings.TrimSpace(task.WorkspaceRootID) == "" && strings.TrimSpace(scope.WorkspaceRootID) != "" {
		task.WorkspaceRootID = scope.WorkspaceRootID
	}
	if strings.TrimSpace(task.WorkspacePath) == "" && strings.TrimSpace(scope.WorkspacePath) != "" {
		task.WorkspacePath = scope.WorkspacePath
	}
	if len(task.WorkspaceRoots) == 0 && len(scope.Roots) > 0 {
		roots, err := workerWorkspaceRoots(projectroot.WithPrimary(scope.Roots, task.WorkspaceRootID))
		if err != nil {
			return fmt.Errorf("workspace roots: %w", err)
		}
		task.WorkspaceRoots = roots
	}
	hasRoots := scope.HasRoots || len(task.WorkspaceRoots) > 0 || strings.TrimSpace(scope.WorkspacePath) != "" || strings.TrimSpace(task.WorkspacePath) != ""
	if task.EffectiveScope().IsWrite() && !hasRoots {
		return fmt.Errorf("write scope requires project roots")
	}
	if task.ExecutionTarget == "" {
		task.ExecutionTarget = DefaultExecutionTarget(cfg)
	}
	if task.ExecutionTarget == api.ExecutionTargetRunner && strings.TrimSpace(task.RunnerID) == "" {
		return fmt.Errorf("runner_id required when execution_target=runner")
	}
	if task.EffectiveScope().IsWrite() && strings.TrimSpace(task.OverlayID) == "" && strings.TrimSpace(task.ID) != "" {
		task.OverlayID = task.ID
	}
	return nil
}

func normalizeWorkerInstructions(task *api.WorkerTask, allowEmptyPrompt bool) error {
	task.Prompt = strings.TrimSpace(task.Prompt)
	if task.Prompt == "" && !allowEmptyPrompt {
		return fmt.Errorf("worker prompt required")
	}
	task.Brief = strings.TrimSpace(task.Brief)
	if task.Brief == "" {
		return fmt.Errorf("worker brief required")
	}
	files, err := workerrecords.TextList(task.Files)
	if err != nil {
		return fmt.Errorf("worker files: %w", err)
	}
	task.Files = files
	return nil
}
