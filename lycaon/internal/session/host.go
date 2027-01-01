package session

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/governance"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/queue"
	"github.com/lycaon/lycaon/internal/session/authorization"
	"github.com/lycaon/lycaon/internal/session/batchcontrol"
	sessioncatalog "github.com/lycaon/lycaon/internal/session/catalog"
	"github.com/lycaon/lycaon/internal/session/chats"
	"github.com/lycaon/lycaon/internal/session/checkpointcontrol"
	"github.com/lycaon/lycaon/internal/session/closeoutassembly"
	"github.com/lycaon/lycaon/internal/session/closeoutevidence"
	"github.com/lycaon/lycaon/internal/session/closeouts"
	"github.com/lycaon/lycaon/internal/session/contextpreparation"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	"github.com/lycaon/lycaon/internal/session/curation"
	"github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/session/draftqueue"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/guidancedelivery"
	"github.com/lycaon/lycaon/internal/session/history"
	"github.com/lycaon/lycaon/internal/session/instructions"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	sessionlimits "github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/session/loading"
	"github.com/lycaon/lycaon/internal/session/naming"
	sessionobservation "github.com/lycaon/lycaon/internal/session/observation"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
	"github.com/lycaon/lycaon/internal/session/policyfeedback"
	"github.com/lycaon/lycaon/internal/session/policyindex"
	"github.com/lycaon/lycaon/internal/session/postturn"
	"github.com/lycaon/lycaon/internal/session/preparation"
	"github.com/lycaon/lycaon/internal/session/processcontrol"
	"github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/internal/session/progressclosure"
	"github.com/lycaon/lycaon/internal/session/projectcontrol"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/session/protection"
	"github.com/lycaon/lycaon/internal/session/readerfacts"
	"github.com/lycaon/lycaon/internal/session/recovery"
	"github.com/lycaon/lycaon/internal/session/researchwarm"
	"github.com/lycaon/lycaon/internal/session/resources"
	"github.com/lycaon/lycaon/internal/session/rewindruntime"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/sourcebrief"
	"github.com/lycaon/lycaon/internal/session/spendguard"
	"github.com/lycaon/lycaon/internal/session/stopping"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/submissions"
	"github.com/lycaon/lycaon/internal/session/submissionstate"
	"github.com/lycaon/lycaon/internal/session/toolcontext"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/session/turnadmission"
	"github.com/lycaon/lycaon/internal/session/turnclock"
	"github.com/lycaon/lycaon/internal/session/turnexecution"
	"github.com/lycaon/lycaon/internal/session/turnguards"
	"github.com/lycaon/lycaon/internal/session/turnnudges"
	"github.com/lycaon/lycaon/internal/session/turnsettlement"
	sessionverification "github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/session/viewcontext"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workerexecution"
	"github.com/lycaon/lycaon/internal/session/workerharness"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/session/workerresults"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type Host struct {
	ContextPreparation *contextpreparation.Service
	Resources          *resources.Service
	RewindRuntime      *rewindruntime.Service
	Coordinator        *coordinatorcontrol.Service
	ProjectControl     *projectcontrol.Service
	Admission          *turnadmission.Service
	Processes          *processcontrol.Service
	Promotion          *promotionstate.Service
	Runner             *turnexecution.Service
	Stops              *stopping.Service
	ToolPolicy         *policyfacts.Service
	ToolContext        *toolcontext.Service
	Verification       *sessionverification.Service
	Profiles           *profiles.Service
	Workers            *workerexecution.Service
	WorkerRecords      *workerrecords.Store
	Chats              *chats.Service
	Limits             *sessionlimits.Service
	SourceBriefs       *sourcebrief.Service
	ViewContexts       *viewcontext.Service
	Workspace          *sessionscope.Service
	Catalog            sessioncatalog.Service
	Observations       *sessionobservation.Service
	Submissions        *submissions.Service
	Decisions          decisions.Store
	// ReaderFacts resolves the host facts every prompt Reader of a session derives from.
	ReaderFacts *readerfacts.Resolver
}

// SetLoopbackProvenance installs host listener observation and provenance.
func (m *Host) SetLoopbackProvenance(p LoopbackProvenanceResolver) {
	if m != nil {
		observer, _ := p.(tools.LoopbackEndpointObserver)
		m.ToolContext.SetLoopbackObserver(observer)
		if dp, ok := p.(*DefaultLoopbackProvenance); ok {
			dp.SetHostSources(
				m.Chats,
				m.ToolContext.Project,
				func() *bgprocess.Registry {
					if m.Processes == nil {
						return nil
					}
					return m.Processes.Background
				},
			)
		}
	}
}

// announceEndedWork tells turn admission when work that kept a project busy has
// ended, so that a save waiting for it starts. A message can end without a turn,
// which its state reports. Admission sees the end of a turn and of a chat's round,
// workers included, by itself.
func (m *Host) announceEndedWork() {
	m.Processes.SetCommandEnded(m.Admission.ProjectWorkEnded)
	m.Chats.SetOnDeleted(m.Admission.ProjectWorkEnded)
	m.Stops.SetStopped(m.Admission.MaybePromote)
	m.Runner.SubmissionState.SetChanged(m.Admission.MaybePromote)
}

// NewHost acquires the session domains and binds their shared resources.
func NewHost(store *sessionstore.Repositories, modelSources Models, registry tools.ToolRegistry) *Host {
	client, svc, cfg, tracker := modelSources.Client, modelSources.Provider, modelSources.Limits, modelSources.Cost

	turnAuthorization := authorization.New()
	queueStore := queue.New()
	gate := lifecycle.New(store.Sessions)
	protection := protection.New()
	recovery := recovery.New(store.Sessions, store.Transcript, store.Submissions)
	turnClocks := turnclock.New(store.Sessions, store.Turns)
	m := &Host{
		Coordinator: &coordinatorcontrol.Service{Scans: &coordinatorcontrol.Scans{Sessions: store.Sessions}},
		Promotion:   promotionstate.New(),
		Workspace:   sessionscope.New(store.Sessions),
		Catalog:     sessioncatalog.New(store.Sessions),
	}
	var namers naming.Namers
	if svc != nil && svc.Utility != nil {
		namers = svc
	}
	m.WorkerRecords = workerrecords.New(store.DB())
	m.Coordinator.ProgressClosure = progressclosure.New(m.WorkerRecords)
	m.Coordinator.ProgressClosure.SetNames(m.WorkerRecords)
	turnCloseouts := closeouts.New(store.Sessions)
	turnExecution := execution.NewLifetime(gate)
	turnStatus := execution.NewStatus(store.Sessions, store.Transcript)
	turnTurns := execution.NewJournal(store.Turns)
	turnTurns.SetStopAuthority(turnExecution, gate)
	namingService := naming.New(store.Sessions, m.Workspace, namers, tracker)
	turnSubmissionState := submissionstate.New(store.Sessions, store.Transcript, store.Submissions, queueStore)
	drafts := draftqueue.New(store.Sessions, store.Submissions, queueStore, turnSubmissionState.Publish)
	turnTranscript := transcript.New(store.Sessions, store.Transcript, store.Turns, store.People, m.Workspace)
	turnTranscript.SetResults(store.Evidence)
	workerNotes := workeroutcomes.NewNotes(store.Sessions, store.Transcript, nil, nil, nil)
	m.Verification = sessionverification.New(store.Sessions, store.Transcript, m.Workspace, turnTranscript)
	m.Verification.SetDeliveries(store.Deliveries)
	m.Verification.Evidence = closeoutevidence.New(store.Sessions, store.Evidence)
	workerCards := workerresults.NewCards(store.Transcript, turnTranscript, nil, turnCloseouts)
	research := researchwarm.New(store.Sessions, gate, turnTranscript.Append)
	turnCuration := curation.New(store.Sessions, m.Workspace, gate, namingService, research)
	m.Coordinator.PolicyIndex = policyindex.New(store.Sessions, m.Workspace, governance.ListIndex)
	m.SourceBriefs = sourcebrief.New(store.Transcript, store.Turns, store.Evidence, m.Workspace)
	m.ViewContexts = viewcontext.New(store.Transcript)
	m.Limits = sessionlimits.New(cfg, m.Workspace)
	bindModelSources(svc, turnCuration, m.Limits)
	turnSpend := spendguard.New(m.Limits, tracker)
	var router *llm.StaticModelRouter
	if svc != nil {
		router = svc.Router
	}
	var models loading.Models
	if svc != nil && svc.Registry != nil {
		models = svc.Registry
	}
	m.Profiles = profiles.New(store.Sessions, &m.Catalog, m.Workspace)
	m.ToolPolicy = policyfacts.New(m.Profiles)
	m.Coordinator.Feedback = policyfeedback.New()
	workerState := workeroutcomes.NewState(workeroutcomes.StatePorts{SessionStore: store.Sessions, TranscriptStore: store.Transcript, Verification: m.Verification, Workspace: m.Workspace})
	m.Coordinator.Loading = loading.New(store.Sessions, store.Compaction, store.Turns, m.Workspace, router, models, tracker, nil, m.Profiles.EffectiveSkillsForProfile, workerState.ForSession)
	m.Coordinator.Loading.SetTextScreen(turnTranscript.ScreenSessionText)
	m.ToolPolicy.SetSources(store.Sessions, store.Evidence, m.Workspace, m.Coordinator.Feedback, m.Coordinator.Loading.Ledger)
	turnHistory := history.New(store.Sessions, store.Transcript, store.Compaction, gate, m.Workspace, m.Limits, router, m.Profiles.SessionRecordsReadable)
	m.Admission = turnadmission.New(store.Sessions, store.Submissions, gate, m.Workspace, turnTurns, queueStore)
	m.Submissions = submissions.New(store.Sessions, store.Submissions, store.People, queueStore, gate, recovery, turnSpend, drafts, turnSubmissionState, &turnExecution.Prompt, m.Admission.RunLocked, turnTranscript.AppendContinuation, m.Admission.RoundComplete, turnTurns.HostTurnBlockedStatus)
	captures := checkpointcontrol.NewCapture(m.Workspace.DataDir, store.Sessions, store.Checkpoints, m.Workspace)
	m.ToolContext = toolcontext.New(store.Sessions, store.Transcript, m.Workspace, m.Limits, m.Profiles, captures, turnExecution)
	m.ToolContext.SetWorkers(m.WorkerRecords, workerState.WorkerCycleIdle)
	m.ToolPolicy.SetScratchAvailable(func(ctx context.Context, sess *api.Session) bool {
		return strings.TrimSpace(m.ToolContext.ScratchDir(ctx, sess)) != ""
	})

	m.RewindRuntime = &rewindruntime.Service{Promotion: m.Promotion, Closeouts: turnCloseouts, ProgressClosure: m.Coordinator.ProgressClosure, History: turnHistory, Queue: queueStore, Drafts: drafts, Submissions: turnSubmissionState}
	rewinds := checkpointcontrol.NewRewinds(store.Sessions, store.Transcript, store.Rewind, captures, &turnExecution.Prompt, m.Workspace, nil, nil, nil, checkpointcontrol.Runtime{
		WorkersInFlight: func(ctx context.Context, sess *api.Session) (int, bool) {
			state := workerState.ForSession(ctx, sess)
			return state.WorkersInFlight, state.WorkersUnread != nil
		},
		ResetWorkers: m.RewindRuntime.ResetWorkers, ResetCoordinator: m.RewindRuntime.ResetCoordinator, ResetTurnLedgers: m.RewindRuntime.ResetTurnLedgers, ResetProgress: m.RewindRuntime.ResetProgress, ResetQueue: m.RewindRuntime.ResetQueue,
	})
	interruptions := execution.NewRecovery(store.Sessions, store.Turns, turnTranscript, turnStatus, rewinds, &m.Catalog)
	m.Resources = resources.New(&resources.Work{Execution: turnExecution, Curation: turnCuration, History: turnHistory.Runner, Research: research}, &resources.TurnState{Capture: &captures.Capture, Streams: turnTranscript.Streams, ProgressClosure: m.Coordinator.ProgressClosure, Closeouts: turnCloseouts, Spend: turnSpend, Promotion: m.Promotion, History: turnHistory, Gate: gate, PolicyIndex: m.Coordinator.PolicyIndex, Protection: protection}, &resources.ToolState{Policy: m.ToolPolicy}, &resources.Authority{})
	_ = m.Resources.RegisterDisposal("session-databases", 99, m.Workspace.DisposeDatabases)
	_ = m.Resources.RegisterDisposal("left-open-receipts", 98, func(_ context.Context, id string) error {
		turnSubmissionState.ForgetSession(id)
		return nil
	})
	m.Chats = chats.New(store.Sessions, &turnExecution.Prompt, queueStore, m.Resources.Registry, chats.Lifecycle{Gate: gate, Captures: captures, Naming: namingService, Research: research, Protection: protection, Recovery: recovery, Rewinds: rewinds, Drafts: drafts})
	m.Stops = stopping.New(store.Sessions, store.Submissions, turnTranscript, gate, turnExecution, m.Chats, queueStore, drafts, interruptions, turnStatus)
	workerChanged := workeroutcomes.NewChangedSummaries()
	workerCancellations := workeroutcomes.NewCancellations(workeroutcomes.CancellationPorts{Sessions: store.Sessions, Execution: turnExecution, Stops: m.Stops, Cards: workerCards})
	workerDelivery := workeroutcomes.NewDeliveryPolicy(workeroutcomes.DeliveryPolicyPorts{Sessions: store.Sessions, Profiles: m.Profiles, Facts: m.ToolPolicy, Feedback: m.Coordinator.Feedback})
	workerResults := workeroutcomes.NewResults(workeroutcomes.ResultPorts{Sessions: store.Sessions, Limits: m.Limits, Cancellations: workerCancellations, Closure: m.Coordinator.ProgressClosure})
	workerSummaries := workeroutcomes.NewSummaries(workeroutcomes.SummaryPorts{SessionStore: store.Sessions, Deliveries: store.Deliveries, TranscriptStore: store.Transcript, EvidenceStore: store.Evidence, Limits: m.Limits, Verification: m.Verification, Resources: m.Chats, Delivery: workerDelivery, Cards: workerCards, Changed: workerChanged, DataDir: func() string { return m.Workspace.DataDir }, InspectEntries: func(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef) ([]workercompletion.ChangedEntry, error) {
		if task == nil || (task.WorkspaceRoot == "" && !task.EffectiveScope().IsWrite() && CheckpointStoreDirForTask(task) == "") {
			return nil, nil
		}
		return InspectOverlayChangedEntries(ctx, task, roots, "")
	}, OverlayStatus: ResolveWorkerSummaryStatus, OverlayPending: OverlayAwaitingPromote})
	workerResults.SetSummaries(workerSummaries)
	m.Coordinator.Guidance = guidancedelivery.New(store.Sessions, store.Transcript, turnTranscript, workerState, workerResults, m.Coordinator.ProgressClosure)
	m.Coordinator.Guidance.SetToolResults(interruptions)
	m.Coordinator.Guidance.SetOwedResults(store.DB())
	m.Processes = processcontrol.New(store.DB(), store.Sessions, m.Verification, m.ToolPolicy, m.Coordinator.Guidance)
	m.Workers = workerexecution.New(store.Sessions, store.Evidence, m.Workspace, gate, m.Coordinator.Guidance, m.Limits, router, workerexecution.PeerServices{Deliveries: store.Deliveries, Cards: workerCards, Cancellations: workerCancellations, Delivery: workerDelivery, Summaries: workerSummaries, Results: workerResults, Changed: workerChanged, State: workerState, Notes: workerNotes, Workspaces: workerworkspace.New(store.Sessions, m.Workspace, newBranchWorkspace)})
	m.Workspace.SetFolders(m.Workers.Workspaces.Folders)
	m.Verification.SetWorkspaceTrackers(m.Workers.Workspaces)
	turnPreparation := preparation.New(turnHistory, m.Coordinator.Loading, m.Profiles, m.SourceBriefs, m.ViewContexts, m.ToolContext, m.Workers.Workspaces, m.Workers.State)
	turnPostTurn := postturn.New(store.Sessions, store.Transcript, m.Coordinator.Guidance)
	m.Coordinator.Batch = batchcontrol.New(store.Sessions, store.Transcript, workerState, m.Verification, m.Coordinator.Guidance)
	turnSettlement := turnsettlement.New(store.Sessions, gate, &turnExecution.Prompt, turnStatus, m.Workspace, m.Coordinator.Batch)
	turnSettlement.Clocks = turnClocks
	m.Stops.SetStopEnded(turnSettlement.SettleAfterStop)
	m.Coordinator.Nudges = turnnudges.New(m.Coordinator.Loading.Ledger, turnSpend)
	turnInstructions := instructions.New(store.Sessions, store.Transcript, turnTranscript, captures, m.Coordinator.Guidance.DeliverPending)
	turnInstructions.SetWaitEnds(func(ctx context.Context, sessionID string, show func(instructions.WaitEnd) error) error {
		return m.Coordinator.Runtime.CoordinatorLoop().Deliveries.DeliverEndedWaits(ctx, sessionID, func(ended loopwake.EndedWait) error {
			return show(instructions.WaitEnd{MessageID: ended.MessageID, Text: loopwake.WaitEndedText(ended.Condition), Shows: loopwake.WaitShows(ended.Condition)})
		})
	}, func(messageID string) { m.Coordinator.Runtime.CoordinatorLoop().Deliveries.WaitTold(messageID) })
	m.Runner = turnexecution.New(store.Sessions, store.Turns, svc, turnexecution.Components{Execution: turnExecution, Workspace: m.Workspace, Spend: turnSpend, Transcript: turnTranscript, Turns: turnTurns, Chats: m.Chats, SubmissionState: turnSubmissionState, Settlement: turnSettlement, Clocks: turnClocks, Closeouts: turnCloseouts, Guidance: m.Coordinator.Guidance, Curation: turnCuration, Status: turnStatus, Instructions: turnInstructions, Preparation: turnPreparation, Authorization: turnAuthorization, History: turnHistory, PostTurn: turnPostTurn, ToolResults: interruptions, Submissions: store.Submissions})
	interruptions.SetFinishAnswered(m.Runner.FinishAnsweredTurns)
	m.ReaderFacts = readerfacts.New(readerfacts.Sources{Catalog: &m.Catalog, Profiles: m.Profiles, Workspace: m.Workspace, Workspaces: m.Workers.Workspaces, ToolContext: m.ToolContext})
	m.Coordinator.Loading.SetHostFacts(m.ReaderFacts.HostFacts)
	m.Workers.Harness = workerharness.New(turnTranscript, store.Evidence, m.Profiles, m.ToolContext, m.Workers.Workspaces, m.Workspace, registry, m.Verification, OverlaySourceProofForWorkspaces(m.Workers.Workspaces))
	m.Admission.Bind(m.Runner, turnSettlement, m.Submissions)
	m.announceEndedWork()
	m.Coordinator.Closeout = closeoutassembly.New(store.Sessions, store.Transcript, store.Evidence, m.Workspace, m.Verification.Evidence)
	m.Coordinator.Closeout.SetSourceVerification(m.Verification)
	m.ProjectControl = projectcontrol.New(store.Sessions, m.Stops, turnStatus, m.Admission, m.Coordinator.Batch, turnInstructions, turnTranscript)
	m.ProjectControl.SetRootHistory(m.Workspace.RootHistory())
	m.ProjectControl.SetPrompts(turnSubmissionState)
	m.Profiles.SetPostureObserver(m.ProjectControl.ObserveSessionPosture)
	m.Profiles.SetExternalObserver(m.ProjectControl.ObserveSessionCommandExternal)
	m.Coordinator.Guards = turnguards.New(store.Sessions, store.Deliveries, m.ToolPolicy, m.Verification, m.Coordinator.Feedback, workerState, m.Workers, m.Workspace, m.Coordinator.Batch, m.Coordinator.ProgressClosure, turnCloseouts, m.Profiles, m.Limits)
	m.Coordinator.Guards.SetMessages(store.Transcript.GetMessages)
	turnSettlement.BindReportDelivery(store.Sessions, m.Coordinator.Guards)
	m.Coordinator.Guards.RecordTopology = m.Workers.Workspaces.RecordTopology
	m.Coordinator.Loading.SetPolicy(m.Coordinator.Guards.Policy)
	m.Resources.State.Settlement = turnSettlement
	m.Resources.State.Batch = m.Coordinator.Batch
	m.RewindRuntime.Settlement = turnSettlement
	m.RewindRuntime.Batch = m.Coordinator.Batch
	m.RewindRuntime.Touches = m.Workers.Workspaces.Touches
	acquireCoordinatorSources(m, store, client, svc, registry, tracker)
	bindCoordinatorRuntime(m, store)
	m.ContextPreparation = newContextPreparation(m)

	return m
}

// bindModelSources gives chat curation and the session limits the service's model
// policy and provider registry. One that the service lacks stays a nil interface.
func bindModelSources(svc *llm.Service, curated *curation.Service, limits *sessionlimits.Service) {
	if svc == nil {
		return
	}
	var curationPolicy curation.Policy
	var limitPolicy sessionlimits.ModelPolicySource
	if svc.Policy != nil {
		curationPolicy, limitPolicy = svc.Policy, svc.Policy
	}
	var providers curation.Providers
	var windows llm.ContextLengthLookup
	if svc.Registry != nil {
		providers, windows = svc.Registry, svc.Registry
	}
	curated.SetModelSources(curationPolicy, providers)
	limits.SetModelSources(limitPolicy, windows)
}

// Models binds the provider and accounting policy shared by turn and worker execution.
type Models struct {
	Client   modelcall.LLMClient
	Provider *llm.Service
	Limits   settings.SessionLimits
	Cost     cost.CostTracker
}

// BeginEngineShutdown marks torn-down turns as interrupted and stops background work.
func (m *Host) BeginEngineShutdown() {
	if m == nil {
		return
	}
	_ = m.Workspace.CloseDatabases()
	m.ContextPreparation.Stop()
	m.Runner.Settlement.BeginShutdown()
	m.Coordinator.Runtime.StopSleepTimers()
	m.Catalog.Stop()
	if m.Coordinator.PolicyIndex != nil {
		m.Coordinator.PolicyIndex.Stop()
	}
	if m.Workers != nil && m.Workers.Workspaces != nil {
		m.Workers.Workspaces.Close()
	}
	if m.Runner.Curation != nil {
		m.Runner.Curation.Stop()
	}
	if m.Runner.History != nil && m.Runner.History.Runner != nil {
		m.Runner.History.Runner.Stop()
	}
}

// WaitForEngineShutdown joins turns and detached catalog work before resource release.
func (m *Host) WaitForEngineShutdown(ctx context.Context) error {
	if m == nil {
		return nil
	}
	var errs []error
	errs = append(errs, m.ContextPreparation.Wait(ctx))
	errs = append(errs, m.Coordinator.Runtime.WaitSleepTimers(ctx))
	if m.Runner.Curation != nil {
		m.Runner.Curation.Wait(ctx)
	}
	if m.Runner.History != nil && m.Runner.History.Runner != nil {
		errs = append(errs, m.Runner.History.Runner.WaitContext(ctx))
	}
	errs = append(errs, m.Catalog.Wait(ctx), m.Workspace.CloseDatabases())
	if m.Coordinator.PolicyIndex != nil {
		errs = append(errs, m.Coordinator.PolicyIndex.Wait(ctx))
	}
	return errors.Join(errs...)
}
