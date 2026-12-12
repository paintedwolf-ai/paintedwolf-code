package workeroutcomes

import (
	"context"
	"encoding/json"
	"sort"
	"strings"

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
	workerFacts     WorkerFactsPort
	workerEnabled   bool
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
}

// DeliveredWorkers counts a coordinator session's workers whose result awaits
// the coordinator.
type DeliveredWorkers func(ctx context.Context, sessionID string) (int, error)

// DeliveredWorkerIDs lists the result job IDs of a coordinator session's
// delivered workers whose result awaits the coordinator.
type DeliveredWorkerIDs func(ctx context.Context, sessionID string) ([]string, error)

// SetDeliveredWorkers sets how delivered workers are counted.
func (m *State) SetDeliveredWorkers(count DeliveredWorkers) { m.delivered = count }

// SetDeliveredWorkerIDs sets how delivered worker result job IDs are listed.
func (m *State) SetDeliveredWorkerIDs(list DeliveredWorkerIDs) { m.deliveredIDs = list }

type StatePorts struct {
	Workers         CycleLedger
	WorkerFacts     WorkerFactsPort
	WorkerEnabled   bool
	SessionStore    StateSessions
	TranscriptStore StateTranscript
	Workflows       WorkflowVars
	Progress        ProgressReader
	Verification    VerificationFacts
	Workspace       WorkspacePath
	OverlayChanges  func(context.Context, *api.WorkerTask, []projectroot.RootRef) []string
}

func NewState(ports StatePorts) *State {
	enabled := ports.WorkerEnabled || ports.Workers != nil || ports.WorkerFacts.Records != nil
	return &State{workers: ports.Workers, workerFacts: ports.WorkerFacts, workerEnabled: enabled, sessionStore: ports.SessionStore, transcriptStore: ports.TranscriptStore, workflows: ports.Workflows, progress: ports.Progress, verification: ports.Verification, workspace: ports.Workspace, overlayChanges: ports.OverlayChanges}
}
func (m *State) SetWorkers(workers CycleLedger) {
	m.workers = workers
	if workers != nil {
		m.workerEnabled = true
	}
}
func (m *State) SetWorkerFacts(facts WorkerFactsPort) {
	m.workerFacts = facts
	if facts.Records != nil {
		m.workerEnabled = true
	}
}
func (m *State) SetWorkerEnabled(enabled bool)        { m.workerEnabled = enabled }
func (m *State) SetWorkflows(workflows WorkflowVars)  { m.workflows = workflows }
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

// ParentSessionWorkerCycleIdle reports whether whole-set waits are satisfied,
// including parked work, asking decisions, and pending terminal deliveries,
// with narrow exclusion only for an exact publishing terminal job.
func ParentSessionWorkerCycleIdle(
	ctx context.Context,
	list CycleLedger,
	projectID, parentSessionID, excludingJobID string,
) (bool, error) {
	if list == nil {
		return true, nil
	}
	reading, err := ReadParent(ctx, ReadParentRequest{
		ProjectID:            projectID,
		CoordinatorSessionID: parentSessionID,
		Ledger:               list,
	})
	if err != nil {
		return false, err
	}
	ws := reading.WholeSetWait(excludingJobID)
	if !ws.Known {
		return false, ws.Unknown
	}
	return ws.Satisfied, nil
}

// ReadParent derives the shared parent-scoped worker reading for sess.
// Worker-enabled coordinator sessions require live worker dependencies and
// return a typed ReadUnknownError if dependencies are missing; non-worker or
// child sessions return an empty known reading.
func (m *State) ReadParent(ctx context.Context, sess *api.Session) (ParentReading, error) {
	if m == nil || sess == nil {
		return ParentReading{Known: true}, nil
	}
	return ReadParent(ctx, ReadParentRequest{
		ProjectID:            sess.ProjectID,
		CoordinatorSessionID: sess.ID,
		WorkerEnabled:        m.workerEnabled && !sess.IsWorkerChild(),
		Ledger:               m.workers,
		Facts:                m.workerFacts,
	})
}

// WorkerCycleIdle evaluates whole-set wait idle state for sess using the shared
// parent reading (including worker records, decisions, approvals, parked work,
// prerequisites, and pending deliveries).
func (m *State) WorkerCycleIdle(ctx context.Context, sess *api.Session, excludingJobID string) (bool, error) {
	if m == nil || sess == nil {
		return true, nil
	}
	reading, err := m.ReadParent(ctx, sess)
	if err != nil {
		return false, err
	}
	ws := reading.WholeSetWait(excludingJobID)
	if !ws.Known {
		return false, ws.Unknown
	}
	return ws.Satisfied, nil
}

// WorkerCycleIdleByID evaluates whole-set wait idle state by project and parent
// session ID using the same shared parent reading as WorkerCycleIdle,
// CountsForSession, and ForSession.
func (m *State) WorkerCycleIdleByID(ctx context.Context, projectID, parentSessionID, excludingJobID string) (bool, error) {
	if m == nil {
		return true, nil
	}
	reading, err := ReadParent(ctx, ReadParentRequest{
		ProjectID:            projectID,
		CoordinatorSessionID: parentSessionID,
		WorkerEnabled:        m.workerEnabled,
		Ledger:               m.workers,
		Facts:                m.workerFacts,
	})
	if err != nil {
		return false, err
	}
	ws := reading.WholeSetWait(excludingJobID)
	if !ws.Known {
		return false, ws.Unknown
	}
	return ws.Satisfied, nil
}

func (m *State) applyWorkerReading(ctx context.Context, sess *api.Session, state *surface.ImplementSessionState, includeOverlayPaths bool) {
	if m.workerEnabled || m.workers != nil || m.workerFacts.Records != nil {
		reading, err := m.ReadParent(ctx, sess)
		if err != nil || !reading.Known {
			state.WorkerReadUnknown = true
			workerCycleLog.Warn("parent worker reading failed",
				"session_id", sess.ID, "project_id", sess.ProjectID, "err", err)
			return
		}
		state.WorkerGeneration = reading.Generation
		work := reading.Work()
		state.WorkersInFlight = work.OutstandingCount
		if len(reading.PendingOverlayJobs) > 0 {
			state.PendingOverlayIDs = append([]string(nil), reading.PendingOverlayJobs...)
			if includeOverlayPaths && m.overlayChanges != nil && m.workers != nil {
				var paths []string
				for _, id := range reading.PendingOverlayJobs {
					if task, ok := m.workers.Get(id); ok && task != nil {
						paths = append(paths, m.overlayChanges(ctx, task, nil)...)
					}
				}
				state.PendingOverlayPaths = paths
			}
		}
		if m.workerFacts.Records != nil {
			ids := reading.DeliveredJobIDs()
			state.DeliveredJobIDs = ids
			state.WorkersDelivered = len(ids)
			return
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
			reading, err := ReadParent(ctx, ReadParentRequest{
				ProjectID:            projectID,
				CoordinatorSessionID: parentID,
				Ledger:               m.workers,
				Facts:                m.workerFacts,
			})
			return err == nil && reading.WholeSetWait(completingJobID).Satisfied
		}
		return true
	}
	if m.workers == nil && m.workerFacts.Records == nil {
		return true
	}
	reading, err := ReadParent(ctx, ReadParentRequest{
		ProjectID:            projectID,
		CoordinatorSessionID: parentID,
		Ledger:               m.workers,
		Facts:                m.workerFacts,
	})
	return err == nil && reading.WholeSetWait("").Satisfied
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
	m.applyWorkerReading(ctx, sess, &state, false)
	if m.workflows != nil {
		if vars, err := m.workflows.ScaffoldVarsForSession(ctx, sess.ID); err == nil {
			b := batch.Read(vars)
			state.BatchPhase = b.Phase
			state.BatchSeq = b.Seq
		}
	}
	return state
}

// ForSession returns coordinator turn axes from the shared parent worker reading.
func (m *State) ForSession(ctx context.Context, sess *api.Session) surface.ImplementSessionState {
	if m == nil || sess == nil {
		return surface.ImplementSessionState{}
	}
	state := surface.ImplementSessionState{}
	m.applyWorkerReading(ctx, sess, &state, true)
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
