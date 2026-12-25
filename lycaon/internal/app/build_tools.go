package app

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/app/workerruntime"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/boot"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/mcp"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/secretspan"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerops"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (b *serveBuilder) wireCoordinatorRuntime() error {
	b.server.Coordinator = b.sessions.Manager.Coordinator.Runtime
	waitConditions := make(map[string]map[string]bool, len(b.agents.ToolProfiles))
	watchConditions := make(map[string]map[string]bool, len(b.agents.ToolProfiles))
	for _, profile := range b.agents.ToolProfiles {
		allowed := make(map[string]bool, len(profile.WaitConditions))
		for _, condition := range profile.WaitConditions {
			allowed[condition] = true
		}
		waitConditions[profile.ID] = allowed
		allowedWatch := make(map[string]bool, len(profile.WatchConditions))
		for _, condition := range profile.WatchConditions {
			allowedWatch[condition] = true
		}
		watchConditions[profile.ID] = allowedWatch
	}
	waitStore := &awaitstore.Store{DB: b.storage.Database}
	subscriptions := b.server.Coordinator.CoordinatorLoop().Waits.Subscriptions
	authority := func(ctx context.Context, reg watch.Registration) (bool, watch.AuthorityReason, error) {
		return checkWatchAuthority(b, ctx, reg)
	}
	watchStore := newCoordinatorWatchStore(b.storage.Database, authority, b.sessions, subscriptions, b.workerRuntime)
	if watchStore != nil {
		if b.storage.Sessions != nil && b.storage.Sessions.Evidence != nil {
			watchStore.SetMatchReceiptMint(b.storage.Sessions.Evidence.MintWatchMatchReceiptTx)
		}
		if b.sessions != nil && b.sessions.Manager != nil && b.sessions.Manager.Verification != nil && b.sessions.Manager.Verification.Evidence != nil {
			b.sessions.Manager.Verification.Evidence.SetWatchMatches(watchStore)
		}
	}
	wireCoordinatorWatchDelivery(watchStore, b.storage.Database, b.sessions, b.server.Coordinator.CoordinatorLoop())
	if watchStore != nil {
		if b.execution.Host != nil && b.execution.Host.Commands != nil {
			b.execution.Host.Commands.SetDerivedWatches(derivedCommandWatchAdapter{store: watchStore})
		}
		wireWatchProducers(b, watchStore)
		wireStandingWatchHost(b, watchStore)
	}
	workerKnownFn := waitWorkerKnown(b.boards.WorkerRecords, b.workerRuntime.Tasks)
	if err := loopwake.RegisterWaitTool(b.execution.Host.Registry, subscriptions, loopwake.WaitToolDeps{
		Store: waitStore, Watches: watchStore, ProfileConditions: waitConditions,
		SecretMatcher: b.security.Matcher, RuntimeContext: b.startup.ctx,
		WorkerKnown: workerKnownFn,
	}); err != nil {
		return fmt.Errorf("wait tool: %w", err)
	}
	if err := watch.RegisterWatchTools(b.execution.Host.Registry, watch.ToolDeps{
		Store:             watchStore,
		ProfileConditions: watchConditions,
		SecretMatcher:     b.security.Matcher,
		WorkerKnown: func(sessionID, handle string) bool {
			return workerKnownFn == nil || workerKnownFn(b.startup.ctx, sessionID, handle)
		},
		ProcessKnown: func(sessionID, handle string) bool {
			if b.sessions == nil || b.sessions.Manager == nil || b.sessions.Manager.Processes == nil || b.sessions.Manager.Processes.Background == nil {
				return true
			}
			known, _ := b.sessions.Manager.Processes.Background.State(sessionID, handle)
			return known
		},
		ProjectChat: func(ctx context.Context, projectID string) bool {
			if b.storage.Projects == nil || projectID == "" {
				return false
			}
			p, err := b.storage.Projects.Get(ctx, projectID)
			return err == nil && p != nil && !p.IsDraft
		},
		StandingWatchExists: func(projectID, watchID string) bool {
			return watchStore != nil && watchStore.Standing().Exists(b.startup.ctx, projectID, watchID)
		},
		OverlappingStanding: func(ctx context.Context, projectID string, conditions []awaitstore.Condition) []watch.OverlappingStandingWatch {
			if watchStore == nil {
				return []watch.OverlappingStandingWatch{}
			}
			return watchStore.Standing().Overlapping(ctx, projectID, conditions)
		},
	}); err != nil {
		return fmt.Errorf("watch tools: %w", err)
	}
	if err := b.wireWaitRecovery(subscriptions, waitStore); err != nil {
		return err
	}
	b.wireCacheRefresh()

	if err := boot.ValidateServeWiring(boot.ServeWiring{
		PostureRegistry: b.agents.Postures,
		BundledRules:    b.workflows.BundledRules,
		RuleEngine:      b.workflows.Rules,
		SessionManager:  b.sessions.Manager,
		WorkflowManager: b.workflows.Manager,
	}); err != nil {
		return fmt.Errorf("serve wiring: %w", err)
	}
	return nil
}

func newCoordinatorWatchStore(
	database *db.Store,
	authority watch.AuthorityChecker,
	sessRuntime *sessions.Runtime,
	subscriptions *loopwake.WaitSubscriptions,
	workerRuntime *workerruntime.Runtime,
) *watch.Store {
	if database == nil {
		return nil
	}
	watchStore := watch.NewStore(database, nil, authority)
	if sessRuntime != nil && sessRuntime.Manager != nil && sessRuntime.Manager.Processes != nil {
		processes := sessRuntime.Manager.Processes
		processes.SetWatches(watchStore)
		watchStore.SetProcessLookup(processes.ProcessCompletion)
	}
	watchStore.SetLeaseWakeHandler(func(ctx context.Context, lease awaitstore.Lease, winner awaitstore.Condition) {
		if lease.WorkerJobID != "" {
			if subscriptions != nil && subscriptions.Waits != nil {
				subscriptions.Waits.BreakSleep(ctx, lease.SessionID, winner.Kind, true)
			}
			if workerRuntime != nil && workerRuntime.Queue != nil {
				_, _ = workerRuntime.Queue.ResumeReadyWaits(ctx)
			}
			return
		}
		if subscriptions != nil && subscriptions.Deliveries != nil {
			subscriptions.Deliveries.NotifyWatchLeaseResolved(ctx, lease.SessionID, lease.ID, winner)
		}
	})
	return watchStore
}

func wireCoordinatorWatchDelivery(
	watchStore *watch.Store,
	database *db.Store,
	sessRuntime *sessions.Runtime,
	coordLoop *loopwake.LoopEngine,
) {
	if watchStore == nil || database == nil || sessRuntime == nil || sessRuntime.Manager == nil {
		return
	}
	mgr := sessRuntime.Manager
	if mgr.Submissions != nil {
		mgr.Submissions.WatchStore = watchStore
	}
	mgr.SetWatchDelivery(&watch.Delivery{
		Store: watchStore,
		WorkerJobID: func(ctx context.Context, childSessionID string) string {
			var jobID string
			_ = database.QueryRowContext(ctx,
				`SELECT id FROM worker_jobs WHERE child_session_id = ? ORDER BY created_at DESC LIMIT 1`,
				childSessionID).Scan(&jobID)
			return jobID
		},
	})
	if coordLoop != nil {
		watchStore.SetAmbientWakeGate(watch.AmbientWakeGate{
			SessionEligible: mgr.Submissions.AmbientWakeEligible,
			WorkflowAdmit:   coordLoop.Admission.AdmitAmbientWatchWake,
			DispatchTurn: func(ctx context.Context, sessionID, submissionID, text string, admission *sessionstore.SubmissionAdmission) error {
				return coordLoop.Nudges.RunWatchWake(ctx, sessionID, "ambient_watch", func(ctx context.Context) error {
					_, err := mgr.Submissions.AmbientWatchWake(ctx, sessionID, submissionID, text, admission)
					return err
				})
			},
		})
	}
	if mgr.Coordinator.Guidance != nil {
		mgr.Coordinator.Guidance.SetKickAdmittedObserver(func(ctx context.Context, sessionID, kickID, subject, receiptID string) {
			if anchor.SameInform(kickID, anchor.ProcessFinished) && subject != "" {
				_ = watch.MarkPresentationAdmittedByHandle(ctx, watchStore, sessionID, subject, receiptID)
			}
		})
	}
	if mgr.Submissions != nil && mgr.Submissions.Gate != nil {
		gate := mgr.Submissions.Gate
		watchStore.SetTreeStoppingFunc(func(sessionID string) bool {
			return gate.InProgress(context.Background(), sessionID)
		})
	}
	if mgr.Stops != nil {
		mgr.Stops.SetWatchStop(watchTreeStopAdapter{store: watchStore})
	}
	if mgr.Runner != nil && mgr.Runner.Instructions != nil {
		mgr.Runner.Instructions.SetWatchFenceClearer(watchStore.ClearSessionStopFence)
	}
}

func (b *serveBuilder) registerCoordinatorTools() error {
	if err := b.workerRuntime.RegisterPlanTools(b.execution.Host.Registry); err != nil {
		return fmt.Errorf("blueprint worker plan tools: %w", err)
	}
	waits := &awaitstore.Store{DB: b.storage.Database}
	workerOps := &workerops.Service{
		Reader: b.boards.WorkerReader(), Agents: prompts.AgentMutationCapable,
		Accounted: b.boards.ReleaseAccounted, Release: b.workerRuntime.Queue.ReleaseAdmitted,
		Cancel: b.workerRuntime.Queue.Cancel,
		WakeParked: func(ctx context.Context, jobID string) error {
			settled, err := waits.SettleWorkerWait(ctx, jobID, awaitstore.Condition{Kind: "instruction", Outcome: "received"})
			if err != nil || !settled {
				return err
			}
			_, err = b.workerRuntime.Queue.ResumeReadyWaits(ctx)
			return err
		},
	}
	coordGate := b.coordinationRecordsAuthority()
	workerOps.CoordinationGate = coordGate
	if b.workerRuntime != nil {
		if b.workerRuntime.Topology != nil {
			b.workerRuntime.Topology.CoordinationGate = coordGate
			b.workerRuntime.Topology.ResolveCallerProfile = b.resolveSessionToolProfile
		}
	}
	taskDeps := taskToolDeps(b)
	taskDeps.Reviews = workerOps
	taskDeps.CoordinationGate = coordGate
	b.sessions.Manager.Coordinator.Guards.SetTaskIdentityResolver(taskDeps.IdentityResolver())
	b.sessions.Manager.Coordinator.Guards.SetAskInstructionCheck(workerOps.CheckAskInstruction)
	b.sessions.Manager.SetCoordinationRule(func(ctx context.Context, sess *wire.Session) (*inject.CoordinationRule, error) {
		denial, err := coordGate.RuleDenial(ctx, sess.ProjectID, sess.ID, sess.ID)
		if err != nil || denial == nil {
			return nil, err
		}
		return &inject.CoordinationRule{Name: denial.RuleName(), Scope: denial.Scope}, nil
	})
	if b.workflows != nil && b.workflows.Manager != nil {
		b.workflows.Manager.Verdicts.WorkerJobsSettled = workerOps.Reader.Records.SettledJobs
		b.workflows.Manager.Verdicts.OnVerdictWorkersAccounted = workerOps.AccountVerdictJobs
	}
	if err := worker.RegisterTaskTool(b.execution.Host.Registry, taskDeps); err != nil {
		return fmt.Errorf("task tool: %w", err)
	}
	if err := worker.RegisterAnswerDecisionTool(b.execution.Host.Registry, worker.AnswerDecisionToolDeps{
		Answer: b.boards.AnswerDecision, Workers: workerOps,
	}); err != nil {
		return fmt.Errorf("answer_decision tool: %w", err)
	}
	if err := worker.RegisterWorkerTools(b.execution.Host.Registry, worker.WorkerToolDeps{
		Ops: workerOps, Queue: b.workerRuntime.Queue, Tasks: b.workerRuntime.Tasks, Workers: b.worker.cfg, Plan: b.workerRuntime.Plan, Workflow: b.workflows.Manager.Fanout, ComposePrompt: b.composeWorkerAssignment,
	}); err != nil {
		return fmt.Errorf("worker tools: %w", err)
	}
	b.execution.Host.Boundary.SetMergeReconcileAllowlister(b.sessions.Manager.Promotion)
	lanes := &worker.WorkerLanes{
		Lanes:   workerlane.New(b.workerRuntime.Workspace, b.boards.WorkerRecords),
		Records: b.boards.WorkerRecords,
		State:   workerlane.NewM14State(b.workerRuntime.Tasks),
	}
	if b.workerRuntime.Recovery != nil {
		lanes.Checkpoints = b.workerRuntime.Recovery
	}
	b.workerRuntime.Queue.Branches.SetWorkerLanes(lanes)
	workerMergeSvc := &worker.MergeService{
		Lanes: lanes, Queue: b.workerRuntime.Tasks, Branches: b.workerRuntime.Queue.Branches, Store: b.workerRuntime.Promotions, Workspace: b.workerRuntime.Workspace,
		Reject: b.execution.Rejections, Names: b.boards.WorkerRecords, Sessions: b.workerRuntime.Tasks,
		Reconcile: b.sessions.Manager.Promotion, Captures: b.sessions.Manager.Chats.Captures,
		Coord:      b.sessions.Manager.Workers.Workspaces,
		OnPromoted: b.workerRuntime.NotifyPromotedTask, Projects: b.storage.Projects, Scans: b.scanning.Triggers,
		SourceLedger: b.storage.SourceLedger, SourceHistory: b.storage.SourceLedger.Walk,
		DataDir: b.storage.Directory, Accounted: b.boards.ReleaseAccounted,
		Reports: worker.ChangeReportDeps{
			SourceRuns: b.sessions.Manager.Verification.WorkerSourceRuns,
			Messages: func(ctx context.Context, childSessionID string) ([]wire.Message, error) {
				return b.storage.Sessions.Transcript.GetMessages(ctx, childSessionID)
			},
		},
	}
	workerMergeSvc.Evidence = worker.SourceEvidenceContext{
		Workspaces:     b.sessions.Manager.Workers.Workspaces,
		SourceRevision: b.sessions.Manager.Verification.WorkerRevision,
		DeclaredCommand: func(ctx context.Context, task *wire.WorkerTask) string {
			if task == nil {
				return ""
			}
			return b.sessions.Manager.Verification.SourceVerifyCommand(ctx, task.WorkspacePath)
		},
	}
	b.worker.merge = workerMergeSvc
	if err := b.registerRecovery(bootrecovery.Entry{
		// Reconcile database and worktree state under the lease after graph wiring.
		Name: "worker-merge-applies", Kind: bootrecovery.KindReconcile, Phase: bootrecovery.PhaseServe,
		Run: workerMergeSvc.RecoverOrphanedMergeApplies,
	}); err != nil {
		return err
	}
	cancelDeps := worker.CancelToolDeps{
		Cancel:  b.workerRuntime.Cancel,
		Workers: workerOps,
	}
	if err := worker.RegisterWorkerCancelTool(b.execution.Host.Registry, cancelDeps); err != nil {
		return fmt.Errorf("worker_cancel tool: %w", err)
	}
	guard := func(ctx context.Context, sessionID string, args map[string]any, earlier []wire.WorkerTask) error {
		return b.sessions.Manager.Coordinator.Guards.BeforeWorkerRow(ctx, sessionID, args, earlier)
	}
	if err := b.bindRecordWrites(worker.NewWorkerRows(taskDeps, cancelDeps, b.workerRuntime.Queue, guard)); err != nil {
		return err
	}
	b.sessions.Manager.ProjectControl.SetOverlayPromoter(workerMergeSvc)
	if err := worker.RegisterOverlayTools(b.execution.Host.Registry, worker.OverlayToolDeps{
		Merge:   workerMergeSvc,
		Results: workerOps,
	}); err != nil {
		return fmt.Errorf("overlay tools: %w", err)
	}
	if err := tools.ValidateBootToolClaimsHonest(b.execution.Host.Registry); err != nil {
		return fmt.Errorf("boot tool claims: %w", err)
	}
	profileByID := make(map[string]sandbox.ToolProfile, len(b.agents.ToolProfiles))
	for _, p := range b.agents.ToolProfiles {
		profileByID[p.ID] = p
	}
	if err := orchestration.ValidateAgentSkillSurface(b.agents.Registry, profileByID); err != nil {
		return fmt.Errorf("agent skill surface: %w", err)
	}
	return nil
}

// taskToolDeps wires the task tool to the queue, the workflow's planned legs,
// and the worker assignment prompt.
func taskToolDeps(b *serveBuilder) worker.TaskToolDeps {
	return worker.TaskToolDeps{
		Queue:         b.workerRuntime.Queue,
		Agents:        b.agents.Registry,
		Workers:       b.worker.cfg,
		Workflow:      b.workflows.Manager.Fanout,
		WorkflowWork:  b.workflows.Manager.Fanout.WorkflowWork,
		TaskReceipt:   b.workerRuntime.Tasks.TaskReceipt,
		WorkerRecords: b.boards.WorkerRecords,
		Plan:          b.workerRuntime.Plan,
		HeadSHA:       b.git.mgr,
		ComposePrompt: b.composeWorkerAssignment,
		WebSearchEnabled: func() bool {
			if b.boards == nil || b.boards.WebRuntime.Config == nil {
				return true
			}
			return b.boards.WebRuntime.Config.SearchEnabled()
		},
	}
}

func (b *serveBuilder) resolveSessionToolProfile(ctx context.Context, sessionID string) (string, bool) {
	if b.agents.Registry == nil {
		return "", false
	}
	agentType := orchestration.ProfileCoordinator
	if b.storage.Sessions != nil && b.storage.Sessions.Sessions != nil && strings.TrimSpace(sessionID) != "" {
		sess, err := b.storage.Sessions.Sessions.Get(ctx, sessionID)
		if err != nil || sess == nil {
			return "", false
		}
		if a := strings.TrimSpace(sess.AgentType); a != "" {
			agentType = a
		}
	}
	def, err := b.agents.Registry.Get(agentType)
	if err != nil {
		return "", false
	}
	p := strings.TrimSpace(def.ToolProfile)
	return p, p != ""
}

func evaluateCoordinationRuleDenial(ctx context.Context, gate hitl.ApprovalGate, scope hitl.ActionScope) (*workeradmission.CoordinationRuleDenial, error) {
	if gate == nil {
		return nil, &workeradmission.CoordinationAuthorityUnavailableError{Reason: "approval_gate_unavailable"}
	}
	// Leave Invocation.Tool empty so tool-category deny rules (e.g. tool: task)
	// are never misclassified as records:coordination denials.
	res, err := gate.Evaluate(ctx, hitl.ProposedAction{
		Scope: scope,
		Resources: hitl.ActionResources{
			ApprovalCategory: string(settings.ApprovalCategoryRecords),
			ApprovalSubject:  string(recordrelations.CoordinationKind),
		},
	})
	if err != nil {
		return nil, &workeradmission.CoordinationAuthorityUnavailableError{
			Reason: "approval_backend_failed",
			Cause:  err,
		}
	}
	if res == nil || !res.Denied {
		return nil, nil
	}
	matched := make([]workeradmission.CoordinationRuleMatch, 0, len(res.MatchedRules))
	for _, m := range res.MatchedRules {
		matched = append(matched, workeradmission.CoordinationRuleMatch{
			Category: m.Category,
			Pattern:  m.Pattern,
			Effect:   m.Effect,
			UnitID:   m.UnitID,
			PackID:   m.PackID,
			Scope:    m.Scope,
		})
	}
	return workeradmission.ExtractCoordinationRecordsDenial(res.Denied, matched), nil
}

// sessionProjectDir is the folder whose approvals.yaml applies to the session.
func (b *serveBuilder) sessionProjectDir(ctx context.Context, sessionID string) (string, error) {
	sess, err := b.storage.Sessions.Sessions.Get(ctx, sessionID)
	if err != nil {
		return "", err
	}
	if sess == nil {
		return "", fmt.Errorf("session %q unavailable", sessionID)
	}
	return b.sessions.Manager.Workspace.ActivePath(ctx, sess)
}

func (b *serveBuilder) coordinationRecordsAuthority() *workeradmission.CoordinationRecordsGate {
	checkRuleDenial := func(ctx context.Context, projectID, sessionID, rootSessionID string) (*workeradmission.CoordinationRuleDenial, error) {
		if b.execution.Host == nil || b.execution.Host.Authority == nil {
			return nil, &workeradmission.CoordinationAuthorityUnavailableError{Reason: "approval_gate_unavailable"}
		}
		projectDir, err := b.sessionProjectDir(ctx, sessionID)
		if err != nil {
			return nil, &workeradmission.CoordinationAuthorityUnavailableError{Reason: "project_rules_unavailable", Cause: err}
		}
		return evaluateCoordinationRuleDenial(ctx, b.execution.Host.Authority.ApprovalGate(), hitl.ActionScope{
			ProjectID:     projectID,
			ProjectDir:    projectDir,
			SessionID:     sessionID,
			RootSessionID: rootSessionID,
		})
	}
	return &workeradmission.CoordinationRecordsGate{
		ProfileAllowsCoordination: func(ctx context.Context, sessionID, profileID string) (bool, bool) {
			if b.execution.Host == nil || b.execution.Host.Boundary == nil {
				return false, false
			}
			reach, ok := b.execution.Host.Boundary.ProfileRecordsReach(ctx, sessionID, profileID, recordrelations.Topology{})
			if !ok {
				return false, false
			}
			return reach.AllowedKind(recordrelations.CoordinationKind), true
		},
		ResolveAgentProfile: func(agentType string) (string, bool) {
			if b.agents.Registry == nil {
				return "", false
			}
			def, err := b.agents.Registry.Get(agentType)
			if err != nil {
				return "", false
			}
			return def.ToolProfile, def.ToolProfile != ""
		},
		CheckRuleDenial: checkRuleDenial,
	}
}

func (b *serveBuilder) wireMCP() error {
	mcpOpts := mcp.RuntimeOptions{
		OnSettingsChange: func() {
			if b.events.Hub != nil {
				_ = b.events.Hub.Publish(b.startup.ctx, wire.EventTopicSettings, events.PublishKey{Facet: string(wire.SettingsAreaMcp)}, wire.SettingsEvent{
					Area:   wire.SettingsAreaMcp,
					Scope:  wire.SettingsScopeGlobal,
					Action: "updated",
				})
			}
		},
	}
	if b.startup.cfg.TestMCPConnector != nil {
		mcpOpts.Connector = b.startup.cfg.TestMCPConnector
	}
	if b.startup.cfg.TestMCPGlobalOverridePath != "" {
		mcpOpts.GlobalOverridePath = b.startup.cfg.TestMCPGlobalOverridePath
	}
	var err error
	b.server.MCP, err = mcp.NewRuntime(mcpOpts)
	if err != nil {
		return fmt.Errorf("mcp registry: %w", err)
	}
	b.startup.resources.setMCP(b.server.MCP)
	b.security.BindMCPInventory(b.server.MCP.Catalog)
	b.server.MCP.Tools.SetToolRegistry(b.execution.Host.Registry)
	b.server.MCP.Connections.SetAPIAccess(b.identity.Token)
	if b.execution.Host != nil {
		b.execution.Host.Authority.SetMCPToolPinSource(b.server.MCP.Tools)
	}
	b.server.MCP.Catalog.SetProjectOverlayGate(b.settings.ProjectSurfaceGate(projectcontrib.SurfaceProjectMCP, b.storage.Projects).AppliesPath)
	if err := wireDestinationConfig(b); err != nil {
		return err
	}
	// Device inspection may inspect every registered project root.
	b.server.MCP.Connections.SetDeviceProbeRoots(func() []string {
		if b.boards == nil {
			return nil
		}
		paths, err := b.boards.ProjectRootPaths(b.startup.ctx)
		if err != nil {
			return nil
		}
		return paths
	})
	if matcher, err := b.security.LoadMatcher(b.startup.ctx, b.startup.cfg.TestSecretMatcher); err != nil {
		return err
	} else {
		capabilities := b.security.Capabilities()
		var capturePrimer captureprojection.ManagedSecretPrimer
		if capabilities != nil {
			capturePrimer = capabilities.RememberProjectValues
		}
		captureProjector := captureprojection.New(matcher, capturePrimer)
		if capabilities != nil {
			captureProjector.SetManagedSecretGeneration(capabilities.ScreeningGeneration)
		}
		if b.interactions.Processes != nil {
			b.interactions.Processes.Output.SetCaptureProjector(captureProjector)
		}
		if recorder, ok := b.sessions.Invocations.(*invocation.SQLRecorder); ok && b.execution.Host != nil && b.execution.Host.Commands != nil {
			b.sessions.Manager.Verification.SetSettlementReader(recorder.VerificationBindings())
			programSettings, err := settings.LoadCommandProgramsSettings()
			if err != nil {
				return err
			}
			if err := b.execution.Host.Commands.SetProgramServices(toolhost.ProgramServices{
				Recorder: recorder, Blobs: blobstore.Store{Root: b.storage.Directory}, Projector: captureProjector,
				Progress: b.sessions.Manager.Coordinator.Guards, Sessions: b.storage.Sessions.Sessions,
				Provenance: b.storage.Sessions.Evidence, SourceObserver: b.storage.Sessions.Evidence,
				UnreadMessages: b.boards.WorkerMessages.Unread,
				SourceRuns:     b.sessions.Manager.Verification, ExternalHidden: programSettings.ExternalHidden(),
				Clock: b.startup.cfg.TestProgramClock, GitStartSSH: b.startup.cfg.TestGitStartSSH,
			}); err != nil {
				return err
			}
		}
		if b.interactions.Preview != nil {
			b.interactions.Preview.SetCaptureProjector(captureProjector)
		}
		if b.boards != nil && b.boards.BrowserPool != nil {
			b.boards.BrowserPool.SetCaptureProjector(captureProjector)
		}
		if b.boards != nil && b.boards.BrowserRaster != nil {
			b.boards.BrowserRaster.SetCaptureProjector(captureProjector)
		}
		b.server.MCP.Calls.SetSecretScreen(matcher, b.security.Ask(b.execution.Host.Executor.Secrets, b.execution.Host.Authority.ApprovalsDisabled))
		if b.execution.Host != nil && b.execution.Host.Executor != nil {
			b.execution.Host.Executor.Secrets.SetSecretMatcher(matcher)
			b.execution.Host.Executor.Secrets.SetSecretIgnores(b.security.Ignores)
		}
		// Editor spans preview outbound screening.
		b.security.Spans = secretspan.New(matcher)
		b.security.BindTranscript(matcher, b.sessions.Manager.Runner.Transcript)
		if b.providers.Service != nil && b.providers.Service.Registry != nil {
			screen := llm.NewModelSecretScreen(matcher, b.security.Ask(b.execution.Host.Executor.Secrets, b.execution.Host.Authority.ApprovalsDisabled))
			if capabilities != nil {
				screen.SetManagedSecretEvidence(func(ctx context.Context, projectID, rootSessionID string) ([]secretmatch.Remembered, error) {
					return b.security.ModelScreeningValuesForWait(ctx, tools.CredentialWait{
						ProjectID: projectID, SessionID: rootSessionID, ObserveRootWait: llm.CredentialRootWaitRecorder(ctx),
					})
				})
				screen.SetManagedSecretEvidenceIfCurrent(func(ctx context.Context, projectID, rootSessionID string) ([]secretmatch.Remembered, bool, error) {
					return b.security.ModelScreeningValuesIfCurrent(ctx, projectID, rootSessionID)
				})
				screen.SetManagedSecretAdopter(func(ctx context.Context, req llm.ManagedSecretAdoptRequest) (string, error) {
					put, putErr := capabilities.Put(ctx, secretcap.PutRequest{
						ProjectID: req.ProjectID, ChatSessionID: req.RootSessionID, SessionID: req.SessionID,
						OperationID: req.OperationID, Name: req.Name, Purpose: req.Purpose,
						Scope: secretcap.ScopeChat, Origin: secretcap.OriginDetected, Value: req.Value,
					})
					return put.Metadata.Reference, putErr
				})
			}
			b.providers.Service.Registry.SetOutboundSecretScreen(screen)
		}
	}
	if err := b.server.MCP.Catalog.Load(b.startup.ctx); err != nil {
		return fmt.Errorf("mcp registry: %w", err)
	}
	if b.execution.Host != nil && b.execution.Host.Executor != nil {
		b.execution.Host.Executor.Rejections.SetMCPCatalog(b.server.MCP.Catalog)
	}
	if b.sessions != nil && b.sessions.Manager != nil {
		b.sessions.Manager.ToolPolicy.SetMCPRuntime(b.server.MCP.Catalog)
	}
	return nil
}

type watchTreeStopAdapter struct {
	store *watch.Store
}

func (a watchTreeStopAdapter) FenceWatches(ctx context.Context, sessionIDs []string) error {
	return a.store.FenceSessions(ctx, sessionIDs)
}

func (a watchTreeStopAdapter) ReconcileStoppedWatches(ctx context.Context, sessionIDs []string) (int, error) {
	summary, err := a.store.ReconcileStoppedSessions(ctx, sessionIDs...)
	return summary.CanceledCount, err
}

type derivedCommandWatchAdapter struct {
	store *watch.Store
}

func (a derivedCommandWatchAdapter) HandoffCommand(
	ctx context.Context,
	tc tools.ToolContext,
	commandHandle string,
	outputCursor int64,
) (command.DerivedCommandHandoff, bool, error) {
	if !a.store.Configured() {
		return command.DerivedCommandHandoff{}, false, nil
	}
	owner := watch.ScopeOwner(tc.Identity.ProjectID, tc.Identity.SessionID, tc.Identity.WorkerJobID)
	var rootPaths []string
	for _, root := range tc.Source.Roots {
		if root.Path != "" {
			rootPaths = append(rootPaths, root.Path)
		}
	}
	authority := watch.Authority{
		WorkspaceID:   tc.Source.ActiveRootID,
		RootPaths:     rootPaths,
		LoopbackPorts: append([]uint16(nil), tc.Local.LoopbackConnectPorts...),
	}
	h, err := a.store.HandoffDerivedCommand(ctx, owner, authority, commandHandle, outputCursor)
	if err != nil {
		return command.DerivedCommandHandoff{}, false, err
	}
	return command.DerivedCommandHandoff{
		Handle:        h.Handle,
		WatchHandle:   h.WatchHandle,
		WaitCondition: h.WaitCondition,
		OutputCursor:  h.OutputCursor,
	}, true, nil
}

func (derivedCommandWatchAdapter) HandoffBound(commandHandle string, outputCursor int64) command.DerivedCommandHandoff {
	h := watch.DerivedCommandHandoffBound(commandHandle, outputCursor)
	return command.DerivedCommandHandoff{Handle: h.Handle, WatchHandle: h.WatchHandle, WaitCondition: h.WaitCondition, OutputCursor: h.OutputCursor}
}

func (a derivedCommandWatchAdapter) ReconcileShellJoin(ctx context.Context, tc tools.ToolContext, commandHandle string) error {
	if !a.store.Configured() {
		return nil
	}
	owner := watch.ScopeOwner(tc.Identity.ProjectID, tc.Identity.SessionID, tc.Identity.WorkerJobID)
	return a.store.ReconcileShellJoin(ctx, owner, commandHandle)
}
