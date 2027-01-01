package session

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/completioncue"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	sessionobservation "github.com/lycaon/lycaon/internal/session/observation"
	"github.com/lycaon/lycaon/internal/session/persondecisions"
	"github.com/lycaon/lycaon/internal/session/promptsource"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/toolpresentation"
	sessionverification "github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/webresearch"
	"github.com/lycaon/lycaon/pkg/api"
)

func (m *Host) SetWebResearchConfig(cfg *webresearch.ConfigStore) {
	if m == nil {
		return
	}
	m.Coordinator.Context.WebResearch = cfg
	m.Coordinator.Assembly.WebResearch = cfg
	m.Coordinator.Loading.SetWebSearchEnabled(func() bool {
		return cfg == nil || cfg.SearchEnabled()
	})

}

func acquireCoordinatorSources(m *Host, store *sessionstore.Repositories, client modelcall.LLMClient, svc *llm.Service, registry tools.ToolRegistry, tracker cost.CostTracker) {
	stash := toolpresentation.NewStash()
	scanWait := &m.Coordinator.Scans.Wait
	scanInFlight := func(ctx context.Context, id string) bool {
		return scanWait.InFlight != nil && scanWait.InFlight(ctx, id)
	}
	m.Coordinator.PolicyIndex.SetWorkspaceRoots(m.Workers.Workspaces.BoardRoots)
	m.Coordinator.Context = &promptsource.Context{Batch: m.Coordinator.Batch, ReaderFacts: m.ReaderFacts, PolicyIndex: m.Coordinator.PolicyIndex, Frame: nil, Guards: m.Coordinator.Guards, Limits: m.Limits, Loading: m.Coordinator.Loading, Pages: nil, Policy: m.ToolPolicy, Processes: m.Processes, Profiles: m.Profiles, Prompts: nil, Runtime: nil, Sessions: store.Sessions, ToolContext: m.ToolContext, Tools: registry, Verification: m.Verification, WebResearch: nil, WorkerState: m.Workers.State, Workspace: m.Workspace, Workspaces: m.Workers.Workspaces}
	m.Coordinator.Tools = &promptsource.Tools{
		Results: &promptsource.ToolResults{Batch: m.Coordinator.Batch, Guards: m.Coordinator.Guards,
			Guidance: m.Coordinator.Guidance, Policy: m.ToolPolicy, WorkerState: m.Workers.State},
		Catalog: &m.Catalog, Folders: m.Coordinator.Closeout, Scratch: m.ToolContext, DataDir: m.Workspace.DataDir, Feedback: m.Coordinator.Feedback, Guards: m.Coordinator.Guards,
		History: m.Runner.History, Naming: m.Chats.Naming, Processes: m.Processes,
		SessionStore: store.Sessions, EvidenceStore: store.Evidence, Deliveries: store.Deliveries, Verification: m.Verification, Workspace: m.Workspace,
	}
	m.Coordinator.Control = &promptsource.Control{Batch: m.Coordinator.Batch, Stops: m.WorkerRecords, Instructions: m.WorkerRecords, Approvals: nil, Obligations: nil, Processes: m.Processes, Runtime: nil, Workflow: nil}
	m.Coordinator.Inbox = &promptsource.Inbox{Decisions: persondecisions.New(store.Transcript, m.Runner.Transcript), Guidance: m.Coordinator.Guidance, Submissions: m.Submissions}
	m.Coordinator.Model = &promptsource.Model{PolicyIndex: m.Coordinator.PolicyIndex, Cost: tracker, History: m.Runner.History, LLM: client, LLMService: svc, Limits: m.Limits, Workspace: m.Workspace}
	m.Coordinator.Projection = &promptsource.Projection{Events: nil, Rejections: m.Workers.Rejections, TranscriptStore: store.Transcript, TurnStore: store.Turns, Stash: stash, Transcript: m.Runner.Transcript, Workflow: nil}
	m.Coordinator.Nudging = &promptsource.Nudges{DoomLoop: nil, Nudges: m.Coordinator.Nudges, Policy: m.ToolPolicy, Spend: m.Runner.Spend, Workers: nil}
	if usage, ok := tracker.(promptsource.RoundUsage); ok {
		m.Coordinator.Nudging.RoundUsage = usage
	}
	m.Coordinator.Completion = &promptsource.Closeout{Batch: m.Coordinator.Batch, Closeout: m.Coordinator.Closeout, Closeouts: m.Runner.Closeouts, Evidence: m.Verification.Evidence, Guards: m.Coordinator.Guards, Hints: nil, Nudges: m.Coordinator.Nudges, Policy: m.ToolPolicy, Rejects: nil, RenderKick: m.Workers.RenderKick, RenderRepairKick: m.Workers.RenderRepairKick, Reports: nil, Verification: m.Verification}
	m.Coordinator.Assembly = &promptsource.Assembly{Messages: store.Transcript.ReadMessageWindow, Briefs: m.SourceBriefs, Catalog: &m.Catalog, Closeout: m.Coordinator.Closeout, Feedback: nil, Frame: nil, Guards: m.Coordinator.Guards, Hints: nil, Limits: m.Limits, Loading: m.Coordinator.Loading, Model: m.Coordinator.Model, Notes: m.Workers.Notes, PolicyIndex: m.Coordinator.PolicyIndex, Processes: m.Processes, Profiles: m.Profiles, Prompts: nil, Repository: nil, Runtime: nil, Scan: nil, Stash: stash, State: m.Workers.State, WebResearch: nil, WorkerContext: nil, BriefLimit: m.Workers.WorkerSummaryMaxChars, Workspace: m.Workspace, Workspaces: m.Workers.Workspaces, ToolContext: m.ToolContext}
	m.Coordinator.Loop = &promptsource.Loop{ActiveRuns: nil, Admission: m.Admission, Clocks: m.Runner.Clocks, Events: nil, Frame: nil, Grounding: nil, Guidance: m.Coordinator.Guidance, Limits: m.Limits, Loading: m.Coordinator.Loading, Processes: m.Processes, Runtime: nil, ScanInFlight: scanInFlight, SessionStore: store.Sessions, TranscriptStore: store.Transcript, Settlement: m.Runner.Settlement, State: m.Workers.State, Submissions: m.Submissions, Turns: m.Runner.Turns, Workers: nil, Workflow: nil}
}

// bindCoordinatorRuntime connects the acquired session peers to one coordinator loop.
func bindCoordinatorRuntime(m *Host, store *sessionstore.Repositories) {
	runtime := coordinator.NewRuntime(m.Coordinator.RuntimeDependencies())
	if store != nil && store.CompletionCues != nil {
		runtime.CompletionCues().SetStore(store.CompletionCues)
	}
	if store != nil && store.Sessions != nil {
		runtime.Anchors().SetSessions(store.Sessions.Get)
	}
	if m.Verification != nil {
		cues := runtime.CompletionCues()
		m.Verification.SetSourceRunObserver(func(_ context.Context, sess *api.Session, producer string, run tools.SourceRunCapture) {
			if sess == nil || sess.IsWorkerChild() {
				return
			}
			if producer != sessionverification.ProducerVerify && producer != sessionverification.ProducerCommand {
				return
			}
			if !run.IsCheck || strings.TrimSpace(run.CheckID) == "" || run.Verdict != api.SourceVerdictPassed {
				return
			}
			if strings.TrimSpace(run.UserIntentID) == "" {
				return
			}
			cues.RecordPassingCheck(completioncue.CheckFact{
				CheckID:          strings.TrimSpace(run.CheckID),
				SessionID:        strings.TrimSpace(sess.ID),
				WorkflowRunID:    strings.TrimSpace(run.WorkflowRunID),
				IntentID:         strings.TrimSpace(run.UserIntentID),
				SourceRevision:   run.SourceRevision,
				SourceRootDigest: run.SourceRootDigest,
			})
		})
	}
	m.Coordinator.Runtime = runtime
	m.Stops.SetCoordinator(runtime)
	m.Coordinator.Guidance.Bind(runtime.Kicks(), runtime.Anchors())
	m.ToolPolicy.SetSurface(runtime)
	m.Coordinator.Context.Runtime = runtime
	m.Coordinator.Tools.Results.Runtime = runtime
	m.Coordinator.Control.Runtime = runtime
	m.Coordinator.Assembly.Runtime = runtime
	m.Coordinator.Loop.Runtime = runtime
	m.Resources.Work.Coordinator = runtime
	m.RewindRuntime.Coordinator = runtime
	m.Observations = sessionobservation.New(store.Sessions, store.Submissions, runtime.CoordinatorLoop().Admission, runtime.CoordinatorLoop().Nudges, m.Runner.Turns)
	m.Processes.SetLoop(runtime.CoordinatorLoop().Waits, runtime.CoordinatorLoop().Nudges)
	m.Admission.SetLoop(runtime.CoordinatorLoop().Nudges, runtime.CoordinatorLoop().Cycles)
	m.ProjectControl.SetAnchors(runtime.Anchors())
	m.ProjectControl.SetNotices(m.Coordinator.Guidance)
	m.ProjectControl.SetFolderLists(func(ctx context.Context, sess *api.Session) (bool, error) {
		return runtime.Assembly().ListsFolders(ctx, sess)
	})
	m.Coordinator.Nudges.SetSurface(runtime)
	m.ReaderFacts.Bind(m.Coordinator.Context.WebSearchEnabled, m.Coordinator.Context.AllowedAgents)
	m.Coordinator.Guidance.SetRequestReader(m.Coordinator.Context.NextRequestReader)
	m.Coordinator.Guidance.SetCanResumeWait(runtime.CoordinatorLoop().Waits.HasInterruptedWait)
	m.Workers.SetRequestReader(m.Coordinator.Context.NextRequestReader)
	m.Coordinator.Guards.SetSurface(runtime)
	m.Coordinator.Batch.SetLoop(runtime.CoordinatorLoop().Waits)
	m.Runner.Settlement.SetRuntime(runtime)
	m.Runner.SetRuntime(runtime)

	m.Coordinator.Admission = m.Admission
	m.Coordinator.Runtime = runtime
	m.Coordinator.Workers = &coordinatorcontrol.Workers{Runtime: runtime, Batch: m.Coordinator.Batch, Settlement: m.Runner.Settlement, Admission: m.Admission, Changed: m.Workers.Changed, Results: m.Workers.Results}
	m.Coordinator.Owed = &coordinatorcontrol.Owed{Guidance: m.Coordinator.Guidance, Runtime: runtime, Results: m.Workers.Results, Command: m.Processes.EndedCommand}
	m.Coordinator.Owed.Bind()
	// A notice is as long as one tool result at most.
	m.Coordinator.Guidance.SetMessageLimit(func(ctx context.Context, sessionID string) (int, error) {
		sess, err := store.Sessions.Get(ctx, sessionID)
		if err != nil || sess == nil {
			return 0, err
		}
		limits, err := m.Limits.Effective(ctx, sess)
		return limits.MaxToolResultBytes, err
	})
	m.Coordinator.Loop.Owed = m.Coordinator.Owed.List
	m.Coordinator.Loop.JobOwed = m.Coordinator.Guidance.JobOwed
	m.Coordinator.Workers.Owed = m.Coordinator.Owed
	m.Coordinator.Scans.Owed = m.Coordinator.Owed
	m.Coordinator.Nudging.RoundNotice = m.Coordinator.Workers.RoundNotice
	m.Coordinator.Scans.Runtime = runtime

	m.Coordinator.Profiles = m.Profiles
	m.Coordinator.ToolPolicy = m.ToolPolicy
}
