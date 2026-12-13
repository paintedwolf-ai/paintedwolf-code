package boards

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/board"
	"github.com/lycaon/lycaon/internal/briefingstore"
	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/browser/renderhandle"
	"github.com/lycaon/lycaon/internal/browserengine"
	"github.com/lycaon/lycaon/internal/call"
	coordgrounding "github.com/lycaon/lycaon/internal/coordinator/grounding"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/grounding"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/promptattach"
	"github.com/lycaon/lycaon/internal/recall"
	scantoolapi "github.com/lycaon/lycaon/internal/scan/toolapi"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/decisions"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/page"
	reporttools "github.com/lycaon/lycaon/internal/tools/native/reporting"
	surveytools "github.com/lycaon/lycaon/internal/tools/native/survey"
	workertools "github.com/lycaon/lycaon/internal/tools/native/workercontrol"
	"github.com/lycaon/lycaon/internal/visual"
	"github.com/lycaon/lycaon/internal/visualscreen"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workermessaging"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/internal/workerstate"
)

// WireGroundingAndFindings wires grounding coordinators, progress, visual, and decision tools.
func (r *Runtime) WireGroundingAndFindings(ctx context.Context) error {
	r.deps.Sessions.Manager.Coordinator.Guards.SetRules(r.deps.Workflows.Rules)
	r.WorkerRecords = r.deps.Sessions.Manager.WorkerRecords
	if err := r.wireGroundingCoordinators(); err != nil {
		return err
	}
	if err := r.wireFindingAndProgressTools(); err != nil {
		return err
	}
	if err := r.wireVisualAndRenderTools(ctx); err != nil {
		return err
	}
	if err := r.wireDecisionAndCallTools(ctx); err != nil {
		return err
	}
	r.wireApprovalRationaleAttacher()
	return nil
}

func (r *Runtime) wireGroundingCoordinators() error {
	groundingCfg, err := grounding.LoadGroundingConfig()
	if err != nil {
		return fmt.Errorf("grounding config: %w", err)
	}
	ambientGate := coordgrounding.NewSimpleAmbientGroundingGate(groundingCfg)
	ambientState := grounding.NewStateStore()
	ambientCoord := coordgrounding.NewAmbientGroundingCoordinator(r.deps.Workers.Queue, ambientGate, groundingCfg, ambientState, r.deps.Sessions.Manager)
	ambientCoord.Events = r.deps.Events.Publisher
	ambientCoord.Pipeline = r.deps.Sessions.Manager.ToolPolicy.Pipeline
	ambientCoord.Names = r.WorkerRecords.NameByJob
	r.deps.Sessions.Manager.SetGroundingHook(ambientCoord)
	r.Grounding = &toolhost.GroundingService{
		Config:    groundingCfg,
		State:     grounding.NewStateStore(),
		Ledger:    r.deps.Storage.Sessions.Evidence,
		RejectFmt: r.deps.Execution.Rejections,
		Nudger:    r.deps.Sessions.Manager.Coordinator.Guidance,
	}
	return nil
}

func (r *Runtime) wireFindingAndProgressTools() error {
	r.Findings = findings.NewSQLStore(r.deps.Storage.Database)
	r.deps.Sessions.Manager.Workers.Notes.SetFindings(r.Findings)
	r.deps.Sessions.Manager.SetPeerRejectionFeed(workeroutcomes.NewPeerRejectionFeed())
	if r.deps.Workers.Cancel != nil {
		r.deps.Workers.Cancel.Names = r.WorkerRecords
	}
	r.deps.Sessions.Manager.SetWorkerMessages(&workermessaging.Delivery{Records: r.WorkerRecords})
	r.deps.Sessions.Manager.SetWorkerNames(r.WorkerRecords.NameByJob)
	if workers := r.deps.Sessions.Manager.Coordinator.Workers; workers != nil {
		workers.RoundProvenance = func(ctx context.Context, jobID string) (string, int64, string, int64, bool, error) {
			p, ok, err := r.WorkerRecords.RoundProvenanceByJob(ctx, jobID)
			return p.Worker, p.Ordinal, p.WorkflowWorkID, p.LatestSentSeq, ok, err
		}
	}
	r.deps.Sessions.Manager.SetJobNames(r.WorkerRecords)
	if err := native.RegisterMessageCoordinatorTool(r.deps.Execution.Host.Registry, workertools.MessageCoordinatorDeps{
		Records:    r.WorkerRecords,
		NeedsReply: r.deps.Sessions.Manager.Coordinator.Workers.MessageNeedsReply,
	}); err != nil {
		return fmt.Errorf("message_coordinator tool: %w", err)
	}
	if err := native.RegisterRecordFindingTool(r.deps.Execution.Host.Registry, reporttools.RecordFindingGates{
		Grounding: r.Grounding,
	}, r.Findings, r.rootSessionKey); err != nil {
		return fmt.Errorf("record_finding tool: %w", err)
	}
	r.Progress = progress.NewSQLStore(r.deps.Storage.Database, r.deps.Storage.Sessions)
	r.deps.Workflows.Manager.Fanout.Progress = r.Progress
	r.deps.Sessions.Manager.SetProgressStore(r.Progress)
	r.deps.Execution.Host.Commands.SetVerificationProgress(r.Progress, r.rootSessionKey)
	if err := native.RegisterUpdateProgressTool(r.deps.Execution.Host.Registry, r.Progress, r.rootSessionKey, r.deps.Sessions.Manager.Coordinator.ProgressClosure); err != nil {
		return fmt.Errorf("update_progress tool: %w", err)
	}
	if err := native.RegisterCompleteLegTool(r.deps.Execution.Host.Registry, r.deps.DecodeCompleteLeg); err != nil {
		return fmt.Errorf("complete_leg tool: %w", err)
	}
	if err := r.wireRecallTool(); err != nil {
		return err
	}
	return nil
}

func (r *Runtime) wireRecallTool() error {
	recallSvc := recall.NewService(r.deps.Storage.Database, r.deps.Storage.Directory)
	r.Recall = recallSvc

	bindings := native.DomainViewBindings{
		SharedFindings: board.ReadFindingsHandler(board.ToolDeps{
			Findings:    func() findings.Store { return r.Findings },
			RootSession: r.rootSessionKey,
		}),
	}
	if r.deps.Execution.Host != nil {
		bindings.SourceHistory = (&surveytools.SourceHistoryTool{
			Boundary: r.deps.Execution.Host.Boundary,
		}).Run
	}
	if r.deps.Workflows != nil && r.deps.Workflows.Manager != nil {
		bindings.WorkflowReview = r.deps.Workflows.Manager.Assignments.View
	}
	if r.deps.Scanning != nil {
		var accounting scantoolapi.InventoryAccounting
		if r.deps.Workflows != nil && r.deps.Workflows.Manager != nil {
			accounting = r.deps.Workflows.Manager.Inventory
		}
		var settingsSvc *settings.Service
		settingsSvc = r.deps.Settings.Service
		scanHandlers := r.deps.Scanning.RecordViewHandlers(r.deps.Execution.Rejections, settingsSvc, accounting)
		bindings.ScanList = scanHandlers.List
		bindings.ScanSummary = scanHandlers.Summary
		bindings.ScanFindings = scanHandlers.Findings
		bindings.ScanCompare = scanHandlers.Compare
	}
	if err := native.BindRecallDomainViews(recallSvc, bindings); err != nil {
		return fmt.Errorf("recall domain views: %w", err)
	}

	turnAuth := native.TurnReachRecordAuthorizer(recallSvc.RecordRegistry())
	recallSvc.SetRecordAuthorizer(func(ctx context.Context, caller recall.Caller, view string) bool {
		if turnAuth(ctx, caller, view) {
			return true
		}
		return r.isRecallProfileViewAllowed(ctx, caller, view)
	})
	recallSvc.SetRecordVisibility(func(ctx context.Context, caller recall.Caller, view string) bool {
		op, ok := recallSvc.RecordRegistry().OperationForView(view)
		if !ok || op == "" {
			return false
		}
		return r.isRecallOperationVisible(ctx, caller, op)
	})
	recallSvc.SetRecordOperationGate(func(ctx context.Context, caller recall.Caller, view, op string, params map[string]any) error {
		if op == "" {
			return &recall.ErrRecordDenied{View: view, Reason: "view has no mapped host operation"}
		}
		return r.evaluateRecallOperationAdmission(ctx, caller, op, params)
	})
	if err := native.RegisterRecallTool(r.deps.Execution.Host.Registry, recallSvc); err != nil {
		return fmt.Errorf("recall tool: %w", err)
	}
	return nil
}

// BindRecallDomainViews binds additional domain-service readers (such as
// worker.history and held.call) directly onto the boards recall service.
func (r *Runtime) BindRecallDomainViews(bindings native.DomainViewBindings) error {
	if r == nil || r.Recall == nil {
		return fmt.Errorf("recall service not initialized")
	}
	return native.BindRecallDomainViews(r.Recall, bindings)
}

func (r *Runtime) isRecallProfileViewAllowed(ctx context.Context, caller recall.Caller, view string) bool {
	if r == nil || r.deps.Execution.Host == nil || r.deps.Execution.Host.Boundary == nil || r.deps.Storage.Sessions == nil {
		return false
	}
	if reach := toolreach.FromContext(ctx); reach.Known() && reach.Status("recall") != toolreach.Callable {
		return false
	}
	sess, err := r.deps.Storage.Sessions.Sessions.Get(ctx, caller.SessionID)
	if err != nil || sess == nil {
		return false
	}
	profileID := sess.AgentType
	if profileID == "" {
		profileID = "coordinator"
	}
	if !slices.Contains(r.deps.Execution.Host.Boundary.RecallViews(profileID), view) {
		return false
	}
	return r.isRecallOperationVisible(ctx, caller, "recall")
}

func (r *Runtime) isRecallOperationVisible(ctx context.Context, caller recall.Caller, op string) bool {
	if r == nil || r.deps.Storage.Sessions == nil || r.deps.Sessions == nil || r.deps.Sessions.Manager == nil || r.deps.Sessions.Manager.Coordinator == nil || r.deps.Sessions.Manager.Coordinator.Guards == nil {
		return false
	}
	sess, err := r.deps.Storage.Sessions.Sessions.Get(ctx, caller.SessionID)
	if err != nil || sess == nil {
		return false
	}
	return toolpolicy.IsOperationVisible(ctx, r.deps.Sessions.Manager.Coordinator.Guards.Policy(), sess, op)
}

func (r *Runtime) evaluateRecallOperationAdmission(ctx context.Context, caller recall.Caller, op string, params map[string]any) error {
	if r == nil || r.deps.Storage.Sessions == nil || r.deps.Sessions == nil || r.deps.Sessions.Manager == nil || r.deps.Sessions.Manager.Coordinator == nil || r.deps.Sessions.Manager.Coordinator.Guards == nil {
		return &recall.ErrRecordDenied{View: op, Reason: "host admission policy is unavailable"}
	}
	sess, err := r.deps.Storage.Sessions.Sessions.Get(ctx, caller.SessionID)
	if err != nil || sess == nil {
		return &recall.ErrRecordDenied{View: op, Reason: "caller session is unavailable"}
	}
	return r.deps.Sessions.Manager.Coordinator.Guards.Policy().EvaluateInvoke(ctx, sess, op, params)
}

func (r *Runtime) wireVisualAndRenderTools(ctx context.Context) error {
	artifactRecords := visual.NewRecords(r.deps.Storage.Database, r.deps.Events.Outbox, visual.ArtifactProjection{
		Write: func(ctx context.Context, tx *sql.Tx, projectID string, rec visual.ArtifactRecord) error {
			return search.ProjectArtifactTx(ctx, tx, projectID, search.ProjectArtifactInput{
				ID:             rec.ID,
				Hash:           rec.ContentHash,
				Mime:           rec.Mime,
				Source:         rec.Source,
				Caption:        rec.Caption,
				EvidenceHandle: rec.EvidenceHandle,
				SessionID:      rec.SessionID,
				WorkflowRunID:  rec.WorkflowRunID,
				ToolCallID:     rec.ToolCallID,
				CreatedAt:      rec.CreatedAt,
			})
		},
		Delete: search.DeleteArtifactProjectionTx,
	})
	r.deps.Storage.Sessions.SetArtifactRecords(artifactRecords)
	r.Visual = visual.NewDurableStore(visual.DurableConfig{
		DataDir: r.deps.Storage.Directory,
		ArtifactsDir: func(projectID string) (string, error) {
			return project.HostSubdir(r.deps.Storage.Directory, projectID, "artifacts")
		},
		Lookup: func(ctx context.Context, sessionID string) (string, error) {
			sess, err := r.deps.Storage.Sessions.Sessions.Get(ctx, sessionID)
			if err != nil || sess == nil {
				return "", err
			}
			return sess.ProjectID, nil
		},
		ActiveRun: func(ctx context.Context, sessionID string) (string, error) {
			if r.deps.Workflows == nil || r.deps.Workflows.Manager == nil {
				return "", nil
			}
			run, err := r.deps.Workflows.Manager.Store.Runs.ActiveBySession(ctx, sessionID)
			if err != nil || run == nil {
				return "", err
			}
			return run.ID, nil
		},
		Records: artifactRecords,
	})
	r.deps.Sessions.Manager.SetVisualStore(r.Visual)
	releaseVisual := providerwire.SetVisualBytesResolver(func(sessionID, artifactID string) ([]byte, string, bool) {
		root := sessiontree.RootID(context.WithoutCancel(ctx), r.deps.Storage.Sessions.Sessions, sessionID)
		res := r.Visual.Resolve(context.WithoutCancel(ctx), root, artifactID)
		if !res.IsPresent() {
			return nil, "", false
		}
		return res.Bytes(), res.Meta().Mime, true
	})
	r.deps.Resources.Track("visual-bytes-resolver", 22, func(context.Context) error { releaseVisual(); return nil })
	if r.deps.Workflows != nil && r.deps.Workflows.Manager != nil {
		r.deps.Workflows.Manager.SetVisualArtifacts(r.Visual, r.rootSessionKey)
	}
	if err := visual.RegisterTestProducer(r.deps.Execution.Host.Registry); err != nil {
		return fmt.Errorf("emit_visual_fixture tool: %w", err)
	}
	browserCache := browserengine.ManagedCacheDir()
	renderBudgets, err := browser.LoadRenderBudgets()
	if err != nil {
		return fmt.Errorf("render budgets: %w", err)
	}
	r.BrowserRaster = browser.NewRasterizer(browserCache, renderBudgets)
	handleStore := renderhandle.NewStore()
	if err := native.RegisterRenderViewTool(r.deps.Execution.Host.Registry, r.deps.Execution.Host.Boundary, r.BrowserRaster, handleStore); err != nil {
		return fmt.Errorf("render_view tool: %w", err)
	}
	if err := r.deps.Sessions.Manager.Resources.RegisterCleanup("render-handles", 54, func(_ context.Context, sessionID string) error {
		handleStore.Release(sessionID)
		return nil
	}); err != nil {
		return err
	}
	matcher, _ := r.deps.Security.LoadMatcher(ctx, r.deps.TestSecretMatcher)
	screen := visualscreen.NewGate(visualscreen.NewScanner(nil).WithRenderedReferences(browser.RenderLoadsReference), matcher, r.deps.Security.Ask(r.deps.Execution.Host.Executor.Secrets, r.deps.Execution.Host.Authority.ApprovalsDisabled))
	if err := native.RegisterViewImageTool(r.deps.Execution.Host.Registry, page.ViewImageDeps{
		Boundary:      r.deps.Execution.Host.Boundary,
		Raster:        r.BrowserRaster,
		HandleStore:   handleStore,
		VisualStore:   r.Visual,
		Screen:        screen,
		RootSessionID: r.rootSessionKey,
	}); err != nil {
		return fmt.Errorf("view_image tool: %w", err)
	}
	r.BrowserPool = browser.NewPool(browserCache)
	pool := r.BrowserPool
	r.deps.Resources.Track("browser-pool", 60, func(context.Context) error { pool.Close(); return nil })
	if err := native.RegisterViewVideoTool(r.deps.Execution.Host.Registry, page.ViewVideoDeps{
		Boundary: r.deps.Execution.Host.Boundary,
		Pool:     r.BrowserPool,
		Screen:   screen,
		MaxBytes: promptattach.Active().Video.MaxBody.Int64(),
	}); err != nil {
		return fmt.Errorf("view_video tool: %w", err)
	}
	return nil
}

func (r *Runtime) wireDecisionAndCallTools(ctx context.Context) error {
	r.deps.Sessions.Decisions = decisions.NewSQL(r.deps.Storage.Database)
	r.deps.Sessions.Manager.SetDecisionStore(r.deps.Sessions.Decisions)
	shown := workerroster.NewShownQuestions()
	r.AnswerDecision = &worker.AnswerDecisionService{
		Queue:     r.deps.Workers.Queue,
		Decisions: r.deps.Sessions.Decisions,
		Resolver:  worker.NewSQLDecisionResolver(r.deps.Storage.Sessions, r.deps.Workers.Queue),
		Reject:    r.deps.Execution.Rejections,
		Shown:     shown,
	}
	if err := native.RegisterRequestDecisionTool(r.deps.Execution.Host.Registry, workertools.RequestDecisionDeps{
		Recorder:      r.deps.Sessions.Decisions,
		Artifacts:     r.Visual,
		RootSessionID: r.rootSessionKey,
	}); err != nil {
		return fmt.Errorf("request_decision tool: %w", err)
	}
	callLookup := call.StoreSessionLookup{Get: func(ctx context.Context, id string) (string, error) {
		sess, err := r.deps.Storage.Sessions.Sessions.Get(ctx, id)
		if err != nil {
			return "", err
		}
		if sess == nil {
			return "", call.ErrSessionNotFound
		}
		return sess.WorkspacePath, nil
	}}
	r.Calls = call.NewSQLManager(r.deps.Storage.Database, callLookup)
	r.deps.Sessions.Manager.Workers.Workspaces.SetCalls(r.Calls)

	r.Snapshot.Touches = r.deps.Sessions.Manager.Workers.Workspaces.Touches
	r.Snapshot.ActiveReservations = r.deps.Sessions.Manager.Workers.Workspaces.ReservationEntries

	r.deps.Sessions.Manager.SetWorkerQueue(r.deps.Workers.Queue, r.deps.Workers.Queue.Branches)
	r.deps.Sessions.Manager.SetWorkerRounds(r.deps.WorkersCfg.RoundPolicy())
	r.deps.Sessions.Manager.SetSessionWorkerAbort(r.deps.Workers.Cancel)
	roster := workerroster.Source{
		Reader:         r.WorkerReader(),
		Touches:        r.deps.Sessions.Manager.Workers.Workspaces.Touches,
		Shown:          shown,
		ChangedSummary: r.deps.Sessions.Manager.Workers.Digests.ChangedSummary,
	}
	r.deps.Sessions.Manager.SetWorkerRoster(roster.Template)
	r.deps.Sessions.Manager.Promotion.SetLatestResults(roster.LatestResults)
	if r.Snapshot != nil {
		r.Snapshot.NamedWorkers = roster.Board
	}
	r.deps.Sessions.Manager.SetWorkerResultNotices(roster.ResultNotice)
	r.deps.Sessions.Manager.SetWorkerResultFacts(roster.ResultFacts)
	records := r.WorkerRecords
	baseCtx := context.WithoutCancel(ctx)
	session.SetRoundCheckpoints(func(jobID string) (string, bool) {
		lookupCtx, cancel := context.WithTimeout(baseCtx, 5*time.Second)
		defer cancel()
		round, ok, err := records.RoundByJob(lookupCtx, jobID)
		if err != nil || !ok || round.SettledAt == "" {
			return "", false
		}
		return round.CheckpointID, true
	})
	r.deps.Resources.Track("round-checkpoints", 23, func(context.Context) error { session.SetRoundCheckpoints(nil); return nil })
	coordinator := func(sessionID string) workerrecords.Actor {
		return workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	}
	r.deps.Sessions.Manager.SetWorkerResults(func(ctx context.Context, sessionID, name string) (string, bool, error) {
		return roster.Reader.LatestResultJob(ctx, coordinator(sessionID), name)
	})
	r.deps.Sessions.Manager.SetResultJobs(func(ctx context.Context, sessionID, handle string) (string, bool, error) {
		ref, err := r.WorkerRecords.Result(ctx, coordinator(sessionID), handle)
		if errors.Is(err, workerrecords.ErrResultNotFound) {
			return "", false, nil
		}
		return ref.JobID, err == nil, err
	})
	r.deps.Sessions.Manager.SetDeliveredWorkers(func(ctx context.Context, sessionID string) (int, error) {
		return roster.Reader.CountState(ctx, coordinator(sessionID), workerstate.Delivered)
	})
	r.deps.Sessions.Manager.SetDeliveredWorkerIDs(func(ctx context.Context, sessionID string) ([]string, error) {
		return roster.Reader.StateResultJobIDs(ctx, coordinator(sessionID), workerstate.Delivered)
	})

	if err := call.RegisterHandoffTools(r.deps.Execution.Host.Registry, call.HandoffToolDeps{Calls: r.Calls}); err != nil {
		return fmt.Errorf("handoff tools: %w", err)
	}
	return nil
}

func (r *Runtime) wireApprovalRationaleAttacher() {
	briefings := r.deps.Providers.Briefings
	if r.deps.Execution.Host == nil || r.deps.Sessions.Checkpoints == nil || r.deps.Sessions.Manager == nil || r.Progress == nil || briefings == nil {
		return
	}
	var enabledFn func() bool
	if r.deps.Settings.Service != nil && r.deps.Settings.Service.Approvals != nil {
		perms := r.deps.Settings.Service.Approvals
		enabledFn = perms.AIRationaleEnabled
	}
	attacher := toolhost.NewApprovalRationaleAttacher(toolhost.ApprovalRationaleDeps{
		Cause:       briefingstore.NewCausal(r.deps.Storage.Database),
		Workers:     r.deps.Workers.Queue,
		Progress:    r.Progress,
		Root:        sessionRootResolver{store: r.deps.Storage.Sessions.Sessions},
		Engine:      briefings.Engine,
		Router:      briefings.Router,
		Pins:        briefings.Store,
		Checkpoints: r.deps.Sessions.Checkpoints,
		EnabledFn:   enabledFn,
	})
	r.deps.Execution.Host.Executor.Approvals.SetAIRationaleAttacher(attacher)
}

type sessionRootResolver struct {
	store sessiontree.Reader
}

func (s sessionRootResolver) RootSessionID(ctx context.Context, sessionID string) string {
	return sessiontree.RootID(ctx, s.store, sessionID)
}

// ReleaseAccounted lets the checklist latch release worker finishes whose
// results an operation accounted for.
func (r *Runtime) ReleaseAccounted(sessionID string, jobIDs []string) {
	ctx := context.Background()
	r.deps.Sessions.Manager.Coordinator.ProgressClosure.Release(r.rootSessionKey(ctx, sessionID), jobIDs)
}
