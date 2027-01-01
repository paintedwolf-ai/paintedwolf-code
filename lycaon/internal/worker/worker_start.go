package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerStarts starts workers for a coordinator. Prepare decides everything
// about a start; Start records what was prepared in one transaction, so a
// refused start leaves no worker, no job and no taken name.
type WorkerStarts struct {
	deps     TaskToolDeps
	identity workeradmission.TaskIdentityResolver
	// scratch copies what a start names in the coordinator's scratch, and
	// reviewers names the workers that get nothing from there.
	scratch   ScratchHandover
	reviewers LoopReviewers
}

// StartRequest is one coordinator's request for a worker.
type StartRequest struct {
	args   map[string]any
	tctx   tools.ToolContext
	digest string
	// row is the request's place in its call when the call is a command, which
	// can start several workers.
	row string
	// workerID names the worker to create, and resultsAhead how many unhandled
	// results it may deliver. Empty and nil leave both to the records.
	workerID     string
	resultsAhead *int64
}

func newStartRequest(args map[string]any, tctx tools.ToolContext) (StartRequest, error) {
	digest, err := taskToolArgsDigest(args, tctx)
	return StartRequest{args: args, tctx: tctx, digest: digest}, err
}

// PreparedStart is a start that nothing has to be worked out for any more.
type PreparedStart struct {
	Task api.WorkerTask
	// Planned is the worker a plan already holds for this work. Without it, New
	// describes the worker to create.
	Planned *PlannedWorker
	New     workerrecords.WorkerSpec
	// Subject is the sealed result a reviewer reads.
	Subject *workerrecords.ReviewSubject
	// Review is what a workflow review task reviews.
	Review *reviewcoverage.Reservation
	// Handover lists what the worker gets copies of from the coordinator's scratch.
	Handover []scratch.HandoverEntry
	// Copied says that the assignment holds text the coordinator copied.
	Copied bool

	opID string
	// taken is the worker that already has the requested name. The transaction
	// decides, because a repeated call finds the worker it started itself.
	taken *workerstate.View
}

// actor is the coordinator that starts the worker.
func (p PreparedStart) actor() workerrecords.Actor {
	return sessionCoordinator(p.Task.ParentSessionID)
}

// PlannedWorker is a planned worker and what its start changes about it.
type PlannedWorker struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Charter replaces the planned charter when it differs.
	Charter      *api.WorkerTaskCharter `json:"charter,omitempty"`
	ResultsAhead *int64                 `json:"results_ahead,omitempty"`
}

func (p PreparedStart) op(part string) workerrecords.Op {
	return workerrecords.Op{ID: p.opID + ":" + part}
}

// StartedWorker is a worker with its first round on its job.
type StartedWorker struct {
	Task   api.WorkerTask
	Worker string
	// Reviewed is the state of the worker whose result is reviewed.
	Reviewed api.ResultWorkerState
}

// Replay returns the worker an earlier delivery of this request started.
func (s *WorkerStarts) Replay(ctx context.Context, req StartRequest) (StartedWorker, bool, error) {
	call := strings.TrimSpace(req.tctx.Identity.ToolCallID)
	if s.deps.TaskReceipt == nil || call == "" {
		return StartedWorker{}, false, nil
	}
	prior, err := s.deps.TaskReceipt(ctx, req.tctx.Identity.SessionID, call)
	if err != nil || prior == nil {
		return StartedWorker{}, false, err
	}
	if err := compareTaskReceipt(prior, api.WorkerTask{SourceCall: api.WorkerSourceCall{ID: call, ArgsDigest: req.digest}}); err != nil {
		return StartedWorker{}, false, err
	}
	started, err := s.alreadyStarted(ctx, coordinatorActor(req.tctx), *prior)
	return started, err == nil, err
}

func (s *WorkerStarts) alreadyStarted(ctx context.Context, actor workerrecords.Actor, task api.WorkerTask) (StartedWorker, error) {
	round, ok, err := s.deps.WorkerRecords.RoundByJob(ctx, task.ID)
	if err != nil {
		return StartedWorker{}, err
	}
	if !ok {
		return StartedWorker{}, fmt.Errorf("job %s has no worker round", task.ID)
	}
	subject, reviewer, err := round.Subject()
	if err != nil {
		return StartedWorker{}, err
	}
	if reviewer && s.deps.Reviews != nil {
		// The result may have been accounted for before this process started.
		s.deps.Reviews.NoteReviewAccounted(actor.SessionID, subject.JobID)
	}
	w, err := s.deps.WorkerRecords.Worker(ctx, actor, round.WorkerID)
	return StartedWorker{Task: task, Worker: w.Name}, err
}

// Prepare checks a request and completes it, prompt included. It starts
// nothing.
func (s *WorkerStarts) Prepare(ctx context.Context, req StartRequest) (PreparedStart, error) {
	tctx := req.tctx
	identity, err := s.identify(ctx, req)
	if err != nil {
		return PreparedStart{}, err
	}
	after, files, name := identity.AfterWorkers, identity.Files, identity.Name
	home := project.ScopeFromToolContext(tctx.Identity.ProjectID, tctx.Source.ActiveRootID, tctx.Source.Roots, tctx.ActiveRootPath())
	scope, reject := identity.JobScope(tctx.Identity.SessionID)
	if reject != nil {
		return PreparedStart{}, reject
	}
	planned, after, files, err := applyPlannedWorkerTask(ctx, s.deps, tctx, home.ProjectID, identity.WorkflowWorkID, name, &scope, files, after)
	if err != nil {
		return PreparedStart{}, err
	}
	subject, err := bindReviewSubject(ctx, s.deps, tctx, identity.ReviewOf)
	if err != nil {
		return PreparedStart{}, err
	}
	if after, err = resolveTaskPrerequisites(ctx, s.deps, tctx, after); err != nil {
		return PreparedStart{}, err
	}
	if err := s.checkWorkspace(identity.AgentType, home); err != nil {
		return PreparedStart{}, err
	}
	if err := checkTaskBaseFolders(ctx, s.deps, tctx, scope); err != nil {
		return PreparedStart{}, err
	}
	call := strings.TrimSpace(tctx.Identity.ToolCallID)
	if call == "" {
		return PreparedStart{}, fmt.Errorf("a worker start requires a tool call identity")
	}
	p := PreparedStart{
		Task: api.WorkerTask{
			ID:              uuid.NewString(),
			AfterWorkers:    after,
			ParentSessionID: tctx.Identity.SessionID,
			AgentType:       identity.AgentType,
			Brief:           identity.Charter.Goal,
			Scope:           &scope,
			Files:           files,
			ProjectID:       home.ProjectID,
			WorkspaceRootID: home.WorkspaceRootID,
			WorkspacePath:   home.WorkspacePath,
			SpawnReason:     api.SpawnReasonHumanRequest,
			Status:          api.WorkerStatusPending,
			ExecutionTarget: DefaultExecutionTarget(s.deps.Workers),
			SourceCall:      api.WorkerSourceCall{ID: call, ArgsDigest: req.digest},
		},
		Subject: subject,
		opID:    "task:" + strings.TrimSpace(tctx.Identity.SessionID) + ":" + call,
	}
	if req.row != "" {
		p.opID += ":" + req.row
	}
	if err := s.completeTask(ctx, tctx, &identity, home, &p); err != nil {
		return PreparedStart{}, err
	}
	if err := s.completeWorker(ctx, req, name, identity.Charter, planned, &p); err != nil {
		return PreparedStart{}, err
	}
	return p, nil
}

// identify resolves the agent and scope a request names, and refuses what the
// session's mode does not let it start.
func (s *WorkerStarts) identify(ctx context.Context, req StartRequest) (workeradmission.TaskIdentity, error) {
	identity, err := s.identity.Resolve(ctx, req.tctx.Identity.SessionID, req.args)
	if err != nil {
		return identity, err
	}
	if req.tctx.Source.AskMode {
		if err := workeradmission.RequireAskReadScope("task", identity.MutationCapable, true, identity.Scope); err != nil {
			return identity, err
		}
	}
	if _, err := s.deps.Agents.Get(identity.AgentType); err != nil {
		return identity, &toolrejection.ToolReject{
			Code: policycode.WorkerTypeUnavailable,
			Data: map[string]any{"agent_type": identity.AgentType, "reason": "unknown_agent_type"},
		}
	}
	return identity, s.deps.Coordination.Check(ctx, "task", req.tctx.Identity.SessionID, req.tctx.ProfileID(), identity.AgentType)
}

func (s *WorkerStarts) checkWorkspace(agentType string, home project.ProjectScope) error {
	if !home.HasRoots && !prompts.AgentRunsWithoutWorkspace(agentType) {
		return &toolrejection.ToolReject{
			Code: policycode.WorkerWorkspaceRequired,
			Data: map[string]any{"agent_type": agentType, "reason": "project_roots_required"},
		}
	}
	if agentdef.DeclaresAny(agentType, agentdef.CapabilityExternal) && s.deps.WebSearchEnabled != nil && !s.deps.WebSearchEnabled() {
		return &toolrejection.ToolReject{
			Code: policycode.WebSearchDisabled,
			Data: map[string]any{"agent_type": agentType},
		}
	}
	return nil
}

// completeTask binds the job to its workflow, composes its prompt and applies
// the queue's rules.
func (s *WorkerStarts) completeTask(ctx context.Context, tctx tools.ToolContext, identity *workeradmission.TaskIdentity, home project.ProjectScope, p *PreparedStart) (err error) {
	task := &p.Task
	var review *reviewcoverage.Binding
	if s.deps.Workflow != nil {
		if p.Review, err = s.deps.Workflow.BindWorkflowTask(ctx, tctx, identity.WorkflowWorkID, task); err != nil {
			return err
		}
		if p.Review != nil {
			review = &p.Review.Binding
		}
	}
	if err := s.selectHandover(ctx, tctx, &identity.Charter, p); err != nil {
		return err
	}
	composed, err := s.deps.ComposePrompt(ctx, tctx, task.AgentType, identity.Charter, task, review)
	if err != nil {
		return err
	}
	task.Prompt = composed
	if err := ApplyEnqueueDefaults(task, home, s.deps.Workers); err != nil {
		return err
	}
	return runstate.RefuseToolCall(toolcontract.ToolTask, s.deps.Queue.PrepareEnqueue(ctx, "", task))
}

// nameTaken refuses a start under the name of an existing worker and states
// what that worker can do now, so the call that gives it the work needs no
// reading first. Without a view, the worker took the name meanwhile.
func nameTaken(name string, taken *workerstate.View) *toolrejection.ToolReject {
	var view workerstate.View
	if taken != nil {
		view = *taken
	}
	return &toolrejection.ToolReject{Code: policycode.TaskWorkerNameTaken, Data: map[string]any{
		"tool": toolcontract.ToolTask, "worker": name, "state": string(view.State),
		"worker_takes_instructions": view.Admits(workerstate.OpInstruct),
	}}
}

// completeWorker settles which worker the job runs on. Without a name the
// records derive one from the agent.
func (s *WorkerStarts) completeWorker(ctx context.Context, req StartRequest, name string, brief api.WorkerTaskCharter, planned *workerrecords.Worker, p *PreparedStart) error {
	if planned != nil {
		p.Planned = &PlannedWorker{ID: planned.ID, Name: planned.Name, ResultsAhead: req.resultsAhead}
		if !reflect.DeepEqual(brief, planned.Charter) {
			p.Planned.Charter = &brief
		}
		return nil
	}
	if name != "" {
		view, err := s.deps.Reviews.WorkerView(ctx, p.actor(), name)
		switch {
		case err == nil:
			p.taken = &view
		case !errors.Is(err, workerrecords.ErrWorkerNotFound):
			return fmt.Errorf("read the worker that has the requested name: %w", err)
		}
	}
	task := p.Task
	p.New = workerrecords.WorkerSpec{
		WorkerID: req.workerID, ResultsAhead: req.resultsAhead,
		Name: name, AgentType: task.AgentType, ScopeMode: workerrecords.ScopeRead, Charter: brief,
	}
	p.New.WorkflowRunID, p.New.WorkflowPhase, p.New.WorkflowWorkID = task.WorkflowRunID, task.WorkflowPhase, task.WorkflowWorkID
	if task.EffectiveScope().IsWrite() {
		p.New.ScopeMode = workerrecords.ScopeWrite
	}
	base, err := resolveTaskBaseResultID(ctx, s.deps, task)
	if err != nil {
		return err
	}
	p.New.BaseResultID = base
	if root := strings.TrimSpace(task.PrimaryRootPath()); root != "" && s.deps.HeadSHA != nil {
		// A folder without Git, or without a commit yet, has no base.
		sha, err := s.deps.HeadSHA.HeadSHA(ctx, root)
		if err != nil && !errors.Is(err, git.ErrNotRepository) && !errors.Is(err, git.ErrRefNotFound) {
			return fmt.Errorf("read the commit that the worker starts from: %w", err)
		}
		p.New.BaseSHA = strings.TrimSpace(sha)
	}
	return nil
}

// Start records a prepared start and lets an executor claim it.
func (s *WorkerStarts) Start(ctx context.Context, p PreparedStart) (StartedWorker, error) {
	started := StartedWorker{Task: p.Task}
	err := s.deps.Queue.CommitStart(ctx, p.Task, func(tx *sql.Tx) error {
		round, err := s.StartTx(ctx, tx, p)
		started.Worker = round.Worker
		started.Task.WorkerRecordID, started.Task.WorkerName = round.WorkerID, round.Worker
		return err
	})
	var prior *AlreadyStartedError
	if errors.As(err, &prior) {
		return s.alreadyStarted(ctx, p.actor(), prior.Task)
	}
	if err != nil {
		return StartedWorker{}, runstate.RefuseToolCall(toolcontract.ToolTask, err)
	}
	if p.Subject != nil {
		started.Task.ReviewOf = p.Subject.ResultID
	}
	started.Task.WorkspaceKind = workerrecords.JobWorkPlace(workerrecords.JobWorkPlaceInput{Task: &started.Task}).Kind
	if p.Subject != nil {
		s.deps.Reviews.NoteReviewAccounted(p.actor().SessionID, p.Subject.JobID)
		started.Reviewed = resultWorkerState(ctx, s.deps.Reviews, p.actor(), p.Subject.ResultID)
	}
	return started, nil
}

// StartedRound is the round a start added.
type StartedRound struct {
	WorkerID string
	Worker   string
	Round    int64
}

// StartTx writes a prepared start in the caller's transaction.
func (s *WorkerStarts) StartTx(ctx context.Context, tx *sql.Tx, p PreparedStart) (StartedRound, error) {
	records := s.deps.WorkerRecords.Within(tx)
	req := workerrecords.StartWorkerRequest{
		Actor: p.actor(), WorkerOp: p.op("worker"), RoundOp: p.op("round"), ReviewOp: p.op("review"), BriefOp: p.op("brief"),
		WorkerSpec: p.New, RoundSpec: workerrecords.RoundSpec{JobID: p.Task.ID, ExecutionTarget: string(p.Task.ExecutionTarget), Copied: p.Copied, StartedBy: api.WorkerRoundStartedByDispatch},
		InsertJob: func(ctx context.Context, tx *sql.Tx) error {
			if p.Review != nil {
				if err := s.deps.Workflow.RecordReviewTx(ctx, tx, *p.Review); err != nil {
					return err
				}
			}
			return s.deps.Queue.InsertTaskTx(ctx, tx, p.Task)
		},
		AnnounceJob: func(ctx context.Context, tx *sql.Tx) error {
			return s.deps.Queue.AnnounceTaskTx(ctx, tx, p.Task.ID)
		},
	}
	if planned := p.Planned; planned != nil {
		req.ExistingWorkerID = planned.ID
		req.Charter = planned.Charter
		if planned.ResultsAhead != nil {
			if _, err := records.SetResultsAhead(ctx, p.actor(), p.op("results_ahead"), planned.ID, *planned.ResultsAhead); err != nil {
				return StartedRound{}, err
			}
		}
	} else if p.Task.WorkflowRunID != "" && p.Task.WorkflowWorkID != "" {
		req.BeforeCreate = func(ctx context.Context, tx *workerrecords.StartWorkerTx) error {
			return s.deps.Plan.SupersedeSettledWorkflowWorkerTx(ctx, tx, p.actor(), p.op("supersede"), p.Task.WorkflowRunID, p.Task.WorkflowPhase, p.Task.WorkflowWorkID)
		}
	}
	if p.Subject != nil {
		raw, err := json.Marshal(p.Subject)
		if err != nil {
			return StartedRound{}, err
		}
		req.RoundSpec.ReviewSubject = raw
	}
	start, err := records.StartWorkerRound(ctx, req)
	if errors.Is(err, workerrecords.ErrNameTaken) {
		return StartedRound{}, nameTaken(p.New.Name, p.taken)
	}
	if err != nil {
		var active *ReviewAssignmentActiveError
		if errors.As(err, &active) {
			return StartedRound{}, &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, Data: map[string]any{
				"tool": "task", "field": "workflow_work_id", "reason": "review_assignment_already_active",
				"action": "wait_for_work", "job_ids": []string{active.JobID}, "workflow_work_id": p.Task.WorkflowWorkID,
			}}
		}
		return StartedRound{}, err
	}
	return StartedRound{WorkerID: start.Worker.WorkerID, Worker: start.Worker.Name, Round: start.Round.Ordinal}, nil
}

// StartOutcome is what a start did, as typed facts. The task tool and an
// inserted workers row both answer with it, and the text about a started worker
// is rendered from it.
type StartOutcome struct {
	WorkerID  string `json:"worker_id"`
	Worker    string `json:"worker"`
	AgentType string `json:"agent_type"`
	ScopeMode string `json:"scope_mode"`
	// Outcome is workerStarted, or workerQueued while it waits for the workers
	// it follows.
	Outcome string `json:"outcome"`
	Round   int64  `json:"round"`
	JobID   string `json:"job_id"`
}

func startOutcome(start PreparedStart, round StartedRound) StartOutcome {
	outcome := workerStarted
	if len(start.Task.AfterWorkers) > 0 {
		outcome = workerQueued
	}
	return StartOutcome{
		WorkerID: round.WorkerID, Worker: round.Worker, AgentType: start.Task.AgentType,
		ScopeMode: string(start.Task.EffectiveScope().Mode), Outcome: outcome, Round: round.Round, JobID: start.Task.ID,
	}
}
