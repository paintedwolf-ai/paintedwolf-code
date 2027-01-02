package workerruntime

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/orchestration"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance/feedback"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workercontext"
	"github.com/lycaon/lycaon/internal/workerrecords"
	workflowruntime "github.com/lycaon/lycaon/internal/workflow/runtime"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (r *Runtime) configureWorkflow(deps Dependencies) error {
	deps.Sessions.Manager.SetWorkflowDomains(&session.WorkflowDomains{
		Runs: deps.Workflows.Store.Runs, Policy: deps.Workflows.Manager.Policy,
		Ambient: deps.Workflows.Manager.Ambient, Batch: deps.Workflows.Manager.Batch, Slash: deps.Workflows.Manager.Slash,
		Requests: deps.Workflows.Manager.Requests, Feedback: deps.Workflows.Manager.Feedback,
		Transcript: deps.Workflows.Manager.Transcript, Asks: deps.Workflows.Manager.Asks,
		Fanout: deps.Workflows.Manager.Fanout, Phases: deps.Workflows.Manager.Phases,
		Reports: deps.Workflows.Manager.Reports, Recovery: deps.Workflows.Manager.Recovery,
		Cleanup: deps.Workflows.Manager,
	})
	deps.Sessions.Manager.Profiles.SetWorkflowToolAccessView(deps.Workflows.Manager.Policy)
	deps.Sessions.Manager.Stops.SetWorkflowStop(deps.Workflows.Manager.Controls)
	deps.Workflows.Manager.Starts.Barrier = deps.Sessions.Manager.Chats.Gate
	deps.Workflows.Manager.Controls.SessionExit = deps.Sessions.Manager.Stops
	deps.Workflows.Manager.Requests.OnRequestAccepted = deps.Sessions.Manager.Runner.Curation.AcceptedWorkflowRequest
	deps.Workflows.Manager.Requests.RequestTextScreen = deps.Sessions.Manager.Runner.Transcript.ScreenSessionText
	deps.Workflows.Manager.Children.ScreenRequest = deps.Workflows.Manager.Requests.ScreenRequest
	if deps.Execution.Hints == nil {
		return fmt.Errorf("hint registry: not loaded")
	}
	gateCfg, gateErr := feedback.LoadGateFeedbackCatalog()
	if gateErr != nil {
		return fmt.Errorf("gate feedback: %w", gateErr)
	}
	deps.Sessions.Manager.SetWorkflowHints(deps.Execution.Hints, gateCfg)
	if evidenceBinding, err := evidence.LoadBinding(); err != nil {
		return fmt.Errorf("evidence binding: %w", err)
	} else {
		evidence.SetBinding(evidenceBinding)
	}
	deps.Sessions.Manager.SetWorkspaceChecker(&workercompletion.GitWorkspaceChangeChecker{Git: deps.Git, Scratch: scratchChanges(deps)})
	if err := deps.Sessions.Manager.Coordinator.Guidance.InstallAnchorRegistry(); err != nil {
		return fmt.Errorf("anchor registry: %w", err)
	}
	deps.Sessions.Manager.SetLoopWorkflowSource(&loopwake.WorkflowDomains{
		Runs: deps.Workflows.Store.Runs, Approvals: deps.Workflows.Manager.Policy, Obligations: deps.Workflows.Manager.Obligations,
	})

	deps.Workflows.Manager.Phases.PhaseEnterHook = r.OnWorkflowPhaseEnter
	deps.Workflows.Manager.Phases.PhaseReenterHook = r.OnWorkflowPhaseReenter
	deps.Workflows.Manager.Children.EnsurePhaseWork = r.EnsureWorkflowPhaseActive
	deps.Workflows.Manager.Children.HostTurnBlocked = deps.Sessions.Manager.Runner.Turns.HostTurnBlockedStatus
	deps.Workflows.Manager.Children.HostObligationHeld = deps.Workflows.Manager.Obligations.HostObligationHeld
	deps.Workflows.Manager.Children.OnRunCompleted = r.OnWorkflowRunCompleted
	deps.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Observations.AcknowledgePhaseEntry = deps.Workflows.Manager.Children.AcknowledgePhaseEntry
	if r.Queue != nil {
		r.Queue.SetOnJobHeldByPause(func(ctx context.Context, jobID, runID string) error {
			_, err := deps.Workflows.Manager.Children.ReconcileRun(ctx, runID)
			if err != nil {
				slog.ErrorContext(ctx, "workerruntime: reconcile paused run for held job", "job_id", jobID, "run_id", runID, "err", err)
			}
			return err
		})
	}
	deps.Workflows.Manager.Starts.CaptureTurnForContinuation = deps.Sessions.Manager.Runner.Execution.CaptureForContinuation
	deps.Workflows.Manager.Approvals.CaptureTurnForContinuation = deps.Sessions.Manager.Runner.Execution.CaptureForContinuation
	deps.Workflows.Manager.Feedback.OnFeedbackPending = r.OnWorkflowFeedbackPending
	deps.Workflows.Manager.Asks.OnToolAskOpened = r.OnWorkflowToolAskOpened
	deps.Workflows.Manager.Feedback.OnFeedbackResolved = r.OnWorkflowFeedbackResolved
	deps.Workflows.Manager.Feedback.OnFeedbackWake = r.WakeWorkflowFeedback
	deps.Workflows.Manager.Verdicts.OnReviewLoopHeld = r.OnWorkflowReviewLoopHeld

	deps.Sessions.Manager.SetCoordinatorTurnFrameSource(&workflowruntime.CoordinatorFrames{
		Runs: deps.Workflows.Store.Runs, Resolver: &deps.Workflows.Manager.Resolver,
		Snapshots: deps.Workflows.Manager.Snapshots, Policy: deps.Workflows.Manager.Policy,
		Obligations:  deps.Workflows.Manager.Obligations,
		SessionStore: deps.Workflows.Drafts,
		ConfigRoot:   deps.Catalog.ModuleRoot,
	})
	if deps.Providers.Curator != nil {
		deps.Sessions.Manager.Coordinator.Closeout.SetSynthesisCurator(deps.Providers.Curator)
	}
	return nil
}

// scratchChanges reads the recorded changes of a session's own scratch.
func scratchChanges(deps Dependencies) func(context.Context, string) (bool, error) {
	return func(ctx context.Context, sessionID string) (bool, error) {
		dirs, err := deps.Sessions.Scratch.DirectoriesFor(ctx, sessionID)
		if err != nil {
			return false, err
		}
		return deps.Storage.SourceLedger.Commands.ScratchChanged(ctx, sessionID, dirs.Scratch)
	}
}

func (r *Runtime) wireWorkerContext(deps Dependencies) error {
	personaContract, err := prompts.LoadPersonaContract()
	if err != nil {
		return fmt.Errorf("persona contract: %w", err)
	}
	r.PlaybookMatcher, err = prompts.LoadPlaybookMatcherEffective(personaContract)
	if err != nil {
		return fmt.Errorf("playbooks: %w", err)
	}
	legToolLister := workercontext.LegToolListerFunc(func(ctx context.Context, sess *wire.Session, profileID string) ([]string, error) {
		policy := deps.Sessions.Manager.Coordinator.Guards.Policy()
		if sess == nil {
			return nil, nil
		}
		listed, err := policy.ListForPrompt(ctx, sess, profileID)
		if err != nil {
			return nil, err
		}
		machine, err := deps.Sessions.Manager.Profiles.ProjectMachine(ctx, sess, profileID)
		if err != nil {
			return nil, err
		}
		return offeredLegTools(listed, machine), nil
	})
	agentsForSession := func(sess *wire.Session) profiles.AgentProfileResolver {
		if view := deps.Sessions.Manager.Catalog.ViewForSession(context.Background(), sess); view != nil {
			return view
		}
		return deps.Agents.Registry
	}
	playbooksForSession := func(sess *wire.Session) workercontext.PlaybookMatcherInterface {
		if view := deps.Sessions.Manager.Catalog.ViewForSession(context.Background(), sess); view != nil && view.Playbooks != nil {
			return view.Playbooks
		}
		return r.PlaybookMatcher
	}
	records := r.Records
	r.ContextLoader = &workercontext.CompositeWorkerContext{
		Records:       records,
		PromptJob:     deps.Sessions.Manager.Workers.Workspaces.PromptJob,
		Runs:          deps.Workflows.Store.Runs,
		Tools:         legToolLister,
		AgentsMDChain: deps.Sessions.Manager.Coordinator.PolicyIndex.ForPaths,
		Repo:          nil, // Bound via SetRepoProvider.
		Topology: func(workflowID string) string {
			return topologyPattern(deps.Catalog.Effective, workflowID)
		},
		AgentsFor:  agentsForSession,
		MatcherFor: playbooksForSession,
		ReviewSubject: func(ctx context.Context, jobID string) (string, string, bool, error) {
			return reviewSubjectNames(ctx, records, jobID)
		},
	}
	deps.Sessions.Manager.SetWorkerContextBuilder(r.ContextLoader)
	return nil
}

// reviewSubjectNames names the result a reviewer's job reads and the worker
// that delivered it.
func reviewSubjectNames(ctx context.Context, records *workerrecords.Store, jobID string) (string, string, bool, error) {
	round, ok, err := records.RoundByJob(ctx, jobID)
	if err != nil || !ok {
		return "", "", false, err
	}
	subject, reviewer, err := round.Subject()
	if err != nil {
		return "", "", false, err
	}
	if !reviewer {
		if round.ReviewSubject != "" {
			return "", "", false, fmt.Errorf("damaged review subject for job %q", jobID)
		}
		return "", "", false, nil
	}
	names, found, err := records.NamesByJob(ctx, subject.JobID)
	if err != nil {
		return "", "", false, err
	}
	if !found || names.Worker == "" {
		return "", "", false, fmt.Errorf("missing worker for review subject %q", subject.ResultID)
	}
	return names.Worker, subject.ResultID, true, nil
}

// offeredLegTools names the tools a worker's request offers: the profile's
// listed tools, filtered for the compiled skill catalog.
func offeredLegTools(metas []tools.ToolMeta, machine inject.Machine) []string {
	if machine.Compiled() {
		metas = tools.HideSkillsReadWhenEmpty(metas, machine.SkillCount)
	}
	var names []string
	for _, meta := range metas {
		if strings.TrimSpace(meta.Name) == "" {
			continue
		}
		names = append(names, meta.Name)
	}
	return names
}

// topologyPattern is the pattern a topology declares for workflowID, or the id
// itself when it names no topology.
func topologyPattern(catalog *extpacks.EffectiveCatalog, workflowID string) string {
	workflowID = strings.TrimSpace(workflowID)
	if spec, err := orchestration.TopologySpecForID(catalog, workflowID); err == nil && spec.Pattern != "" {
		return string(spec.Pattern)
	}
	return workflowID
}
