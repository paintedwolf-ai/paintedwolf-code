package workertopology

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

const heldJobCleanupTimeout = 5 * time.Second

func (r *Runtime) DispatchUnit(ctx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
	if r == nil || r.Records == nil || r.Queue == nil {
		return nil, fmt.Errorf("topology runtime not configured")
	}
	batchID = strings.TrimSpace(batchID)
	r.mu.Lock()
	_, ok := r.batches[batchID]
	var coord *batchCoord
	if ok {
		coord = r.batchCoordLocked(batchID)
	}
	r.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("topology unit %q not found in batch %q", unitID, batchID)
	}
	beginRes, err := coord.beginDispatch(ctx)
	if err != nil {
		return nil, err
	}
	switch beginRes {
	case dispatchAllowed:
	case dispatchBatchAborted:
		return nil, fmt.Errorf("topology batch %q: %w", batchID, orchestration.ErrTopologyBatchAborted)
	case dispatchAbortIncomplete:
		return nil, fmt.Errorf("topology batch %q abort incomplete", batchID)
	}
	released := false
	releaseDispatch := func() {
		if !released {
			released = true
			coord.endDispatch()
		}
	}
	defer releaseDispatch()

	r.mu.Lock()
	b, ok := r.batches[batchID]
	var batchCopy orchestration.TopologyBatch
	var unitCopy orchestration.TopologyUnit
	foundUnit := false
	if ok {
		batchCopy = *b
		for _, u := range r.units[batchID] {
			if u.ID == unitID {
				unitCopy = u
				foundUnit = true
				break
			}
		}
	}
	r.mu.Unlock()
	if !ok || !foundUnit {
		return nil, fmt.Errorf("topology unit %q not found in batch %q", unitID, batchID)
	}
	if batchCopy.Status == orchestration.TopologyBatchAborted {
		return nil, fmt.Errorf("topology batch %q: %w", batchID, orchestration.ErrTopologyBatchAborted)
	}
	if r.CoordinationGate == nil {
		return nil, &workeradmission.CoordinationAuthorityUnavailableError{Reason: "coordination_gate_unavailable"}
	}
	if r.ResolveCallerProfile == nil {
		return nil, &workeradmission.CoordinationAuthorityUnavailableError{Reason: "caller_profile_resolver_unavailable"}
	}
	callerProfile, ok := r.ResolveCallerProfile(ctx, batchCopy.SessionID)
	if !ok || strings.TrimSpace(callerProfile) == "" {
		return nil, &workeradmission.CoordinationAuthorityUnavailableError{
			Reason:  "caller_profile_unresolved",
			Profile: strings.TrimSpace(callerProfile),
		}
	}
	if err := r.CoordinationGate.CheckStart(ctx, workeradmission.CoordinationStartInput{
		Tool:          "topology_dispatch",
		ProjectID:     batchCopy.ProjectID,
		SessionID:     batchCopy.SessionID,
		RootSessionID: batchCopy.SessionID,
		CallerProfile: callerProfile,
		AgentType:     unitCopy.AgentType,
	}); err != nil {
		return nil, err
	}

	task := buildDispatchTask(batchCopy, unitCopy)
	jobID, err := r.Queue.Enqueue(ctx, task)
	if err != nil {
		return nil, err
	}
	if coord.isAborting() {
		cancelCtx := withBatchAbortHeldCancelOwnership(ctx, batchCopy.SessionID, batchID, unitID)
		won, cancelErr := r.cancelHeldJob(cancelCtx, jobID)
		if cancelErr != nil {
			coord.addPendingJob(jobID)
			return nil, fmt.Errorf("cancel held job %s during batch %q abort: %w", jobID, batchID, cancelErr)
		}
		if won {
			coord.markAbortCancel()
		}
		releaseDispatch()
		confirmed, waitErr := coord.waitAbortOutcome(ctx)
		if waitErr != nil {
			return nil, waitErr
		}
		if confirmed {
			return nil, fmt.Errorf("topology batch %q: %w", batchID, orchestration.ErrTopologyBatchAborted)
		}
		return nil, fmt.Errorf("topology batch %q abort incomplete", batchID)
	}
	actor := coordinatorActorForSession(batchCopy.SessionID)
	roundOp := workerrecords.Op{ID: "topology:" + batchID + ":round:" + unitID}
	if _, err := r.Records.AdmitRound(ctx, actor, roundOp, unitCopy.WorkerID, workerrecords.RoundSpec{
		JobID:           jobID,
		ExecutionTarget: string(api.ExecutionTargetLocal),
	}); err != nil {
		_, cancelErr := r.cancelHeldJob(ctx, jobID)
		if cancelErr != nil {
			coord.addPendingJob(jobID)
		}
		return nil, errors.Join(err, cancelErr)
	}
	r.mu.Lock()
	afterAdmit := r.onAfterAdmit
	r.mu.Unlock()
	if afterAdmit != nil {
		afterAdmit(batchID, unitID, jobID)
	}
	if coord.isAborting() {
		cancelCtx := withBatchAbortCancelOwnership(ctx, batchCopy.SessionID, batchID, jobID)
		won, cancelErr := r.cancelHeldJob(cancelCtx, jobID)
		if cancelErr != nil {
			r.recordDispatchedUnit(batchID, unitID, jobID, api.LegStatusDispatched)
			return nil, fmt.Errorf("cancel admitted job %s during batch %q abort: %w", jobID, batchID, cancelErr)
		}
		if won {
			coord.markAbortCancel()
			r.recordDispatchedUnit(batchID, unitID, jobID, api.LegStatusCanceled)
		} else {
			r.recordDispatchedUnit(batchID, unitID, jobID, api.LegStatusDispatched)
		}
		releaseDispatch()
		confirmed, waitErr := coord.waitAbortOutcome(ctx)
		if waitErr != nil {
			return nil, waitErr
		}
		if confirmed {
			return nil, fmt.Errorf("topology batch %q: %w", batchID, orchestration.ErrTopologyBatchAborted)
		}
		return nil, fmt.Errorf("topology batch %q abort incomplete", batchID)
	}
	if err := r.Queue.ReleaseAdmitted(ctx, jobID); err != nil {
		_, cancelErr := r.cancelHeldJob(ctx, jobID)
		if cancelErr != nil {
			r.recordDispatchedUnit(batchID, unitID, jobID, api.LegStatusDispatched)
		}
		return nil, errors.Join(err, cancelErr)
	}

	r.recordDispatchedUnit(batchID, unitID, jobID, api.LegStatusDispatched)
	releaseDispatch()
	return r.GetUnit(ctx, batchID, unitID)
}

func (r *Runtime) cancelHeldJob(ctx context.Context, jobID string) (bool, error) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), heldJobCleanupTimeout)
	defer cancel()
	return r.Queue.CancelTransition(cleanupCtx, jobID, nil)
}

func (r *Runtime) recordDispatchedUnit(batchID, unitID, jobID string, status api.LegStatus) {
	r.mu.Lock()
	defer r.mu.Unlock()
	batchAborted := r.batches[batchID] != nil && r.batches[batchID].Status == orchestration.TopologyBatchAborted
	for i := range r.units[batchID] {
		if r.units[batchID][i].ID != unitID {
			continue
		}
		r.units[batchID][i].JobID = jobID
		if !r.units[batchID][i].Status.IsTerminal() && !batchAborted {
			r.units[batchID][i].Status = status
		}
		break
	}
}

func buildDispatchTask(batchCopy orchestration.TopologyBatch, unitCopy orchestration.TopologyUnit) api.WorkerTask {
	mode := api.TaskScopeModeRead
	if strings.TrimSpace(unitCopy.AgentType) == orchestration.ProfileImplementer {
		mode = api.TaskScopeModeWrite
	}
	workflowPhase := ""
	workflowWorkID := ""
	if strings.TrimSpace(batchCopy.WorkflowRunID) != "" {
		workflowPhase = unitCopy.Phase
		workflowWorkID = unitCopy.WorkID
	} else if strings.TrimSpace(batchCopy.BlueprintPath) != "" {
		workflowWorkID = unitCopy.WorkID
	}
	prompt := strings.TrimSpace(unitCopy.Prompt)
	if prompt == "" {
		prompt = strings.TrimSpace(unitCopy.WorkID)
	}
	brief := strings.TrimSpace(unitCopy.WorkID)
	if brief == "" {
		brief = prompt
	}
	return api.WorkerTask{
		ParentSessionID: batchCopy.SessionID,
		ProjectID:       batchCopy.ProjectID,
		AgentType:       unitCopy.AgentType,
		Brief:           brief,
		Prompt:          prompt,
		Files:           []string{"**/*"},
		Scope:           &api.TaskScope{Mode: mode, Paths: []string{"**/*"}},
		WorkspacePath:   batchCopy.WorkspacePath,
		WorkspaceRoot:   unitCopy.WorkspaceRoot,
		WorkspaceRootID: unitCopy.WorkspaceID,
		WorkflowRunID:   batchCopy.WorkflowRunID,
		WorkflowPhase:   workflowPhase,
		WorkflowWorkID:  workflowWorkID,
		SpawnReason:     api.SpawnReasonInitial,
		Status:          api.WorkerStatusHeld,
		ExecutionTarget: api.ExecutionTargetLocal,
	}
}

func (r *Runtime) AbortBatch(ctx context.Context, batchID, reason string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	batchID = strings.TrimSpace(batchID)
	r.mu.Lock()
	bSnap, ok := r.batches[batchID]
	var coord *batchCoord
	var onWaiting func(string)
	var sessionID string
	if ok {
		coord = r.batchCoordLocked(batchID)
		onWaiting = r.onAbortWaiting
		sessionID = bSnap.SessionID
	}
	r.mu.Unlock()
	if !ok {
		return fmt.Errorf("topology batch %q not found", batchID)
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "aborted"
	}
	actor := coordinatorActorForSession(sessionID)
	preUnits, err := r.ListUnits(ctx, batchID)
	if err != nil {
		return err
	}
	// Recorded before any dispatch can see the abort: a cancellation it wins would
	// otherwise belong to an abort that a restarted host cannot find.
	intent, err := r.recordBatchAbortIntent(ctx, actor, batchID, reason, preUnits)
	if err != nil {
		return err
	}
	if intent != nil && strings.TrimSpace(intent.Reason) != "" {
		reason = intent.Reason
	}
	var notifyWaiting func()
	if onWaiting != nil {
		notifyWaiting = func() { onWaiting(batchID) }
	}
	alreadyAborted, err := coord.beginAbort(ctx, reason, notifyWaiting)
	if err != nil {
		return err
	}
	if alreadyAborted {
		return nil
	}
	aborted := false
	terminalNonAborted := false
	defer func() {
		coord.endAbort(aborted, terminalNonAborted)
	}()
	if r.Records != nil {
		if out, hasOut, outErr := r.Records.BatchAbortOutcome(ctx, actor, batchID); outErr != nil {
			return outErr
		} else if hasOut {
			r.mu.Lock()
			if cur, exists := r.batches[batchID]; exists {
				cur.Status = orchestration.TopologyBatchStatus(out.Status)
				if strings.TrimSpace(out.Reason) != "" {
					cur.Reason = out.Reason
				}
			}
			r.mu.Unlock()
			aborted = orchestration.TopologyBatchStatus(out.Status) == orchestration.TopologyBatchAborted
			terminalNonAborted = !aborted && orchestration.TopologyBatchStatus(out.Status) != orchestration.TopologyBatchActive
			return nil
		}
	}

	for _, pendingJobID := range coord.pendingJobsSnapshot() {
		if r.Queue != nil {
			cancelCtx := withBatchAbortCancelOwnership(ctx, sessionID, batchID, pendingJobID)
			won, err := r.Queue.CancelTransition(cancelCtx, pendingJobID, nil)
			if err != nil {
				return err
			}
			if won {
				coord.markAbortCancel()
			}
		}
		coord.clearPendingJob(pendingJobID)
	}

	units, err := r.ListUnits(ctx, batchID)
	if err != nil {
		return err
	}
	r.mu.Lock()
	b, ok := r.batches[batchID]
	if !ok {
		r.mu.Unlock()
		return fmt.Errorf("topology batch %q not found", batchID)
	}
	curStatus := b.Status
	curReason := b.Reason
	r.mu.Unlock()
	if computeBatchStatus(units, curStatus) != orchestration.TopologyBatchActive {
		status, outReason, recErr := r.reconcileBatchAbort(ctx, actor, batchID, coord, units, curStatus, curReason)
		if recErr != nil {
			return recErr
		}
		r.mu.Lock()
		if cur, exists := r.batches[batchID]; exists {
			cur.Status = status
			if strings.TrimSpace(outReason) != "" {
				cur.Reason = outReason
			}
		}
		r.mu.Unlock()
		aborted = status == orchestration.TopologyBatchAborted
		terminalNonAborted = !aborted && status != orchestration.TopologyBatchActive
		return nil
	}

	for _, u := range units {
		if err := r.cancelAbortUnit(ctx, actor, sessionID, batchID, reason, coord, u); err != nil {
			return err
		}
	}

	finalUnits, err := r.ListUnits(ctx, batchID)
	if err != nil {
		return err
	}
	status, outReason, recErr := r.reconcileBatchAbort(ctx, actor, batchID, coord, finalUnits, curStatus, curReason)
	if recErr != nil {
		return recErr
	}
	r.mu.Lock()
	if cur, exists := r.batches[batchID]; exists {
		cur.Status = status
		if strings.TrimSpace(outReason) != "" {
			cur.Reason = outReason
		}
		aborted = cur.Status == orchestration.TopologyBatchAborted
		terminalNonAborted = !aborted && cur.Status != orchestration.TopologyBatchActive
	}
	r.mu.Unlock()
	return nil
}

func (r *Runtime) cancelAbortUnit(
	ctx context.Context,
	actor workerrecords.Actor,
	sessionID, batchID, reason string,
	coord *batchCoord,
	u orchestration.TopologyUnit,
) error {
	if u.Status.IsTerminal() {
		return nil
	}
	if u.JobID != "" && r.Tasks != nil {
		cancelCtx := withBatchAbortCancelOwnership(ctx, sessionID, batchID, u.JobID)
		won, err := r.Queue.CancelTransition(cancelCtx, u.JobID, nil)
		if err != nil {
			return err
		}
		if won {
			coord.markAbortCancel()
			return nil
		}
		task, ok := r.Tasks.Get(u.JobID)
		if !ok || !isNeedsDecisionTask(task) {
			return nil
		}
	}
	if u.WorkerID != "" {
		op := workerrecords.Op{ID: "topology:" + batchID + ":abort:" + u.ID}
		if _, err := r.Records.Close(ctx, actor, op, u.WorkerID, reason); err != nil {
			return err
		}
		coord.markAbortCancel()
	}
	return nil
}

func (r *Runtime) recordBatchAbortIntent(
	ctx context.Context,
	actor workerrecords.Actor,
	batchID, reason string,
	units []orchestration.TopologyUnit,
) (*workerrecords.BatchAbortIntent, error) {
	if r.Records == nil {
		return nil, nil
	}
	var workerIDs []string
	var preCanceledJobs []string
	var preClosedWorkers []string
	for _, u := range units {
		workerIDs = append(workerIDs, u.WorkerID)
		if u.JobID != "" && r.Tasks != nil {
			if task, ok := r.Tasks.Get(u.JobID); ok && task.Status == api.WorkerStatusCanceled {
				preCanceledJobs = append(preCanceledJobs, u.JobID)
			}
		}
		if u.WorkerID != "" {
			if w, err := r.Records.Worker(ctx, actor, u.WorkerID); err == nil && w.ClosedAt != "" {
				preClosedWorkers = append(preClosedWorkers, u.WorkerID)
			}
		}
	}
	intent, err := r.Records.RecordBatchAbortIntent(ctx, actor, workerrecords.BatchAbortIntent{
		BatchID:            batchID,
		Reason:             reason,
		WorkerIDs:          workerIDs,
		PreCanceledJobIDs:  preCanceledJobs,
		PreClosedWorkerIDs: preClosedWorkers,
	})
	if err != nil {
		return nil, err
	}
	return &intent, nil
}

func batchAbortJobCancelOpID(batchID, jobID string) string {
	return "topology:" + strings.TrimSpace(batchID) + ":abort:job:" + strings.TrimSpace(jobID)
}

func batchAbortHeldCancelOpID(batchID, unitID string) string {
	return "topology:" + strings.TrimSpace(batchID) + ":abort:held:" + strings.TrimSpace(unitID)
}

func withBatchAbortCancelOwnership(ctx context.Context, sessionID, batchID, jobID string) context.Context {
	return worker.WithCancelOwnership(ctx, worker.CancelOwnership{
		OperationID: batchAbortJobCancelOpID(batchID, jobID),
		SessionID:   strings.TrimSpace(sessionID),
		Kind:        db.WorkerOperationBatchAbortJob,
		BatchID:     strings.TrimSpace(batchID),
	})
}

func withBatchAbortHeldCancelOwnership(ctx context.Context, sessionID, batchID, unitID string) context.Context {
	return worker.WithCancelOwnership(ctx, worker.CancelOwnership{
		OperationID: batchAbortHeldCancelOpID(batchID, unitID),
		SessionID:   strings.TrimSpace(sessionID),
		Kind:        db.WorkerOperationBatchAbortJob,
		BatchID:     strings.TrimSpace(batchID),
	})
}

func (r *Runtime) abortWonInStorage(
	ctx context.Context,
	actor workerrecords.Actor,
	batchID string,
	intent *workerrecords.BatchAbortIntent,
	units []orchestration.TopologyUnit,
) (bool, error) {
	if intent == nil || r.Records == nil {
		return false, nil
	}
	for _, u := range units {
		if u.JobID != "" && !slices.Contains(intent.PreCanceledJobIDs, u.JobID) {
			kind, _, ok, err := r.Records.Operation(ctx, actor, batchAbortJobCancelOpID(batchID, u.JobID))
			if err != nil {
				return false, err
			}
			if ok && kind == db.WorkerOperationBatchAbortJob {
				return true, nil
			}
		}
		if u.ID != "" {
			kind, _, ok, err := r.Records.Operation(ctx, actor, batchAbortHeldCancelOpID(batchID, u.ID))
			if err != nil {
				return false, err
			}
			if ok && kind == db.WorkerOperationBatchAbortJob {
				return true, nil
			}
		}
		if u.WorkerID != "" && !slices.Contains(intent.PreClosedWorkerIDs, u.WorkerID) {
			opID := "topology:" + batchID + ":abort:" + u.ID
			_, _, ok, err := r.Records.Operation(ctx, actor, opID)
			if err != nil {
				return false, err
			}
			if ok {
				return true, nil
			}
		}
	}
	return false, nil
}

func (r *Runtime) reconcileBatchAbort(
	ctx context.Context,
	actor workerrecords.Actor,
	batchID string,
	coord *batchCoord,
	units []orchestration.TopologyUnit,
	currentStatus orchestration.TopologyBatchStatus,
	currentReason string,
) (orchestration.TopologyBatchStatus, string, error) {
	status := computeBatchStatus(units, currentStatus)
	reason := strings.TrimSpace(currentReason)
	if r.Records != nil {
		if out, ok, err := r.Records.BatchAbortOutcome(ctx, actor, batchID); err != nil {
			return currentStatus, reason, err
		} else if ok {
			outStatus := orchestration.TopologyBatchStatus(out.Status)
			if outStatus == orchestration.TopologyBatchAborted {
				coord.markAborted()
			}
			return outStatus, strings.TrimSpace(out.Reason), nil
		}
		intent, hasIntent, err := r.Records.BatchAbortIntent(ctx, actor, batchID)
		if err != nil {
			return currentStatus, reason, err
		}
		if hasIntent {
			abortWon := coord.hadAbortCancel()
			if !abortWon {
				abortWon, err = r.abortWonInStorage(ctx, actor, batchID, &intent, units)
				if err != nil {
					return currentStatus, reason, err
				}
			}
			if status != orchestration.TopologyBatchActive {
				if abortWon && status == orchestration.TopologyBatchFailed {
					status = orchestration.TopologyBatchAborted
					if reason == "" {
						reason = strings.TrimSpace(intent.Reason)
					}
					coord.markAborted()
				}
				recorded, recErr := r.Records.RecordBatchAbortOutcome(ctx, actor, workerrecords.BatchAbortOutcome{
					BatchID: batchID,
					Status:  string(status),
					Reason:  reason,
				})
				if recErr != nil {
					return currentStatus, reason, recErr
				}
				recStatus := orchestration.TopologyBatchStatus(recorded.Status)
				if recStatus == orchestration.TopologyBatchAborted {
					coord.markAborted()
				}
				return recStatus, strings.TrimSpace(recorded.Reason), nil
			}
			return status, reason, nil
		}
	}
	if status == orchestration.TopologyBatchFailed && coord.hadAbortCancel() {
		status = orchestration.TopologyBatchAborted
		if reason == "" {
			reason = coord.reason()
		}
		coord.markAborted()
	}
	return status, reason, nil
}

func (r *Runtime) WorkflowWorkStatuses(
	ctx context.Context,
	workflowRunID string,
) (map[string]api.LegStatus, error) {
	workflowRunID = strings.TrimSpace(workflowRunID)
	if r == nil || r.Records == nil || workflowRunID == "" {
		return nil, nil
	}
	workers, err := r.Records.ByWorkflowRun(ctx, workflowRunID)
	if err != nil {
		return nil, err
	}
	if len(workers) == 0 {
		return nil, nil
	}
	out := make(map[string]api.LegStatus, len(workers))
	for _, w := range workers {
		if w.WorkflowWorkID == "" || w.ClosedReason == "superseded" {
			continue
		}
		status, _, _, _, _, pErr := r.projectWorkerUnit(ctx, w)
		if pErr != nil {
			return nil, pErr
		}
		out[w.WorkflowWorkID] = status
	}
	return out, nil
}

func (r *Runtime) projectWorkerUnit(
	ctx context.Context,
	w workerrecords.Worker,
) (status api.LegStatus, summary, jobID, wsID, wsRoot string, err error) {
	actor := coordinatorActorForSession(w.SessionID)
	rounds, err := r.Records.Rounds(ctx, actor, w.ID)
	if err != nil {
		return "", "", "", "", "", err
	}
	if len(rounds) == 0 {
		if w.ClosedAt != "" {
			return api.LegStatusCanceled, "", "", "", "", nil
		}
		return api.LegStatusPending, "", "", "", "", nil
	}
	latest := rounds[len(rounds)-1]
	jobID = latest.JobID
	if r.Tasks != nil && jobID != "" {
		if task, ok := r.Tasks.Get(jobID); ok && task != nil {
			wsID = task.WorkspaceRootID
			wsRoot = task.WorkspaceRoot
			switch task.Status {
			case api.WorkerStatusPending, api.WorkerStatusHeld:
				return api.LegStatusDispatched, "", jobID, wsID, wsRoot, nil
			case api.WorkerStatusRunning, api.WorkerStatusWaiting:
				return api.LegStatusRunning, "", jobID, wsID, wsRoot, nil
			case api.WorkerStatusComplete:
				if isNeedsDecisionTask(task) {
					if w.ClosedAt != "" {
						return api.LegStatusCanceled, "", jobID, wsID, wsRoot, nil
					}
					return api.LegStatusRunning, "", jobID, wsID, wsRoot, nil
				}
				if task.Result != nil {
					summary = strings.TrimSpace(task.Result.Summary)
				}
				return api.LegStatusComplete, summary, jobID, wsID, wsRoot, nil
			case api.WorkerStatusFailed:
				return api.LegStatusFailed, "", jobID, wsID, wsRoot, nil
			case api.WorkerStatusCanceled:
				return api.LegStatusCanceled, "", jobID, wsID, wsRoot, nil
			}
		}
	}
	if latest.SettledAt != "" {
		if latest.ResultID != "" {
			return api.LegStatusComplete, "", jobID, wsID, wsRoot, nil
		}
		return api.LegStatusCanceled, "", jobID, wsID, wsRoot, nil
	}
	return api.LegStatusRunning, "", jobID, wsID, wsRoot, nil
}

func computeBatchStatus(units []orchestration.TopologyUnit, current orchestration.TopologyBatchStatus) orchestration.TopologyBatchStatus {
	if current == orchestration.TopologyBatchAborted || len(units) == 0 {
		return current
	}
	anyFailed := false
	for _, u := range units {
		if !u.Status.IsTerminal() {
			return orchestration.TopologyBatchActive
		}
		if u.Status == api.LegStatusFailed || u.Status == api.LegStatusCanceled {
			anyFailed = true
		}
	}
	if anyFailed {
		return orchestration.TopologyBatchFailed
	}
	return orchestration.TopologyBatchDone
}

func isNeedsDecisionTask(task *api.WorkerTask) bool {
	return task != nil &&
		task.Status == api.WorkerStatusComplete &&
		task.Result != nil &&
		api.WorkerSummaryStatus(strings.TrimSpace(task.Result.Status)) == api.WorkerSummaryStatusNeedsDecision
}

func coordinatorActorForSession(sessionID string) workerrecords.Actor {
	sessionID = strings.TrimSpace(sessionID)
	return workerrecords.Actor{
		SessionID:   sessionID,
		Role:        workerrecords.RoleCoordinator,
		PrincipalID: sessionID,
	}
}
