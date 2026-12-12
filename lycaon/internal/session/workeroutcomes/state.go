package workeroutcomes

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/scaffoldvars"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/pkg/api"
)

type CycleLedger interface {
	ListBySession(context.Context, string, string, ...api.WorkerStatus) ([]api.WorkerTask, error)
	ListPendingOutcomes(context.Context) ([]api.WorkerTask, error)
	Get(string) (*api.WorkerTask, bool)
}

type WorkflowVars interface {
	ScaffoldVarsForSession(context.Context, string) (map[string]any, error)
}
type ProgressReader interface {
	Snapshot(context.Context, string) (progress.Snapshot, error)
}
type ProgressReconciliationReader interface {
	Reconciliation(string) *progress.Reconciliation
}

type VerificationFacts interface {
	WorkflowGateState(context.Context, *api.Session, []api.Message) (bool, bool, bool, bool)
	SourceVerifyCommand(context.Context, string) string
}
type WorkspacePath interface {
	SettingsPath(context.Context, *api.Session) string
}

type StateSessions interface {
	Get(context.Context, string) (*api.Session, error)
}
type StateTranscript interface {
	GetMessages(context.Context, string) ([]api.Message, error)
}

type State struct {
	workers         CycleLedger
	sessionStore    StateSessions
	transcriptStore StateTranscript
	workflows       WorkflowVars
	progress        ProgressReader
	reconciliation  ProgressReconciliationReader
	verification    VerificationFacts
	workspace       WorkspacePath
	overlayChanges  func(context.Context, *api.WorkerTask, []projectroot.RootRef) []string
	delivered       DeliveredWorkers
	deliveredIDs    DeliveredWorkerIDs
	affordances     WorkerAffordances
}

// DeliveredWorkers counts a coordinator session's workers whose result awaits
// the coordinator.
type DeliveredWorkers func(ctx context.Context, sessionID string) (int, error)

// DeliveredWorkerIDs lists the result job IDs of a coordinator session's
// delivered workers whose result awaits the coordinator.
type DeliveredWorkerIDs func(ctx context.Context, sessionID string) ([]string, error)

// AffordanceScope carries active intent and progress facts into worker
// affordance derivation.
type AffordanceScope struct {
	ActiveIntentSince  time.Time
	ActiveIntentJobIDs map[string]bool
	HasPlan            bool
	HasPendingPlan     bool
	ResumedAssignment  bool
}

// AffordanceSnapshot is the per-turn worker-control tool set and observed
// worker roster returned for a coordinator session.
type AffordanceSnapshot struct {
	Tools             []string
	ObservedKnown     bool
	ObservationFailed bool
	ObservedRounds    map[string]int64
}

// WorkerAffordances derives transient worker-control affordances and observed
// round ordinals for a coordinator session from its current scoped workers.
type WorkerAffordances func(ctx context.Context, sessionID string, scope AffordanceScope) (AffordanceSnapshot, error)

// SetDeliveredWorkers sets how delivered workers are counted.
func (m *State) SetDeliveredWorkers(count DeliveredWorkers) { m.delivered = count }

// SetDeliveredWorkerIDs sets how delivered worker result job IDs are listed.
func (m *State) SetDeliveredWorkerIDs(list DeliveredWorkerIDs) { m.deliveredIDs = list }

// SetWorkerAffordances sets how transient worker-control tools are derived.
func (m *State) SetWorkerAffordances(fn WorkerAffordances) { m.affordances = fn }

// AffordancesForSession returns the transient worker-control affordances and
// observed round ordinals justified by sess's current workers and active intent.
func (m *State) AffordancesForSession(ctx context.Context, sess *api.Session, history []api.Message) AffordanceSnapshot {
	if m == nil || m.affordances == nil || sess == nil || sess.IsWorkerChild() {
		return AffordanceSnapshot{}
	}
	scope := m.buildAffordanceScope(ctx, sess, history)
	aff, err := m.affordances(ctx, sess.ID, scope)
	if err != nil {
		workerCycleLog.Warn("worker affordances unreadable", "session_id", sess.ID, "error", err)
		return AffordanceSnapshot{ObservationFailed: true}
	}
	aff.ObservedKnown = true
	return aff
}

func (m *State) buildAffordanceScope(ctx context.Context, sess *api.Session, history []api.Message) AffordanceScope {
	var scope AffordanceScope
	if m.progress != nil {
		rootID := sessiontree.RootID(ctx, m.sessionStore, sess.ID)
		if strings.TrimSpace(rootID) == "" {
			rootID = sess.ID
		}
		if snap, err := m.progress.Snapshot(ctx, rootID); err == nil && len(snap.Rows) > 0 {
			scope.HasPlan = true
			scope.HasPendingPlan = progress.Summarize(snap.Rows).Pending > 0
		}
	}
	if len(history) == 0 && m.transcriptStore != nil {
		if loaded, err := m.transcriptStore.GetMessages(ctx, sess.ID); err == nil {
			history = loaded
		}
	}
	if len(history) == 0 {
		return scope
	}
	since := api.UserIntentBoundary(history)
	if msg, ok := api.LastUserIntentMessage(history); ok {
		scope.ActiveIntentSince = msg.CreatedAt
	} else {
		// No visible user intent in the history window (e.g., compacted history
		// or host-owned continuation): only treat as a resumed assignment when
		// explicit continuation evidence exists alongside open work.
		hasCompaction := false
		hasHostContinuation := false
		for _, msg := range history {
			if msg.CompactionCheckpoint || msg.CompactedChunk != nil {
				hasCompaction = true
			}
			if msg.Origin == api.MessageOriginHost || msg.WorkerSummary != nil {
				hasHostContinuation = true
			}
		}
		if (hasCompaction && scope.HasPendingPlan) || (hasCompaction && hasHostContinuation) || (hasHostContinuation && scope.HasPendingPlan) {
			scope.ResumedAssignment = true
		}
	}
	// Collect jobs dispatched or reported BEFORE the active user intent so
	// late-arriving summaries from superseded intents cannot revive controls.
	priorIntentJobs := make(map[string]bool)
	for i := 0; i < since; i++ {
		msg := history[i]
		if msg.ToolResult != nil && msg.ToolResult.Dispatch != nil {
			if id := strings.TrimSpace(msg.ToolResult.Dispatch.WorkerID); id != "" {
				priorIntentJobs[id] = true
			}
		}
		if msg.WorkerSummary != nil {
			if id := strings.TrimSpace(msg.WorkerSummary.WorkerID); id != "" {
				priorIntentJobs[id] = true
			}
		}
	}
	addActiveJob := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if scope.ActiveIntentJobIDs == nil {
			scope.ActiveIntentJobIDs = make(map[string]bool)
		}
		scope.ActiveIntentJobIDs[id] = true
	}
	for i := since; i < len(history); i++ {
		msg := history[i]
		if msg.ToolResult != nil && msg.ToolResult.Dispatch != nil {
			addActiveJob(msg.ToolResult.Dispatch.WorkerID)
		}
		if msg.WorkerSummary != nil {
			id := strings.TrimSpace(msg.WorkerSummary.WorkerID)
			if id == "" || priorIntentJobs[id] {
				continue
			}
			if !scope.ActiveIntentSince.IsZero() && m.workers != nil {
				if task, ok := m.workers.Get(id); ok && !task.CreatedAt.IsZero() && task.CreatedAt.Before(scope.ActiveIntentSince) {
					continue
				}
			}
			addActiveJob(id)
		}
	}
	return scope
}

type StatePorts struct {
	Workers         CycleLedger
	SessionStore    StateSessions
	TranscriptStore StateTranscript
	Workflows       WorkflowVars
	Progress        ProgressReader
	Verification    VerificationFacts
	Workspace       WorkspacePath
	OverlayChanges  func(context.Context, *api.WorkerTask, []projectroot.RootRef) []string
}

func NewState(ports StatePorts) *State {
	return &State{workers: ports.Workers, sessionStore: ports.SessionStore, transcriptStore: ports.TranscriptStore, workflows: ports.Workflows, progress: ports.Progress, verification: ports.Verification, workspace: ports.Workspace, overlayChanges: ports.OverlayChanges}
}
func (m *State) SetWorkers(workers CycleLedger)      { m.workers = workers }
func (m *State) SetWorkflows(workflows WorkflowVars) { m.workflows = workflows }
func (m *State) SetProgress(progress ProgressReader) { m.progress = progress }
func (m *State) SetProgressReconciliation(reader ProgressReconciliationReader) {
	m.reconciliation = reader
}

var workerCycleLog = observability.LazyComponent("worker_cycle")

// ParentSessionInFlightWorkers returns pending and running jobs for a coordinator parent.
func ParentSessionInFlightWorkers(
	ctx context.Context,
	list CycleLedger,
	projectID, parentSessionID string,
) ([]api.WorkerTask, error) {
	if list == nil {
		return nil, nil
	}
	parentSessionID = strings.TrimSpace(parentSessionID)
	projectID = strings.TrimSpace(projectID)
	if parentSessionID == "" || projectID == "" {
		return nil, nil
	}
	return list.ListBySession(
		ctx,
		projectID,
		parentSessionID,
		api.WorkerStatusPending,
		api.WorkerStatusRunning,
	)
}

// ParentSessionPendingOverlayPromote returns completed write workers whose
// isolated overlays still await a merge decision.
func ParentSessionPendingOverlayPromote(
	ctx context.Context,
	list CycleLedger,
	projectID, parentSessionID string,
) ([]api.WorkerTask, error) {
	if list == nil {
		return nil, nil
	}
	parentSessionID = strings.TrimSpace(parentSessionID)
	projectID = strings.TrimSpace(projectID)
	if parentSessionID == "" || projectID == "" {
		return nil, nil
	}
	tasks, err := list.ListBySession(ctx, projectID, parentSessionID, api.WorkerStatusComplete)
	if err != nil {
		return nil, err
	}
	var pending []api.WorkerTask
	for _, task := range tasks {
		if !task.EffectiveScope().IsWrite() || strings.TrimSpace(task.WorkspaceRoot) == "" {
			continue
		}
		if task.MergeStatus != api.WorkerMergeStatusPending {
			continue
		}
		pending = append(pending, task)
	}
	return pending, nil
}

// ParentSessionWorkerCycleIdle includes pending terminal delivery.
func ParentSessionWorkerCycleIdle(
	ctx context.Context,
	list CycleLedger,
	projectID, parentSessionID, excludingJobID string,
) (bool, error) {
	if list == nil {
		return true, nil
	}
	active, err := ParentSessionInFlightWorkers(ctx, list, projectID, parentSessionID)
	if err != nil {
		return false, err
	}
	pending, err := list.ListPendingOutcomes(ctx)
	if err != nil {
		return false, err
	}
	for _, task := range pending {
		if task.ProjectID == projectID && task.ParentSessionID == parentSessionID {
			active = append(active, task)
		}
	}
	exclude := strings.TrimSpace(excludingJobID)
	for _, task := range active {
		if exclude != "" && task.ID == exclude {
			continue
		}
		return false, nil
	}
	return true, nil
}

// ShouldNudge decides whether a terminal job wakes coordination.
func (m *State) ShouldNudge(
	ctx context.Context,
	parentID, projectID, completingJobID string,
) bool {
	if m == nil {
		return false
	}
	completingJobID = strings.TrimSpace(completingJobID)
	if completingJobID != "" && m.workers != nil {
		if task, ok := m.workers.Get(completingJobID); ok && task.EffectiveScope().IsWrite() {
			idle, err := ParentSessionWorkerCycleIdle(ctx, m.workers, projectID, parentID, completingJobID)
			return err == nil && idle
		}
		return true
	}
	if m.workers == nil {
		return true
	}
	idle, err := ParentSessionWorkerCycleIdle(ctx, m.workers, projectID, parentID, "")
	return err == nil && idle
}

// ParentSessionMergedWriteChangedPaths returns deduplicated changed paths from merged write workers.
func ParentSessionMergedWriteChangedPaths(
	ctx context.Context,
	list CycleLedger,
	projectID, parentSessionID string,
) []string {
	if list == nil {
		return nil
	}
	parentSessionID = strings.TrimSpace(parentSessionID)
	projectID = strings.TrimSpace(projectID)
	if parentSessionID == "" || projectID == "" {
		return nil
	}
	tasks, err := list.ListBySession(ctx, projectID, parentSessionID, api.WorkerStatusComplete)
	if err != nil {
		return nil
	}
	seen := map[string]struct{}{}
	var out []string
	for _, task := range tasks {
		if task.MergeStatus != api.WorkerMergeStatusMerged {
			continue
		}
		if !task.EffectiveScope().IsWrite() {
			continue
		}
		var paths []string
		if task.Result != nil && task.Result.ChangeReport != nil {
			paths = task.Result.ChangeReport.ChangedPaths
		}
		for _, p := range paths {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			if _, ok := seen[p]; ok {
				continue
			}
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// CountsForSession returns lightweight worker and result counts/IDs for live
// refusal facts without enumerating overlay changed paths or progress snapshots.
func (m *State) CountsForSession(ctx context.Context, sess *api.Session) surface.ImplementSessionState {
	if m == nil || sess == nil {
		return surface.ImplementSessionState{}
	}
	state := surface.ImplementSessionState{}
	if m.workers != nil {
		if active, err := ParentSessionInFlightWorkers(ctx, m.workers, sess.ProjectID, sess.ID); err == nil {
			state.WorkersInFlight = len(active)
		}
		if pending, err := ParentSessionPendingOverlayPromote(ctx, m.workers, sess.ProjectID, sess.ID); err == nil {
			ids := make([]string, 0, len(pending))
			for i := range pending {
				if id := strings.TrimSpace(pending[i].ID); id != "" {
					ids = append(ids, id)
				}
			}
			state.PendingOverlayIDs = ids
		}
	}
	if m.deliveredIDs != nil {
		if ids, err := m.deliveredIDs(ctx, sess.ID); err == nil {
			state.DeliveredJobIDs = ids
			state.WorkersDelivered = len(ids)
		}
	} else if m.delivered != nil {
		if n, err := m.delivered(ctx, sess.ID); err == nil {
			state.WorkersDelivered = n
		}
	}
	if m.workflows != nil {
		if vars, err := m.workflows.ScaffoldVarsForSession(ctx, sess.ID); err == nil {
			b := batch.Read(vars)
			state.BatchPhase = b.Phase
			state.BatchSeq = b.Seq
		}
	}
	return state
}

// ForSession returns coordinator turn axes from the worker job ledger.
func (m *State) ForSession(ctx context.Context, sess *api.Session) surface.ImplementSessionState {
	if m == nil || sess == nil {
		return surface.ImplementSessionState{}
	}
	state := surface.ImplementSessionState{}
	if m.workers != nil {
		if active, err := ParentSessionInFlightWorkers(ctx, m.workers, sess.ProjectID, sess.ID); err == nil {
			state.WorkersInFlight = len(active)
		}
		pending, err := ParentSessionPendingOverlayPromote(ctx, m.workers, sess.ProjectID, sess.ID)
		if err != nil {
			workerCycleLog.Warn("pending overlay list failed",
				"session_id", sess.ID, "project_id", sess.ProjectID, "err", err)
		} else {
			ids := make([]string, 0, len(pending))
			var paths []string
			for i := range pending {
				id := strings.TrimSpace(pending[i].ID)
				if id == "" {
					continue
				}
				ids = append(ids, id)
				if m.overlayChanges != nil {
					paths = append(paths, m.overlayChanges(ctx, &pending[i], nil)...)
				}
			}
			state.PendingOverlayIDs = ids
			state.PendingOverlayPaths = paths
		}
	}
	if m.deliveredIDs != nil {
		if ids, err := m.deliveredIDs(ctx, sess.ID); err != nil {
			workerCycleLog.Warn("delivered worker ids failed", "session_id", sess.ID, "err", err)
		} else {
			state.DeliveredJobIDs = ids
			state.WorkersDelivered = len(ids)
		}
	} else if m.delivered != nil {
		if n, err := m.delivered(ctx, sess.ID); err != nil {
			workerCycleLog.Warn("delivered worker count failed", "session_id", sess.ID, "err", err)
		} else {
			state.WorkersDelivered = n
		}
	}
	if m.workflows != nil {
		if vars, err := m.workflows.ScaffoldVarsForSession(ctx, sess.ID); err == nil {
			b := batch.Read(vars)
			state.BatchPhase = b.Phase
			state.BatchSeq = b.Seq
			state.PendingUserInput = scaffoldvars.HasPendingUserInput(vars)
		}
	}
	var progressSnapshot progress.Snapshot
	if m.progress != nil {
		rootID := sessiontree.RootID(ctx, m.sessionStore, sess.ID)
		if snapshot, err := m.progress.Snapshot(ctx, rootID); err == nil {
			if m.reconciliation != nil {
				snapshot.Reconciliation = m.reconciliation.Reconciliation(rootID)
			}
			progressSnapshot = snapshot
			encoded, _ := json.Marshal(progress.ForRequest(rootID, snapshot)) //nolint:errchkjson // Progress snapshots hold plain text, numbers and times.
			state.ProgressSnapshot = string(encoded)
		}
	}
	state.ProgressOpenCount = progressSnapshot.OpenStepCount()
	state.ProgressMissing = progressSnapshot.Missing()
	if m.sessionStore != nil && m.transcriptStore != nil {
		msgs, err := m.transcriptStore.GetMessages(ctx, sess.ID)
		if err == nil {
			verifyRequired, verifyPassed, verifyRepair, verifyUnverified := false, false, false, false
			if m.verification != nil {
				verifyRequired, verifyPassed, verifyRepair, verifyUnverified = m.verification.WorkflowGateState(ctx, sess, msgs)
			}
			state.WrapupGatesLoaded = true
			state.VerifyUnverified = verifyUnverified
			if m.verification != nil && m.workspace != nil {
				state.VerifyCommand = strings.TrimSpace(m.verification.SourceVerifyCommand(ctx, m.workspace.SettingsPath(ctx, sess)))
			}
			state.BatchReadyForSynthesis = BatchReadyForSynthesis(state, msgs, progressSnapshot, verifyRequired, verifyPassed || verifyUnverified)
			state.OpenRepairSinceUserIntent = OpenRepairSinceUserIntent(msgs, verifyRepair)
			since := api.UserIntentBoundary(msgs)
			state.ProgressGatedToolAttemptedSinceIntent = progress.ProgressGatedToolAttemptedSinceBoundary(msgs, since)
		}
	}
	return state
}
