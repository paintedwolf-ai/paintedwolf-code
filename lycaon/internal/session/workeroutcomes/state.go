package workeroutcomes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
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
	ReadTask(context.Context, string) (*api.WorkerTask, bool, error)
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
	boundedLedger   BoundedParentLedger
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
	affordances     WorkerAffordances
	workerRounds    WorkerRoundsReader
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
	ActiveIntentJobIDs []string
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
	// If the projected history window is empty or lost the user-intent boundary
	// (e.g. after compaction), recover the canonical transcript from the store
	// rather than blindly adopting every settled worker.
	if m.transcriptStore != nil {
		if _, hasIntent := api.LastUserIntentMessage(history); len(history) == 0 || !hasIntent {
			if canonical, err := m.transcriptStore.GetMessages(ctx, sess.ID); err == nil && len(canonical) > 0 {
				history = canonical
			}
		}
	}
	if len(history) == 0 {
		return scope
	}
	since := api.UserIntentBoundary(history)
	if msg, ok := api.LastUserIntentMessage(history); ok {
		scope.ActiveIntentSince = msg.CreatedAt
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
		if id == "" || slices.Contains(scope.ActiveIntentJobIDs, id) {
			return
		}
		scope.ActiveIntentJobIDs = append(scope.ActiveIntentJobIDs, id)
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

// SetWorkerRounds sets the worker-records reader for per-worker coordinator need,
// open changes, and completion state.
func (m *State) SetWorkerRounds(read WorkerRoundsReader) { m.workerRounds = read }

// WorkerRounds loads the session's worker round facts from the worker records
// store when wired.
func (m *State) WorkerRounds(ctx context.Context, sessionID string) ([]WorkerRoundFact, bool, error) {
	if m == nil || m.workerRounds == nil {
		return nil, false, nil
	}
	rounds, err := m.workerRounds(ctx, strings.TrimSpace(sessionID))
	return rounds, true, err
}

type StatePorts struct {
	Workers         CycleLedger
	BoundedLedger   BoundedParentLedger
	WorkerFacts     WorkerFactsPort
	WorkerEnabled   bool
	SessionStore    StateSessions
	TranscriptStore StateTranscript
	Workflows       WorkflowVars
	Progress        ProgressReader
	Verification    VerificationFacts
	Workspace       WorkspacePath
	OverlayChanges  func(context.Context, *api.WorkerTask, []projectroot.RootRef) []string
	WorkerRounds    WorkerRoundsReader
}

func NewState(ports StatePorts) *State {
	enabled := ports.WorkerEnabled || ports.Workers != nil || ports.WorkerFacts.Records != nil
	return &State{workers: ports.Workers, boundedLedger: ports.BoundedLedger, workerFacts: ports.WorkerFacts, workerEnabled: enabled, sessionStore: ports.SessionStore, transcriptStore: ports.TranscriptStore, workflows: ports.Workflows, progress: ports.Progress, verification: ports.Verification, workspace: ports.Workspace, overlayChanges: ports.OverlayChanges}
}
func (m *State) SetWorkers(workers CycleLedger) {
	m.workers = workers
	if workers != nil {
		m.workerEnabled = true
	}
}
func (m *State) SetBoundedLedger(bounded BoundedParentLedger) { m.boundedLedger = bounded }
func (m *State) SetWorkerFacts(facts WorkerFactsPort) {
	m.workerFacts = facts
	if facts.Records != nil {
		m.workerEnabled = true
	}
}
func (m *State) SetWorkerEnabled(enabled bool)       { m.workerEnabled = enabled }
func (m *State) SetWorkflows(workflows WorkflowVars) { m.workflows = workflows }
func (m *State) SetProgress(progress ProgressReader) { m.progress = progress }
func (m *State) SetProgressReconciliation(reader ProgressReconciliationReader) {
	m.reconciliation = reader
}

var workerCycleLog = observability.LazyComponent("worker_cycle")

// ParentSessionRuntimeOccupied reports whether active worker execution or
// pending outcome delivery occupies the parent's runtime. Delivered asking
// decisions and prerequisite holds are task obligations rather than runtime
// occupancy.
func ParentSessionRuntimeOccupied(
	ctx context.Context,
	list CycleLedger,
	projectID, parentSessionID string,
) (bool, error) {
	if list == nil {
		return false, nil
	}
	reading, err := ReadParent(ctx, ReadParentRequest{
		ProjectID:            projectID,
		CoordinatorSessionID: parentSessionID,
		Ledger:               list,
	})
	if err != nil {
		return true, err
	}
	if !reading.Known {
		return true, reading.Unknown
	}
	return reading.RuntimeOccupied(), nil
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

// SessionReading bundles coordinator turn axes with the exact ParentReading
// and progress snapshot observed while constructing them, keeping worker
// generation and progress version coherent across a single read.
type SessionReading struct {
	State       surface.ImplementSessionState
	Parent      ParentReading
	ParentErr   error
	Progress    progress.Snapshot
	ProgressErr error
}

// ReadParent derives the shared parent-scoped worker reading for sess.
// Worker-enabled coordinator sessions require live worker dependencies and
// return a typed ReadUnknownError if dependencies are missing; a nil *State
// fails closed for coordinator sessions rather than returning Known=true.
// Explicitly worker-disabled states or worker child sessions return an empty
// known reading.
func (m *State) ReadParent(ctx context.Context, sess *api.Session) (ParentReading, error) {
	if sess == nil || sess.IsWorkerChild() {
		return ParentReading{Known: true}, nil
	}
	if m == nil {
		uerr := &ReadUnknownError{
			Kind:      ReadUnknownMissingDependencies,
			ProjectID: sess.ProjectID,
			SessionID: sess.ID,
			Detail:    "workeroutcomes state reader is nil",
		}
		return ParentReading{
			ProjectID:            sess.ProjectID,
			CoordinatorSessionID: sess.ID,
			Known:                false,
			Unknown:              uerr,
		}, uerr
	}
	return ReadParent(ctx, ReadParentRequest{
		ProjectID:            sess.ProjectID,
		CoordinatorSessionID: sess.ID,
		WorkerEnabled:        m.workerEnabled,
		Ledger:               m.workers,
		BoundedLedger:        m.boundedLedger,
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
		BoundedLedger:        m.boundedLedger,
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

func (m *State) readWorkerSessionState(ctx context.Context, sess *api.Session, includeOverlayPaths bool) SessionReading {
	state := surface.ImplementSessionState{}
	reading := ParentReading{Known: true}
	var readErr error
	if m.workerEnabled || m.workers != nil || m.workerFacts.Records != nil {
		reading, readErr = m.ReadParent(ctx, sess)
		if readErr != nil || !reading.Known {
			state.WorkerReadUnknown = true
			kind := ReadUnknownNone
			if uerr, ok := IsReadUnknown(readErr); ok {
				kind = uerr.Kind
			} else if reading.Unknown != nil {
				kind = reading.Unknown.Kind
			}
			workerCycleLog.Warn("parent worker reading failed",
				"session_id", sess.ID, "project_id", sess.ProjectID, "unknown_kind", kind, "err", readErr)
			return SessionReading{State: state, Parent: reading, ParentErr: readErr}
		}
		state.WorkerGeneration = reading.Generation
		work := reading.Work()
		state.WorkersInFlight = work.OutstandingCount
		state.WorkersAsking = work.AskingCount
		state.HasWakeablePendingOverlay = len(reading.WakeableOverlayJobs()) > 0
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
			return SessionReading{State: state, Parent: reading}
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
	return SessionReading{State: state, Parent: reading, ParentErr: readErr}
}

// TxWorkerCycleIsIdle evaluates the authoritative worker-cycle idle fact inside
// tx, matching ParentSessionWorkerCycleIdle: a coordinator session is idle when
// every worker job has ended and its outcome was delivered.
func TxWorkerCycleIsIdle(ctx context.Context, tx *sql.Tx, sessionID string) (bool, error) {
	if tx == nil {
		return false, errors.New("workeroutcomes: read transaction required")
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return true, nil
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT j.status, EXISTS (SELECT 1 FROM worker_outcome_deliveries d WHERE d.worker_job_id = j.id)
		FROM worker_jobs j
		WHERE j.parent_session_id = ?`,
		sessionID,
	)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	idle := true
	for rows.Next() {
		var status string
		var delivered bool
		if err := rows.Scan(&status, &delivered); err != nil {
			return false, err
		}
		if !api.WorkerStatus(status).IsTerminal() || !delivered {
			idle = false
		}
	}
	return idle, rows.Err()
}

// ShouldNudge decides whether a terminal job wakes coordination.
// A result wakes the coordinator when the worker needs the coordinator or the
// assignment is complete, for read and write workers alike, regardless of what
// other workers are doing.
func (m *State) ShouldNudge(
	ctx context.Context,
	parentID, projectID, completingJobID string,
) bool {
	if m == nil {
		return false
	}
	completingJobID = strings.TrimSpace(completingJobID)
	if completingJobID != "" && m.workers != nil {
		if task, ok := m.workers.Get(completingJobID); ok && task != nil {
			return TaskResultStanding(task).StartsCoordinatorTurn()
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
		BoundedLedger:        m.boundedLedger,
		Facts:                m.workerFacts,
	})
	return err == nil && reading.WholeSetWait("").Satisfied
}

// HasWakeablePendingOverlay reports whether any worker with no round running or
// queued has open changes waiting to land, including changes from an earlier
// part once the worker has stopped or finished.
func (m *State) HasWakeablePendingOverlay(ctx context.Context, sess *api.Session) (bool, error) {
	if m == nil || sess == nil {
		return false, nil
	}
	reading, err := m.ReadParent(ctx, sess)
	return err == nil && len(reading.WakeableOverlayJobs()) > 0, err
}

// ParentSessionMergedWriteChangedPaths returns deduplicated changed paths from merged write workers.
func ParentSessionMergedWriteChangedPaths(
	ctx context.Context,
	list CycleLedger,
	projectID, parentSessionID string,
) ([]string, error) {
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
	return out, nil
}

// CountsForSession returns lightweight worker and result counts/IDs for live
// refusal facts without enumerating overlay changed paths or progress snapshots.
func (m *State) CountsForSession(ctx context.Context, sess *api.Session) surface.ImplementSessionState {
	if m == nil || sess == nil {
		return surface.ImplementSessionState{}
	}
	state := m.readWorkerSessionState(ctx, sess, false).State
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
	return m.ForSessionWithReading(ctx, sess).State
}

// ForSessionWithReading returns coordinator turn axes together with the exact
// ParentReading and progress snapshot used to compute them, keeping generation
// and progress version coherent across a single read.
func (m *State) ForSessionWithReading(ctx context.Context, sess *api.Session) SessionReading {
	if m == nil || sess == nil {
		reading, err := m.ReadParent(ctx, sess)
		return SessionReading{
			State:     surface.ImplementSessionState{WorkerReadUnknown: err != nil || !reading.Known},
			Parent:    reading,
			ParentErr: err,
		}
	}
	workerReading := m.readWorkerSessionState(ctx, sess, true)
	state := workerReading.State
	reading, readErr := workerReading.Parent, workerReading.ParentErr
	if m.workflows != nil {
		if vars, err := m.workflows.ScaffoldVarsForSession(ctx, sess.ID); err == nil {
			b := batch.Read(vars)
			state.BatchPhase = b.Phase
			state.BatchSeq = b.Seq
			state.PendingUserInput = scaffoldvars.HasPendingUserInput(vars)
		}
	}
	var progressSnapshot progress.Snapshot
	var progressErr error
	if m.progress != nil {
		rootID := sessiontree.RootID(ctx, m.sessionStore, sess.ID)
		snapshot, err := m.progress.Snapshot(ctx, rootID)
		if err != nil {
			progressErr = err
		} else {
			if m.reconciliation != nil {
				snapshot.Reconciliation = m.reconciliation.Reconciliation(rootID)
			}
			progressSnapshot = snapshot
			var sourceArtifact *progress.VerificationArtifact
			if src, ok := m.verification.(interface {
				Revision(context.Context, string) (string, string)
				SourceEvidenceRoot(context.Context, *api.Session) string
			}); ok {
				if rev, digest := src.Revision(ctx, src.SourceEvidenceRoot(ctx, sess)); rev != "" && digest != "" {
					sourceArtifact = &progress.VerificationArtifact{
						Kind:     "source_tree",
						Identity: digest,
						Version:  rev,
					}
				}
			}
			encoded, _ := json.Marshal(progress.ForRequestWithSource(rootID, snapshot, sourceArtifact)) //nolint:errchkjson // Progress snapshots hold plain text, numbers and times.
			state.ProgressSnapshot = string(encoded)
		}
	}
	state.ProgressOpenCount = progressSnapshot.OpenStepCount()
	state.ProgressMissing = progressSnapshot.Missing()
	var rounds []WorkerRoundFact
	if m.workerRounds != nil {
		if loaded, err := m.workerRounds(ctx, sess.ID); err != nil {
			workerCycleLog.Warn("worker rounds read failed", "session_id", sess.ID, "err", err)
			state.WorkerReadUnknown = true
		} else {
			rounds = loaded
		}
	}
	state.WorkersNeedingCoordinatorNames = WorkersNeedingCoordinatorNames(rounds)
	state.FinishedWorkerJobs = FinishedWorkerJobs(rounds)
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
			state.BatchReadyForSynthesis = BatchReadyForSynthesis(state, rounds, progressSnapshot, verifyRequired, verifyPassed || verifyUnverified)
			state.OpenRepairSinceUserIntent = OpenRepair(rounds, verifyRepair)
			since := api.UserIntentBoundary(msgs)
			state.ProgressGatedToolAttemptedSinceIntent = progress.ProgressGatedToolAttemptedSinceBoundary(msgs, since)
		}
	}
	return SessionReading{
		State:       state,
		Parent:      reading,
		ParentErr:   readErr,
		Progress:    progressSnapshot,
		ProgressErr: progressErr,
	}
}
