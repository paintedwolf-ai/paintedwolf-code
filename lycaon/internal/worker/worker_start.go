package worker

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerStarts starts workers for a coordinator. Prepare decides everything
// about a start; Start records what was prepared in one transaction, so a
// refused start leaves no worker, no job and no taken name.
type WorkerStarts struct {
	deps     TaskToolDeps
	identity workeradmission.TaskIdentityResolver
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
	// Replaces is the settled worker that held the same workflow work.
	Replaces string
	// Subject is the sealed result a reviewer reads.
	Subject *workerrecords.ReviewSubject
	// Review is what a workflow review task reviews.
	Review *reviewcoverage.Reservation

	caller startCaller
	// terms identifies what was decided when the start was prepared.
	terms string
	opID  string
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
	if err := compareTaskReceipt(prior, api.WorkerTask{SourceToolCallID: call, SourceArgsDigest: req.digest}); err != nil {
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
	w, err := s.deps.WorkerRecords.Worker(ctx, actor, round.WorkerID)
	return StartedWorker{Task: task, Worker: w.Name}, err
}

// startCaller is who asked for a start and from where. It stays the same for
// the whole tool call.
type startCaller struct {
	SessionID string               `json:"session_id"`
	Home      project.ProjectScope `json:"home"`
	AskMode   bool                 `json:"ask_mode,omitempty"`
}

func newStartCaller(tctx tools.ToolContext) startCaller {
	return startCaller{
		SessionID: strings.TrimSpace(tctx.Identity.SessionID),
		Home:      project.ScopeFromToolContext(tctx.Identity.ProjectID, tctx.Source.ActiveRootID, tctx.Source.Roots, tctx.ActiveRootPath()),
		AskMode:   tctx.Source.AskMode,
	}
}

func (c startCaller) actor() workerrecords.Actor {
	return workerrecords.Actor{SessionID: c.SessionID, Role: workerrecords.RoleCoordinator, PrincipalID: c.SessionID}
}

// startTerms is what the host decides about a request from the state it is in.
type startTerms struct {
	identity workeradmission.TaskIdentity
	brief    api.WorkerTaskCharter
	name     string
	planned  *workerrecords.Worker
	scope    api.TaskScope
	files    []string
	// waitsFor names the workers whose results the start needs, and after are
	// the jobs of their latest rounds.
	waitsFor []string
	after    []string
	subject  *workerrecords.ReviewSubject
}

// decide admits a request or refuses it. Prepare asks it, and the commit asks
// again for a start that waited for an approval.
func (s *WorkerStarts) decide(ctx context.Context, caller startCaller, args map[string]any) (startTerms, error) {
	var t startTerms
	var err error
	if t.identity, err = s.identify(ctx, caller, args); err != nil {
		return t, err
	}
	if t.brief, err = plannedTaskCharter(t.identity.Charter, args); err != nil {
		return t, err
	}
	if t.waitsFor, err = parseAfterWorkers(args); err != nil {
		return t, err
	}
	if t.name, err = workerNameArg(args); err != nil {
		return t, err
	}
	t.scope = t.identity.Scope
	actor, workID := caller.actor(), t.identity.WorkflowWorkID
	t.planned, t.waitsFor, t.files, err = applyPlannedWorkerTask(ctx, s.deps, actor, caller.Home.ProjectID, workID, t.name, &t.scope, parseTaskFilesArg(args), t.waitsFor)
	if err != nil {
		return t, err
	}
	if t.subject, err = bindReviewSubject(ctx, s.deps, actor, args, workID, t.waitsFor, t.scope); err != nil {
		return t, err
	}
	if t.after, err = resolveTaskAddresses(ctx, s.deps, actor, t.waitsFor, &t.scope); err != nil {
		return t, err
	}
	return t, s.checkWorkspace(t.identity.AgentType, caller.Home)
}

// digest identifies the terms a person approves. A prerequisite counts by its
// worker, because it follows that worker to later rounds.
func (t startTerms) digest() (string, error) {
	approved := struct {
		AgentType string
		Planned   string
		Brief     api.WorkerTaskCharter
		Scope     api.TaskScope
		Files     []string
		WaitsFor  []string
		Subject   *workerrecords.ReviewSubject
	}{AgentType: t.identity.AgentType, Brief: t.brief, Scope: t.scope, Files: t.files, WaitsFor: t.waitsFor, Subject: t.subject}
	if t.planned != nil {
		approved.Planned = t.planned.ID
	}
	raw, err := json.Marshal(approved)
	if err != nil {
		return "", fmt.Errorf("encode worker start terms: %w", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw)), nil
}

// StillAdmitted refuses a prepared start that the host would no longer prepare
// alike from the same arguments.
func (s *WorkerStarts) StillAdmitted(ctx context.Context, p PreparedStart, args map[string]any) error {
	terms, err := s.decide(ctx, p.caller, args)
	if err != nil {
		return err
	}
	digest, err := terms.digest()
	if err != nil || digest == p.terms {
		return err
	}
	// Only a plan supplies terms that the arguments do not.
	return &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, Data: map[string]any{
		"tool": "task", "field": "workflow_work_id", "reason": "planned_work_changed", "workflow_work_id": terms.identity.WorkflowWorkID,
	}}
}

// Prepare checks a request and completes it, prompt included. It starts
// nothing.
func (s *WorkerStarts) Prepare(ctx context.Context, req StartRequest) (PreparedStart, error) {
	tctx, caller := req.tctx, newStartCaller(req.tctx)
	terms, err := s.decide(ctx, caller, req.args)
	if err != nil {
		return PreparedStart{}, err
	}
	digest, err := terms.digest()
	if err != nil {
		return PreparedStart{}, err
	}
	home := caller.Home
	call := strings.TrimSpace(tctx.Identity.ToolCallID)
	if call == "" {
		return PreparedStart{}, fmt.Errorf("a worker start requires a tool call identity")
	}
	p := PreparedStart{
		Task: api.WorkerTask{
			ID:               uuid.NewString(),
			AfterWorkers:     terms.after,
			ParentSessionID:  tctx.Identity.SessionID,
			AgentType:        terms.identity.AgentType,
			Brief:            terms.brief.Goal,
			Scope:            &terms.scope,
			Files:            terms.files,
			ProjectID:        home.ProjectID,
			WorkspaceRootID:  home.WorkspaceRootID,
			WorkspacePath:    home.WorkspacePath,
			SpawnReason:      api.SpawnReasonHumanRequest,
			Status:           api.WorkerStatusPending,
			ExecutionTarget:  DefaultExecutionTarget(s.deps.Workers),
			SourceToolCallID: call,
			SourceArgsDigest: req.digest,
		},
		Subject: terms.subject,
		caller:  caller,
		terms:   digest,
		opID:    "task:" + strings.TrimSpace(tctx.Identity.SessionID) + ":" + call,
	}
	if req.row != "" {
		p.opID += ":" + req.row
	}
	if err := s.completeTask(ctx, req, terms.brief, home, &p); err != nil {
		return PreparedStart{}, err
	}
	if err := s.completeWorker(ctx, req, terms, &p); err != nil {
		return PreparedStart{}, err
	}
	return p, nil
}

// identify resolves the agent and scope a request names, and refuses what the
// session's mode does not let it start.
func (s *WorkerStarts) identify(ctx context.Context, caller startCaller, args map[string]any) (workeradmission.TaskIdentity, error) {
	identity, err := s.identity.Resolve(ctx, caller.SessionID, args)
	if err != nil {
		return identity, err
	}
	if caller.AskMode {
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
	return identity, nil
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
func (s *WorkerStarts) completeTask(ctx context.Context, req StartRequest, brief api.WorkerTaskCharter, home project.ProjectScope, p *PreparedStart) (err error) {
	task := &p.Task
	var review *reviewcoverage.Binding
	if s.deps.Workflow != nil {
		workID := strings.TrimSpace(stringArg(req.args["workflow_work_id"]))
		if p.Review, err = s.deps.Workflow.BindWorkflowTask(ctx, req.tctx, workID, task); err != nil {
			return err
		}
		if p.Review != nil {
			review = &p.Review.Binding
		}
	}
	composed, err := s.deps.ComposePrompt(ctx, req.tctx, task.AgentType, brief, task, review)
	if err != nil {
		return err
	}
	task.Prompt = composed
	if err := ApplyEnqueueDefaults(task, home, s.deps.Workers); err != nil {
		return err
	}
	return s.deps.Queue.PrepareEnqueue(ctx, "", task)
}

// completeWorker settles which worker the job runs on. Without a name the
// records derive one from the agent.
func (s *WorkerStarts) completeWorker(ctx context.Context, req StartRequest, terms startTerms, p *PreparedStart) error {
	brief, planned := terms.brief, terms.planned
	if planned != nil {
		p.Planned = &PlannedWorker{ID: planned.ID, Name: planned.Name, ResultsAhead: req.resultsAhead}
		if !reflect.DeepEqual(brief, planned.Charter) {
			p.Planned.Charter = &brief
		}
		return nil
	}
	task := p.Task
	p.New = workerrecords.WorkerSpec{
		WorkerID: req.workerID, ResultsAhead: req.resultsAhead,
		Name: terms.name, AgentType: task.AgentType, ScopeMode: workerrecords.ScopeRead, Charter: brief,
	}
	p.New.WorkflowRunID, p.New.WorkflowPhase, p.New.WorkflowWorkID = task.WorkflowRunID, task.WorkflowPhase, task.WorkflowWorkID
	if task.EffectiveScope().IsWrite() {
		p.New.ScopeMode = workerrecords.ScopeWrite
	}
	if root := strings.TrimSpace(task.PrimaryRootPath()); root != "" && s.deps.HeadSHA != nil {
		if sha, err := s.deps.HeadSHA.HeadSHA(ctx, root); err == nil {
			p.New.BaseSHA = strings.TrimSpace(sha)
		}
	}
	if task.WorkflowRunID == "" || task.WorkflowWorkID == "" {
		return nil
	}
	var err error
	p.Replaces, err = s.deps.Plan.SettledWorkflowWorker(ctx, p.caller.actor(), task.WorkflowRunID, task.WorkflowPhase, task.WorkflowWorkID)
	return err
}

// Start records a prepared start and lets an executor claim it.
func (s *WorkerStarts) Start(ctx context.Context, p PreparedStart) (StartedWorker, error) {
	started := StartedWorker{Task: p.Task}
	err := s.deps.Queue.CommitStart(ctx, p.Task, func(tx *sql.Tx) error {
		round, err := s.StartTx(ctx, tx, p)
		started.Worker = round.Worker
		return err
	})
	var prior *AlreadyStartedError
	if errors.As(err, &prior) {
		return s.alreadyStarted(ctx, p.caller.actor(), prior.Task)
	}
	if err != nil {
		return StartedWorker{}, err
	}
	if p.Subject != nil {
		s.deps.Reviews.ReviewStarted(p.caller.actor(), *p.Subject)
		started.Reviewed = resultWorkerState(ctx, s.deps.Reviews, p.caller.actor(), p.Subject.ResultID)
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
	w, err := startingWorker(ctx, records, p)
	if err != nil {
		return StartedRound{}, err
	}
	if p.Review != nil {
		if err := s.deps.Workflow.RecordReviewTx(ctx, tx, *p.Review); err != nil {
			return StartedRound{}, err
		}
	}
	if err := s.deps.Queue.InsertTaskTx(ctx, tx, p.Task); err != nil {
		var active *ReviewAssignmentActiveError
		if errors.As(err, &active) {
			return StartedRound{}, &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, Data: map[string]any{
				"tool": "task", "field": "workflow_work_id", "reason": "review_assignment_already_active",
				"action": "wait_for_work", "job_ids": []string{active.JobID}, "workflow_work_id": p.Task.WorkflowWorkID,
			}}
		}
		return StartedRound{}, err
	}
	spec := workerrecords.RoundSpec{JobID: p.Task.ID, ExecutionTarget: string(p.Task.ExecutionTarget)}
	if p.Subject != nil {
		if spec.ReviewSubject, err = json.Marshal(p.Subject); err != nil {
			return StartedRound{}, err
		}
	}
	round, err := records.AdmitRound(ctx, p.caller.actor(), p.op("round"), w.WorkerID, spec)
	if err != nil {
		return StartedRound{}, err
	}
	if p.Subject != nil {
		if err := s.deps.Reviews.AccountReviewedTx(ctx, tx, p.caller.actor(), p.op("review"), *p.Subject); err != nil {
			return StartedRound{}, err
		}
	}
	return StartedRound{WorkerID: w.WorkerID, Worker: w.Name, Round: round.Ordinal}, nil
}

// startingWorker creates the worker, or takes the planned one.
func startingWorker(ctx context.Context, records *workerrecords.Store, p PreparedStart) (workerrecords.WorkerReceipt, error) {
	if planned := p.Planned; planned != nil {
		if planned.Charter != nil {
			if _, err := records.SetCharter(ctx, p.caller.actor(), p.op("brief"), planned.ID, *planned.Charter); err != nil {
				return workerrecords.WorkerReceipt{}, err
			}
		}
		if planned.ResultsAhead != nil {
			if _, err := records.SetResultsAhead(ctx, p.caller.actor(), p.op("results_ahead"), planned.ID, *planned.ResultsAhead); err != nil {
				return workerrecords.WorkerReceipt{}, err
			}
		}
		return workerrecords.WorkerReceipt{WorkerID: planned.ID, Name: planned.Name}, nil
	}
	if p.Replaces != "" {
		if _, err := records.Close(ctx, p.caller.actor(), p.op("supersede"), p.Replaces, workerrecords.CloseSuperseded); err != nil {
			return workerrecords.WorkerReceipt{}, err
		}
	}
	w, err := records.CreateWorker(ctx, p.caller.actor(), p.op("worker"), p.New)
	if errors.Is(err, workerrecords.ErrNameTaken) {
		return w, &toolrejection.ToolReject{Code: policycode.TaskWorkerNameTaken, Data: map[string]any{"tool": "task", "worker": p.New.Name}}
	}
	return w, err
}
