package lifecycle

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/hostctx"
	"github.com/lycaon/lycaon/internal/observability"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// Admission owns session start serialization and reviewed workflow activation.
type Admission struct {
	Runs                       RunReader
	Starts                     StartRepository
	SessionStore               Sessions
	TurnStore                  Turns
	Resolver                   *workflowcatalog.Resolver
	Events                     *events.Publisher
	Barrier                    StartBarrier
	Controls                   *Commands
	Cleanup                    *Cleanup
	Publication                Publication
	Plans                      Plans
	Approvals                  Approvals
	Phases                     Phases
	Settlement                 Settlement
	Requests                   RequestAdmission
	Feedback                   FeedbackNotifications
	CaptureTurnForContinuation func(string) func()
	guards                     sync.Map
}

func (m *Admission) Guard(sessionID string) *sync.Mutex {
	guard, _ := m.guards.LoadOrStore(sessionID, &sync.Mutex{})
	return guard.(*sync.Mutex)
}

func (m *Admission) ForgetSession(sessionID string) { m.guards.Delete(sessionID) }

var workflowStartLog = observability.LazyComponent("workflow_start")

// Start creates a running workflow for a session.
func (m *Admission) Start(ctx context.Context, sessionID string, req api.StartWorkflowRunRequest) (*api.WorkflowRun, error) {
	return m.start(ctx, sessionID, req, "")
}

// StartHuman creates a human-authorized workflow run.
func (m *Admission) StartHuman(ctx context.Context, sessionID string, req api.StartWorkflowRunRequest) (*api.WorkflowRun, error) {
	return m.HumanText(ctx, sessionID, req, "")
}

type automaticHumanReplacementKey struct{}

func (m *Admission) HumanText(ctx context.Context, sessionID string, req api.StartWorkflowRunRequest, slashText string) (*api.WorkflowRun, error) {
	ctx = context.WithValue(hostctx.WithHumanWorkflowStart(ctx), automaticHumanReplacementKey{}, true)
	finish := m.beginStartingWorkflowActivity(ctx, sessionID)
	defer finish()
	return m.start(ctx, sessionID, req, slashText)
}

// beginStartingWorkflowActivity covers phase entry before the initial wake turn.
func (m *Admission) beginStartingWorkflowActivity(ctx context.Context, sessionID string) func() {
	if m == nil || m.Events == nil || (m.SessionStore == nil || m.TurnStore == nil) {
		return func() {}
	}
	sess, err := m.SessionStore.Get(ctx, sessionID)
	if err != nil || sess == nil {
		return func() {}
	}
	key := sess.ProjectID
	event := api.ActivityEvent{
		ActivityID: uuid.NewString(),
		SessionID:  sessionID,
		Kind:       api.ActivityKindStartingWorkflow,
		Status:     api.ActivityStatusActive,
		StartedAt:  time.Now().UTC(),
		Role:       observability.SessionCallRole(sess.ParentSessionID).Activity(),
	}
	m.Events.PublishActivity(ctx, key, event.SessionID, event)
	var once sync.Once
	return func() {
		once.Do(func() {
			event.Status = api.ActivityStatusDone
			m.Events.PublishActivity(context.WithoutCancel(ctx), key, event.SessionID, event)
		})
	}
}

type initializedWorkflowStart struct {
	Run      *api.WorkflowRun
	Vars     map[string]any
	Mutation runstate.StartMutation
}

func (m *Admission) start(ctx context.Context, sessionID string, req api.StartWorkflowRunRequest, slashText string) (*api.WorkflowRun, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ambientStart := hostctx.AmbientAttach(ctx)
	humanStart := !ambientStart && (hostctx.HumanWorkflowStart(ctx) || strings.TrimSpace(slashText) != "")
	if !humanStart && !ambientStart {
		return nil, runstate.ErrWorkflowStartRequiresHumanApproval
	}
	var started *workflowStartResult
	start := func() error {
		var err error
		started, err = m.startAdmitted(ctx, sessionID, req, slashText, humanStart, ambientStart)
		return err
	}
	var err error
	if m.Barrier != nil && !StopRepair(ctx) {
		err = m.Barrier.WithSessionTreeAdmission(ctx, sessionID, start)
	} else {
		err = start()
	}
	if err != nil {
		return nil, err
	}
	// Curation takes a separate stop admission after the start gate releases.
	m.Requests.NotifyAccepted(ctx, sessionID, started.Request)
	return started.Run, nil
}

type workflowStartResult struct {
	Run     *api.WorkflowRun
	Request string
}

func (m *Admission) startAdmitted(ctx context.Context, sessionID string, req api.StartWorkflowRunRequest, slashText string, humanStart, ambientStart bool) (*workflowStartResult, error) {
	guard := m.Guard(sessionID)
	guard.Lock()
	guardLocked := true
	defer func() {
		if guardLocked {
			guard.Unlock()
		}
	}()
	if strings.TrimSpace(req.OperationID) == "" {
		req.OperationID = uuid.NewString()
	}
	startDigest, err := runstate.StartDigest(sessionID, req)
	if err != nil {
		return nil, err
	}
	if replayed, found, replayErr := m.Starts.ReplayStart(ctx, req.OperationID, sessionID, startDigest); replayErr != nil || found {
		if replayErr != nil {
			return nil, replayErr
		}
		actionoutcome.MarkReplay(ctx)
		guard.Unlock()
		guardLocked = false
		if replayed != nil && m.Settlement != nil {
			reconciled, recErr := m.Settlement.ReconcileRun(ctx, replayed.ID)
			if recErr != nil {
				return nil, recErr
			}
			if reconciled != nil {
				replayed = reconciled
			}
		}
		return &workflowStartResult{Run: replayed}, nil
	}
	var committed *committedWorkflowStart
	var cancelPreceding func()
	err = m.withinModeAdmission(ctx, sessionID, func(admissionCtx context.Context) error {
		if humanStart && m.CaptureTurnForContinuation != nil {
			cancelPreceding = m.CaptureTurnForContinuation(sessionID)
		}
		var commitErr error
		committed, commitErr = m.commitStart(admissionCtx, sessionID, req, slashText, startDigest, humanStart, ambientStart)
		return commitErr
	})
	if err != nil || committed == nil {
		return &workflowStartResult{}, err
	}
	return m.settleStartedRun(ctx, committed, humanStart, cancelPreceding)
}

func (m *Admission) settleStartedRun(ctx context.Context, committed *committedWorkflowStart, humanStart bool, cancelPreceding func()) (*workflowStartResult, error) {
	for i := range committed.Replaced {
		m.Controls.AfterCanceled(ctx, &committed.Replaced[i], runstate.ExitReasonSupersededByWorkflowStart)
	}
	sess, run, vars, manifest := committed.Session, committed.Run, committed.Vars, committed.Manifest
	m.Feedback.NotifyPending(ctx, run.SessionID, vars)
	if runstate.PhaseEntryStatus(vars) != runstate.PhaseEntryAllowed {
		m.Publication.Publish(ctx, sess, run)
		return &workflowStartResult{Run: run}, nil
	}
	run, err := m.Phases.ActivateInitial(ctx, run, manifest, sess.WorkspacePath, humanStart, cancelPreceding)
	if err != nil {
		return nil, err
	}
	m.Publication.Publish(ctx, sess, run)
	result := &workflowStartResult{Run: run}
	if humanStart {
		if request, ok := runstate.RequestStateFromVars(vars); ok && request.Status == runstate.RequestStatusResolved {
			result.Request = request.Text
		}
	}
	return result, nil
}

func (m *Admission) initializeWorkflowStart(
	ctx context.Context,
	sess *api.Session,
	active *api.WorkflowRun,
	manifest workflowdef.Manifest,
	req api.StartWorkflowRunRequest,
	slashText, presetID, workflowID, version string,
	activationOnly bool,
) (*initializedWorkflowStart, error) {
	params, err := workflowdef.MergeStartParams(manifest, presetID, req)
	if err != nil {
		return nil, err
	}
	run := &api.WorkflowRun{
		ID: runstate.OperationRunID(req.OperationID), SessionID: sess.ID, ProjectID: sess.ProjectID,
		WorkflowID: manifest.ID, WorkflowVersion: manifest.Version, AttachPolicy: string(manifest.Attach.Policy),
		Status: api.WorkflowRunStatusRunning, CurrentPhase: manifest.FirstPhase(),
	}
	if workflowdef.SupportsBlueprints(manifest) {
		if m.Plans == nil {
			return nil, runstate.ErrPlanDraftRequired
		}
		fixedPath := ""
		if manifest.Blueprint != nil {
			fixedPath = strings.TrimSpace(manifest.Blueprint.Path)
		}
		if !activationOnly && strings.TrimSpace(req.BlueprintPath) == "" {
			req.BlueprintPath, err = m.Plans.WaitingPlan(ctx, sess.ProjectID, sess.ID)
			if err != nil {
				return nil, err
			}
		}
		blueprintPath, err := m.Plans.ResolvePlanForStart(ctx, req, sess.ProjectID, fixedPath, manifest.ID, sess.ID, slashText)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(blueprintPath) == "" {
			return nil, runstate.ErrPlanDraftRequired
		}
		run.BlueprintPath = blueprintPath
		workflowStartLog.Info("linked draft blueprint to workflow run",
			"session_id", sess.ID, "workflow_id", run.WorkflowID,
			"blueprint_path", blueprintPath, "blueprint_title", req.BlueprintTitle)
	}
	baselinePosture := m.Controls.BaselinePosture(ctx, m.Controls.RootRun(ctx, active), sess.Posture)
	vars := runstate.InitializeRequestVars(nil, manifest.Request, req.Request, activationOnly)
	if state, ok := runstate.RequestStateFromVars(vars); ok && state.Text != "" {
		storedText := m.Requests.ScreenRequest(ctx, sess.ID, state.Text)
		vars = runstate.SetRequestState(vars, manifest.Request, state.Status, storedText, state.Source, state.Sequence, runstate.RequestPhaseActive(vars))
	}
	if runstate.PhaseEntryAllowedForVars(vars) {
		vars, err = m.Phases.InitializeVars(ctx, sess, run, manifest, vars)
		if err != nil {
			return nil, err
		}
	}
	vars = runstate.ApplyMergedParams(vars, params)
	vars, err = runstate.ApplyAutoApproveEffects(vars, manifest)
	if err != nil {
		return nil, err
	}
	vars = runstate.StampDepthParamSkips(vars, manifest)
	vars = runstate.RecordWorkflowArtifactParams(vars, manifest)
	if manifest.Controls.ContentReview != nil {
		vars = runstate.ApplyPhaseContentReviewVars(vars, workflowdef.PhaseDef{ContentReview: manifest.Controls.ContentReview})
	}
	vars = runstate.SaveBaselinePosture(vars, baselinePosture)
	if m.Resolver.SessionScoped(ctx, sess.WorkspacePath, sess.ID, workflowID, version) {
		vars = runstate.SetHostVar(vars, "workflow_compose_summary_id", workflowdef.ManifestKey(workflowID, version))
	}
	terminalSink := false
	def, err := manifest.CurrentPhase(run)
	if err != nil {
		return nil, err
	}
	if runstate.PhaseEntryAllowedForVars(vars) {
		vars, err = m.Approvals.AutoApproveOnPhase(ctx, run, manifest, def, vars)
		if err != nil {
			return nil, err
		}
		now := time.Now().UTC()
		terminalSink = runstate.CompleteTerminalPhaseEntry(run, def, now)
		if terminalSink {
			run.UpdatedAt = now
		}
	}
	messages, startMessage := runstate.StartBoundaryMessages(run, slashText, req.OperationID)
	if phaseID, feedback, pending := runstate.PendingPromptFromVars(vars); pending {
		var feedbackMessage *api.Message
		vars, feedbackMessage = runstate.BuildFeedbackAnnouncement(run, phaseID, feedback, vars,
			runstate.OperationMessageID(req.OperationID, "feedback:"+phaseID))
		if feedbackMessage != nil {
			messages = append(messages, *feedbackMessage)
		}
	}
	if terminalSink {
		boundary := runstate.NewCommandBoundary(run, run.Revision, "completed", run.CurrentPhase, "")
		run.EndMessageID = boundary.ID
		messages = append(messages, boundary)
	}
	run.StartMessageID = api.SpanScrollAnchor(messages, startMessage)
	snapshot, err := workflowdef.EncodeRunManifest(manifest)
	if err != nil {
		return nil, err
	}
	if !terminalSink && runstate.PhaseEntryAllowedForVars(vars) {
		wakeOwed := true
		if def, ok := manifest.PhaseByID(run.CurrentPhase); ok && def.InvokeWorkflow != nil &&
			(def.InvokeTrigger == "" || def.InvokeTrigger == workflowdef.InvokeTriggerPhaseEnter) {
			wakeOwed = false
		}
		vars = runstate.StampPhaseWake(vars, runstate.PhaseWakeRecord{
			EntryID:  1,
			Kind:     runstate.PhaseWakeEntry,
			Phase:    run.CurrentPhase,
			WakeOwed: wakeOwed,
		})
	}
	mutation := runstate.StartMutation{ManifestYAML: snapshot, ProjectDir: sess.WorkspacePath, Vars: vars, Messages: messages,
		Posture: runstate.MutationPosture(run, vars, workflowdef.StartPosture(manifest, run.CurrentPhase))}
	return &initializedWorkflowStart{Run: run, Vars: vars, Mutation: mutation}, nil
}

func (m *Admission) reviewedReplacementTarget(ctx context.Context, sessionID string, active *api.WorkflowRun, req api.StartWorkflowRunRequest, humanStart bool) (*api.WorkflowRun, error) {
	if active == nil {
		if strings.TrimSpace(req.ReplaceRunID) != "" || req.ExpectedRevision > 0 {
			return nil, fmt.Errorf("%w: session %s has no active workflow", runstate.ErrRevisionConflict, sessionID)
		}
		return nil, nil
	}
	if !humanStart {
		return active, nil
	}
	runID := strings.TrimSpace(req.ReplaceRunID)
	if replacesAny, _ := ctx.Value(automaticHumanReplacementKey{}).(bool); replacesAny && runID == "" && req.ExpectedRevision == 0 {
		// The person named no run, so none was reviewed at a revision.
		return active, nil
	}
	if runID == "" || req.ExpectedRevision < 1 {
		if runstate.IsAmbientRun(m.Controls.RootRun(ctx, active)) {
			return active, nil
		}
		return nil, runstate.ErrWorkflowReplacementTargetRequired
	}
	target, err := m.Runs.Get(ctx, runID)
	if err != nil || target == nil || target.SessionID != sessionID || target.Status.IsTerminal() {
		return nil, fmt.Errorf("%w: reviewed replacement run %s is not active", runstate.ErrRevisionConflict, runID)
	}
	if target.Revision != req.ExpectedRevision {
		return nil, fmt.Errorf("%w: run %s expected revision %d, actual %d", runstate.ErrRevisionConflict, target.ID, req.ExpectedRevision, target.Revision)
	}
	return target, nil
}

func (m *Admission) validateActiveRunForStart(active *api.WorkflowRun, activeAmbient bool, incoming workflowdef.Manifest, humanStart bool) error {
	if active == nil {
		return nil
	}
	if activeAmbient {
		if incoming.Attach.Policy == workflowdef.AttachPolicySessionCreate {
			return runstate.ErrActiveRunExists
		}
		return nil
	}
	if humanStart {
		return nil
	}
	return runstate.ErrActiveRunExists
}
