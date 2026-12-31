// Package workertopology binds orchestrated workflow topologies onto durable
// worker records and the worker queue.
package workertopology

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// Runtime binds topology units to worker records and the queue.
type Runtime struct {
	Records *workerrecords.Store
	Queue   worker.WorkerQueue
	Tasks   worker.WorkerTasks

	mu            sync.Mutex
	batches       map[string]*orchestration.TopologyBatch
	units         map[string][]orchestration.TopologyUnit
	bySession     map[string]string
	byWorkflowRun map[string]string
}

// New constructs a durable worker-backed topology runtime.
func New(records *workerrecords.Store, queue worker.WorkerQueue, tasks worker.WorkerTasks) *Runtime {
	if records == nil || queue == nil || tasks == nil {
		panic("topology runtime requires worker records, a queue and its tasks")
	}
	return &Runtime{
		Records:       records,
		Queue:         queue,
		Tasks:         tasks,
		batches:       make(map[string]*orchestration.TopologyBatch),
		units:         make(map[string][]orchestration.TopologyUnit),
		bySession:     make(map[string]string),
		byWorkflowRun: make(map[string]string),
	}
}

func (r *Runtime) CreateBatch(
	ctx context.Context,
	batch orchestration.TopologyBatch,
	units []orchestration.TopologyUnit,
) (*orchestration.TopologyBatch, []orchestration.TopologyUnit, error) {
	if strings.TrimSpace(batch.ID) == "" {
		batch.ID = uuid.NewString()
	}
	if batch.Status == "" {
		batch.Status = orchestration.TopologyBatchActive
	}
	actor := coordinatorActorForSession(batch.SessionID)
	createdUnits := make([]orchestration.TopologyUnit, len(units))
	idMap := make(map[string]string, len(units))
	for i, u := range units {
		mode := workerrecords.ScopeRead
		if strings.TrimSpace(u.AgentType) == orchestration.ProfileImplementer {
			mode = workerrecords.ScopeWrite
		}
		workflowPhase := ""
		workflowWorkID := ""
		if strings.TrimSpace(batch.WorkflowRunID) != "" {
			workflowPhase = u.Phase
			workflowWorkID = u.WorkID
		} else if strings.TrimSpace(batch.BlueprintPath) != "" {
			workflowWorkID = u.WorkID
		}
		op := workerrecords.Op{ID: "topology:" + batch.ID + ":worker:" + u.WorkID + ":" + uuid.NewString()}
		receipt, err := r.Records.CreateWorker(ctx, actor, op, workerrecords.WorkerSpec{
			AgentType:      u.AgentType,
			ScopeMode:      mode,
			Charter:        api.WorkerTaskCharter{Goal: u.Prompt},
			WorkflowRunID:  batch.WorkflowRunID,
			WorkflowPhase:  workflowPhase,
			WorkflowWorkID: workflowWorkID,
			BlueprintPath:  batch.BlueprintPath,
			Files:          []string{"**/*"},
		})
		if err != nil {
			return nil, nil, err
		}
		if u.ID != "" {
			idMap[u.ID] = receipt.WorkerID
		}
		u.ID = receipt.WorkerID
		u.WorkerID = receipt.WorkerID
		u.Status = api.LegStatusPending
		createdUnits[i] = u
	}
	for i := range createdUnits {
		if mapped, ok := idMap[createdUnits[i].ParentID]; ok {
			createdUnits[i].ParentID = mapped
		}
	}

	r.mu.Lock()
	stored := batch
	if existing, ok := r.batches[stored.ID]; ok {
		r.units[stored.ID] = append(r.units[stored.ID], createdUnits...)
		if stored.WorkspacePath != "" {
			existing.WorkspacePath = stored.WorkspacePath
		}
		if stored.WorkspaceMode != "" {
			existing.WorkspaceMode = stored.WorkspaceMode
		}
		if stored.Task != "" {
			existing.Task = stored.Task
		}
		if stored.Pattern != "" {
			existing.Pattern = stored.Pattern
		}
		if stored.WorkflowID != "" {
			existing.WorkflowID = stored.WorkflowID
		}
		if stored.WorkflowVersion != "" {
			existing.WorkflowVersion = stored.WorkflowVersion
		}
		existing.Status = computeBatchStatus(r.units[stored.ID], existing.Status)
		stored = *existing
	} else {
		r.batches[stored.ID] = &stored
		r.units[stored.ID] = append([]orchestration.TopologyUnit(nil), createdUnits...)
	}
	if s := strings.TrimSpace(stored.SessionID); s != "" {
		r.bySession[s] = stored.ID
	}
	if wfRun := strings.TrimSpace(stored.WorkflowRunID); wfRun != "" {
		r.byWorkflowRun[wfRun] = stored.ID
	}
	r.mu.Unlock()

	out := stored
	return &out, createdUnits, nil
}

func (r *Runtime) BatchBySession(_ context.Context, sessionID string) (string, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	id, ok := r.bySession[strings.TrimSpace(sessionID)]
	return id, ok, nil
}

func (r *Runtime) BatchByWorkflowRun(ctx context.Context, workflowRunID string) (string, bool, error) {
	workflowRunID = strings.TrimSpace(workflowRunID)
	if workflowRunID == "" {
		return "", false, nil
	}
	units, bound, err := r.loadOpenWorkflowUnits(ctx, workflowRunID)
	if err != nil {
		return "", false, err
	}
	if len(bound) == 0 {
		r.mu.Lock()
		if oldID, ok := r.byWorkflowRun[workflowRunID]; ok {
			delete(r.byWorkflowRun, workflowRunID)
			delete(r.batches, oldID)
			delete(r.units, oldID)
		}
		r.mu.Unlock()
		return "", false, nil
	}

	r.mu.Lock()
	batchID := r.byWorkflowRun[workflowRunID]
	if batchID == "" {
		batchID = "wf:" + workflowRunID
	}
	batch := orchestration.TopologyBatch{
		ID:            batchID,
		SessionID:     bound[0].SessionID,
		ProjectID:     bound[0].ProjectID,
		WorkflowRunID: workflowRunID,
		BlueprintPath: bound[0].BlueprintPath,
		Status:        computeBatchStatus(units, orchestration.TopologyBatchActive),
	}
	r.batches[batchID] = &batch
	r.units[batchID] = units
	r.byWorkflowRun[workflowRunID] = batchID
	if batch.SessionID != "" {
		r.bySession[batch.SessionID] = batchID
	}
	r.mu.Unlock()
	return batchID, true, nil
}

func (r *Runtime) loadOpenWorkflowUnits(ctx context.Context, workflowRunID string) ([]orchestration.TopologyUnit, []workerrecords.Worker, error) {
	workers, err := r.Records.ByWorkflowRun(ctx, workflowRunID)
	if err != nil {
		return nil, nil, err
	}
	var bound []workerrecords.Worker
	for _, w := range workers {
		if w.WorkflowWorkID != "" && w.ClosedReason != workerrecords.CloseSuperseded {
			bound = append(bound, w)
		}
	}
	if len(bound) == 0 {
		return nil, nil, nil
	}
	units := make([]orchestration.TopologyUnit, len(bound))
	for i, w := range bound {
		status, summary, jobID, wsID, wsRoot, pErr := r.projectWorkerUnit(ctx, w)
		if pErr != nil {
			return nil, nil, pErr
		}
		units[i] = orchestration.TopologyUnit{
			ID:            w.ID,
			WorkID:        w.WorkflowWorkID,
			AgentType:     w.AgentType,
			Prompt:        w.Charter.Goal,
			Phase:         w.WorkflowPhase,
			WorkspaceID:   wsID,
			WorkspaceRoot: wsRoot,
			WorkerID:      w.ID,
			JobID:         jobID,
			Status:        status,
			Summary:       summary,
		}
	}
	return units, bound, nil
}

func (r *Runtime) GetBatch(ctx context.Context, batchID string) (*orchestration.TopologyBatch, error) {
	batchID = strings.TrimSpace(batchID)
	if _, err := r.ListUnits(ctx, batchID); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	b, ok := r.batches[batchID]
	if !ok {
		return nil, fmt.Errorf("%w: batch %q", orchestration.ErrTopologyUnitNotFound, batchID)
	}
	out := *b
	return &out, nil
}

func (r *Runtime) GetUnit(ctx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
	units, err := r.ListUnits(ctx, batchID)
	if err != nil {
		return nil, err
	}
	for i := range units {
		if units[i].ID == unitID {
			out := units[i]
			return &out, nil
		}
	}
	return nil, fmt.Errorf("%w: unit %q in batch %q", orchestration.ErrTopologyUnitNotFound, unitID, batchID)
}

func (r *Runtime) ListUnits(ctx context.Context, batchID string) ([]orchestration.TopologyUnit, error) {
	batchID = strings.TrimSpace(batchID)
	r.mu.Lock()
	b, ok := r.batches[batchID]
	var sessionID string
	var workflowRunID string
	var snapshot []orchestration.TopologyUnit
	if ok {
		sessionID = b.SessionID
		workflowRunID = strings.TrimSpace(b.WorkflowRunID)
		snapshot = append([]orchestration.TopologyUnit(nil), r.units[batchID]...)
	}
	r.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("%w: batch %q", orchestration.ErrTopologyUnitNotFound, batchID)
	}
	if workflowRunID != "" {
		units, _, err := r.loadOpenWorkflowUnits(ctx, workflowRunID)
		if err != nil {
			return nil, err
		}
		r.mu.Lock()
		if cur, exists := r.batches[batchID]; exists {
			r.units[batchID] = append([]orchestration.TopologyUnit(nil), units...)
			cur.Status = computeBatchStatus(units, cur.Status)
		}
		r.mu.Unlock()
		return units, nil
	}
	actor := coordinatorActorForSession(sessionID)
	for i := range snapshot {
		if snapshot[i].WorkerID == "" {
			continue
		}
		w, err := r.Records.Worker(ctx, actor, snapshot[i].WorkerID)
		if errors.Is(err, workerrecords.ErrWorkerNotFound) {
			return nil, fmt.Errorf("%w: unit %q in batch %q: %w", orchestration.ErrTopologyUnitNotFound, snapshot[i].ID, batchID, err)
		}
		if err != nil {
			return nil, err
		}
		status, summary, jobID, wsID, wsRoot, err := r.projectWorkerUnit(ctx, w)
		if err != nil {
			return nil, err
		}
		snapshot[i].Status = status
		snapshot[i].Summary = summary
		if jobID != "" {
			snapshot[i].JobID = jobID
		}
		if wsID != "" {
			snapshot[i].WorkspaceID = wsID
		}
		if wsRoot != "" {
			snapshot[i].WorkspaceRoot = wsRoot
		}
	}
	r.mu.Lock()
	if cur, exists := r.batches[batchID]; exists {
		existing := r.units[batchID]
		for i := range snapshot {
			if i >= len(existing) || existing[i].ID != snapshot[i].ID {
				continue
			}
			if existing[i].Status.IsTerminal() && !snapshot[i].Status.IsTerminal() {
				snapshot[i].Status = existing[i].Status
				if snapshot[i].Summary == "" {
					snapshot[i].Summary = existing[i].Summary
				}
			}
			if snapshot[i].JobID == "" && existing[i].JobID != "" {
				snapshot[i].JobID = existing[i].JobID
			}
		}
		r.units[batchID] = append([]orchestration.TopologyUnit(nil), snapshot...)
		cur.Status = computeBatchStatus(snapshot, cur.Status)
	}
	r.mu.Unlock()
	return snapshot, nil
}

func (r *Runtime) UpdateUnit(ctx context.Context, operationID, batchID string, unit orchestration.TopologyUnit) error {
	batchID = strings.TrimSpace(batchID)
	r.mu.Lock()
	b, ok := r.batches[batchID]
	list := r.units[batchID]
	idx := -1
	for i := range list {
		if list[i].ID == unit.ID {
			idx = i
			break
		}
	}
	var prevPrompt string
	var sessionID string
	if ok && idx >= 0 {
		prevPrompt = list[idx].Prompt
		sessionID = b.SessionID
	}
	r.mu.Unlock()
	if !ok || idx < 0 {
		return fmt.Errorf("%w: unit %q in batch %q", orchestration.ErrTopologyUnitNotFound, unit.ID, batchID)
	}
	if strings.TrimSpace(unit.Prompt) != "" && unit.Prompt != prevPrompt && unit.WorkerID != "" {
		actor := coordinatorActorForSession(sessionID)
		op := workerrecords.Op{ID: "topology:" + batchID + ":brief:" + unit.ID + ":" + operationID}
		if _, err := r.Records.SetCharter(ctx, actor, op, unit.WorkerID, api.WorkerTaskCharter{Goal: unit.Prompt}); err != nil {
			if errors.Is(err, workerrecords.ErrWorkerClosed) {
				return fmt.Errorf("topology unit %q closed in batch %q: %w: %w: %w", unit.ID, batchID, orchestration.ErrTopologyChangeRefused, orchestration.ErrTopologyUnitNotFound, err)
			}
			var refusal workerrecords.RefusalError
			if errors.As(err, &refusal) {
				return fmt.Errorf("%w: %w", orchestration.ErrTopologyChangeRefused, err)
			}
			var refusal workerrecords.RefusalError
			if errors.As(err, &refusal) {
				return fmt.Errorf("%w: %w", orchestration.ErrTopologyChangeRefused, err)
			}
			return err
		}
	}
	r.mu.Lock()
	if cur := r.units[batchID]; idx < len(cur) && cur[idx].ID == unit.ID {
		if cur[idx].Status.IsTerminal() && !unit.Status.IsTerminal() {
			unit.Status = cur[idx].Status
			if unit.Summary == "" {
				unit.Summary = cur[idx].Summary
			}
		}
		if unit.JobID == "" && cur[idx].JobID != "" {
			unit.JobID = cur[idx].JobID
		}
		cur[idx] = unit
	}
	r.mu.Unlock()
	return nil
}
