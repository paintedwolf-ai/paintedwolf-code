// Package workertopology binds orchestrated workflow topologies onto durable
// worker records and the worker queue.
package workertopology

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// Runtime binds topology units to worker records and the queue.
type Runtime struct {
	Records *workerrecords.Store
	Queue   worker.WorkerQueue
	Tasks   worker.WorkerTasks
	// CoordinationGate enforces coordination-records eligibility and deny rules
	// before any topology, pack, fan-out, or workflow unit admits a new round.
	CoordinationGate *workeradmission.CoordinationRecordsGate
	// ResolveCallerProfile resolves the coordinator session's active tool profile
	// for CoordinationGate checks.
	ResolveCallerProfile func(ctx context.Context, sessionID string) (string, bool)
	// StartedByPerson reports whether a person started a workflow run. That start
	// answers a rule that asks before workers start.
	StartedByPerson func(ctx context.Context, workflowRunID string) (bool, error)

	mu             sync.Mutex
	batches        map[string]*orchestration.TopologyBatch
	units          map[string][]orchestration.TopologyUnit
	coords         map[string]*batchCoord
	bySession      map[string]string
	byWorkflowRun  map[string]string
	onAbortWaiting func(batchID string)
	onAfterAdmit   func(batchID, unitID, jobID string)
}

// CallerProfile returns the tool profile that the session's coordinator runs
// under. A profile that cannot be resolved is an error, never an empty answer.
func (r *Runtime) CallerProfile(ctx context.Context, sessionID string) (string, error) {
	if r.ResolveCallerProfile == nil {
		return "", &workeradmission.CoordinationAuthorityUnavailableError{Reason: "caller_profile_resolver_unavailable"}
	}
	profile, ok := r.ResolveCallerProfile(ctx, sessionID)
	profile = strings.TrimSpace(profile)
	if !ok || profile == "" {
		return "", &workeradmission.CoordinationAuthorityUnavailableError{Reason: "caller_profile_unresolved", Profile: profile}
	}
	return profile, nil
}

// requirePersonsStart refuses the workers of a workflow that no person started
// while a rule on coordination records asks.
func (r *Runtime) requirePersonsStart(ctx context.Context, batch orchestration.TopologyBatch) error {
	asks, err := r.CoordinationGate.AsksPerson(ctx, batch.ProjectID, batch.SessionID, batch.SessionID)
	if err != nil || !asks {
		return err
	}
	started := false
	if runID := strings.TrimSpace(batch.WorkflowRunID); runID != "" && r.StartedByPerson != nil {
		if started, err = r.StartedByPerson(ctx, runID); err != nil {
			return fmt.Errorf("read who started workflow run %s: %w", runID, err)
		}
	}
	if started {
		return nil
	}
	return &orchestration.RunFailure{
		Code: orchestration.RunFailureCodeStartNotAsked,
		Err:  fmt.Errorf("a rule on coordination records asks, and no person started topology batch %q", batch.ID),
	}
}

type batchCoord struct {
	mu                sync.Mutex
	changed           chan struct{}
	inFlight          int
	abortRequested    bool
	aborting          bool
	aborted           bool
	abortCausedCancel bool
	abortReason       string
	pendingJobs       map[string]struct{}
}

func newBatchCoord() *batchCoord {
	return &batchCoord{
		changed:     make(chan struct{}),
		pendingJobs: make(map[string]struct{}),
	}
}

func (c *batchCoord) signalLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

type dispatchBeginResult int

const (
	dispatchAllowed dispatchBeginResult = iota
	dispatchBatchAborted
	dispatchAbortIncomplete
)

func (c *batchCoord) beginDispatch(ctx context.Context) (dispatchBeginResult, error) {
	c.mu.Lock()
	for {
		if c.aborted {
			c.mu.Unlock()
			return dispatchBatchAborted, nil
		}
		if c.aborting {
			ch := c.changed
			c.mu.Unlock()
			select {
			case <-ch:
				c.mu.Lock()
				continue
			case <-ctx.Done():
				return dispatchAbortIncomplete, ctx.Err()
			}
		}
		if c.abortRequested {
			c.mu.Unlock()
			return dispatchAbortIncomplete, nil
		}
		c.inFlight++
		c.mu.Unlock()
		return dispatchAllowed, nil
	}
}

func (c *batchCoord) endDispatch() {
	c.mu.Lock()
	c.inFlight--
	if c.inFlight == 0 {
		c.signalLocked()
	}
	c.mu.Unlock()
}

func (c *batchCoord) isAborting() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.aborting || c.aborted || c.abortRequested
}

func (c *batchCoord) waitAbortOutcome(ctx context.Context) (confirmed bool, err error) {
	c.mu.Lock()
	for c.aborting {
		ch := c.changed
		c.mu.Unlock()
		select {
		case <-ch:
			c.mu.Lock()
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	confirmed = c.aborted
	c.mu.Unlock()
	return confirmed, nil
}

func (c *batchCoord) markAbortCancel() {
	c.mu.Lock()
	c.abortCausedCancel = true
	c.mu.Unlock()
}

func (c *batchCoord) hadAbortCancel() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.abortCausedCancel
}

func (c *batchCoord) waitAbortIdle(ctx context.Context) error {
	c.mu.Lock()
	for c.aborting {
		ch := c.changed
		c.mu.Unlock()
		select {
		case <-ch:
			c.mu.Lock()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	c.mu.Unlock()
	return nil
}

func (c *batchCoord) isActivelyAborting() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.aborting
}

func (c *batchCoord) reason() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if strings.TrimSpace(c.abortReason) == "" {
		return "aborted"
	}
	return c.abortReason
}

func (c *batchCoord) markAborted() {
	c.mu.Lock()
	c.aborted = true
	c.signalLocked()
	c.mu.Unlock()
}

func (c *batchCoord) addPendingJob(jobID string) {
	if strings.TrimSpace(jobID) == "" {
		return
	}
	c.mu.Lock()
	if c.pendingJobs == nil {
		c.pendingJobs = make(map[string]struct{})
	}
	c.pendingJobs[jobID] = struct{}{}
	c.mu.Unlock()
}

func (c *batchCoord) clearPendingJob(jobID string) {
	c.mu.Lock()
	delete(c.pendingJobs, jobID)
	c.mu.Unlock()
}

func (c *batchCoord) pendingJobsSnapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pendingJobs) == 0 {
		return nil
	}
	out := make([]string, 0, len(c.pendingJobs))
	for id := range c.pendingJobs {
		out = append(out, id)
	}
	return out
}

func (c *batchCoord) beginAbort(ctx context.Context, reason string, onWaiting func()) (alreadyAborted bool, err error) {
	c.mu.Lock()
	for c.aborting {
		if c.aborted {
			c.mu.Unlock()
			return true, nil
		}
		ch := c.changed
		c.mu.Unlock()
		select {
		case <-ch:
			c.mu.Lock()
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	if c.aborted {
		c.mu.Unlock()
		return true, nil
	}
	c.abortRequested = true
	c.aborting = true
	if strings.TrimSpace(c.abortReason) == "" && strings.TrimSpace(reason) != "" {
		c.abortReason = strings.TrimSpace(reason)
	}
	c.signalLocked()
	if c.inFlight > 0 && onWaiting != nil {
		onWaiting()
	}
	for c.inFlight > 0 {
		ch := c.changed
		c.mu.Unlock()
		select {
		case <-ch:
			c.mu.Lock()
		case <-ctx.Done():
			c.mu.Lock()
			c.aborting = false
			c.signalLocked()
			c.mu.Unlock()
			return false, ctx.Err()
		}
	}
	c.mu.Unlock()
	return false, nil
}

func (c *batchCoord) endAbort(aborted, terminalNonAborted bool) {
	c.mu.Lock()
	c.aborting = false
	if aborted {
		c.aborted = true
	} else if terminalNonAborted && len(c.pendingJobs) == 0 {
		c.abortRequested = false
	}
	c.signalLocked()
	c.mu.Unlock()
}

func (r *Runtime) batchCoordLocked(batchID string) *batchCoord {
	if r.coords == nil {
		r.coords = make(map[string]*batchCoord)
	}
	c, ok := r.coords[batchID]
	if !ok {
		c = newBatchCoord()
		if b, exists := r.batches[batchID]; exists && b.Status == orchestration.TopologyBatchAborted {
			c.aborted = true
		}
		r.coords[batchID] = c
	}
	return c
}

// New constructs a durable worker-backed topology runtime.
func New(records *workerrecords.Store, queue worker.WorkerQueue, tasks worker.WorkerTasks) *Runtime {
	return &Runtime{
		Records:       records,
		Queue:         queue,
		Tasks:         tasks,
		batches:       make(map[string]*orchestration.TopologyBatch),
		units:         make(map[string][]orchestration.TopologyUnit),
		coords:        make(map[string]*batchCoord),
		bySession:     make(map[string]string),
		byWorkflowRun: make(map[string]string),
	}
}

func (r *Runtime) CreateBatch(
	ctx context.Context,
	batch orchestration.TopologyBatch,
	units []orchestration.TopologyUnit,
) (*orchestration.TopologyBatch, []orchestration.TopologyUnit, error) {
	if r == nil || r.Records == nil {
		return nil, nil, fmt.Errorf("topology worker records not configured")
	}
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
		op := workerrecords.Op{ID: "topology:" + batch.ID + ":worker:" + u.WorkID}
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
	r.batches[stored.ID] = &stored
	r.units[stored.ID] = append([]orchestration.TopologyUnit(nil), createdUnits...)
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
	if r == nil {
		return "", false, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	id, ok := r.bySession[strings.TrimSpace(sessionID)]
	return id, ok, nil
}

func (r *Runtime) BatchByWorkflowRun(ctx context.Context, workflowRunID string) (string, bool, error) {
	workflowRunID = strings.TrimSpace(workflowRunID)
	if r == nil || r.Records == nil || workflowRunID == "" {
		return "", false, nil
	}
	r.mu.Lock()
	if id, ok := r.byWorkflowRun[workflowRunID]; ok {
		r.mu.Unlock()
		return id, true, nil
	}
	r.mu.Unlock()

	workers, err := r.Records.ByWorkflowRun(ctx, workflowRunID)
	if err != nil {
		return "", false, err
	}
	var bound []workerrecords.Worker
	for _, w := range workers {
		if w.WorkflowWorkID != "" && w.ClosedReason != workerrecords.CloseSuperseded {
			bound = append(bound, w)
		}
	}
	if len(bound) == 0 {
		return "", false, nil
	}
	abort, err := r.restoredBatchAbort(ctx, bound)
	if err != nil {
		return "", false, err
	}
	batchID := abort.batchID
	if batchID == "" {
		batchID = "wf:" + workflowRunID
	}
	units := make([]orchestration.TopologyUnit, len(bound))
	for i, w := range bound {
		status, summary, jobID, wsID, wsRoot, pErr := r.projectWorkerUnit(ctx, w)
		if pErr != nil {
			return "", false, pErr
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
	batch := orchestration.TopologyBatch{
		ID:            batchID,
		SessionID:     bound[0].SessionID,
		ProjectID:     bound[0].ProjectID,
		WorkflowRunID: workflowRunID,
		BlueprintPath: bound[0].BlueprintPath,
		Status:        computeBatchStatus(units, orchestration.TopologyBatchActive),
	}
	if abort.settled {
		batch.Status, batch.Reason = abort.status, abort.reason
	}

	r.mu.Lock()
	if existing, ok := r.byWorkflowRun[workflowRunID]; ok {
		r.mu.Unlock()
		return existing, true, nil
	}
	r.batches[batchID] = &batch
	r.units[batchID] = units
	r.byWorkflowRun[workflowRunID] = batchID
	if batchID == abort.batchID && !abort.settled {
		coord := r.batchCoordLocked(batchID)
		coord.mu.Lock()
		coord.abortRequested, coord.abortReason = true, abort.reason
		coord.mu.Unlock()
	}
	if batch.SessionID != "" {
		r.bySession[batch.SessionID] = batchID
	}
	r.mu.Unlock()
	return batchID, true, nil
}

// restoredAbort is the abort a previous host recorded for a batch.
type restoredAbort struct {
	batchID string
	reason  string
	// settled reports a recorded outcome; without one the abort is still owed
	// and the batch dispatches nothing more until a retry finishes it.
	settled bool
	status  orchestration.TopologyBatchStatus
}

// restoredBatchAbort finds the abort recorded for any of the workers a batch
// is rebuilt from, and the batch ID its records are kept under.
func (r *Runtime) restoredBatchAbort(ctx context.Context, bound []workerrecords.Worker) (restoredAbort, error) {
	for _, w := range bound {
		actor := coordinatorActorForSession(w.SessionID)
		batchID, ok, err := r.Records.AbortedBatchOfWorker(ctx, actor, w.ID)
		if err != nil {
			return restoredAbort{}, err
		}
		if !ok {
			continue
		}
		outcome, settled, err := r.Records.BatchAbortOutcome(ctx, actor, batchID)
		if err != nil {
			return restoredAbort{}, err
		}
		if settled {
			return restoredAbort{
				batchID: batchID, reason: outcome.Reason, settled: true,
				status: orchestration.TopologyBatchStatus(outcome.Status),
			}, nil
		}
		intent, _, err := r.Records.BatchAbortIntent(ctx, actor, batchID)
		if err != nil {
			return restoredAbort{}, err
		}
		return restoredAbort{batchID: batchID, reason: intent.Reason}, nil
	}
	return restoredAbort{}, nil
}

func (r *Runtime) GetBatch(ctx context.Context, batchID string) (*orchestration.TopologyBatch, error) {
	batchID = strings.TrimSpace(batchID)
	r.mu.Lock()
	bSnap, ok := r.batches[batchID]
	var coord *batchCoord
	var sessionID string
	if ok {
		coord = r.batchCoordLocked(batchID)
		sessionID = bSnap.SessionID
	}
	r.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("topology batch %q not found", batchID)
	}
	actor := coordinatorActorForSession(sessionID)
	for {
		if err := coord.waitAbortIdle(ctx); err != nil {
			return nil, err
		}
		units, err := r.ListUnits(ctx, batchID)
		if err != nil {
			return nil, err
		}
		if coord.isActivelyAborting() {
			continue
		}
		r.mu.Lock()
		b, ok := r.batches[batchID]
		if !ok {
			r.mu.Unlock()
			return nil, fmt.Errorf("topology batch %q not found", batchID)
		}
		curStatus := b.Status
		curReason := b.Reason
		r.mu.Unlock()
		status, outReason, err := r.reconcileBatchAbort(ctx, actor, batchID, coord, units, curStatus, curReason)
		if err != nil {
			return nil, err
		}
		r.mu.Lock()
		b, ok = r.batches[batchID]
		if !ok {
			r.mu.Unlock()
			return nil, fmt.Errorf("topology batch %q not found", batchID)
		}
		if coord.isActivelyAborting() {
			r.mu.Unlock()
			continue
		}
		b.Status = status
		if strings.TrimSpace(outReason) != "" {
			b.Reason = outReason
		}
		out := *b
		r.mu.Unlock()
		return &out, nil
	}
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
	return nil, fmt.Errorf("topology unit %q not found in batch %q", unitID, batchID)
}

func (r *Runtime) ListUnits(ctx context.Context, batchID string) ([]orchestration.TopologyUnit, error) {
	batchID = strings.TrimSpace(batchID)
	r.mu.Lock()
	b, ok := r.batches[batchID]
	var sessionID string
	var snapshot []orchestration.TopologyUnit
	if ok {
		sessionID = b.SessionID
		snapshot = append([]orchestration.TopologyUnit(nil), r.units[batchID]...)
	}
	r.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("topology batch %q not found", batchID)
	}
	actor := coordinatorActorForSession(sessionID)
	for i := range snapshot {
		if snapshot[i].WorkerID == "" {
			continue
		}
		w, err := r.Records.Worker(ctx, actor, snapshot[i].WorkerID)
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

func (r *Runtime) UpdateUnit(ctx context.Context, batchID string, unit orchestration.TopologyUnit) error {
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
		return fmt.Errorf("topology unit %q not found in batch %q", unit.ID, batchID)
	}
	if strings.TrimSpace(unit.Prompt) != "" && unit.Prompt != prevPrompt && unit.WorkerID != "" {
		actor := coordinatorActorForSession(sessionID)
		op := workerrecords.Op{ID: "topology:" + batchID + ":brief:" + unit.ID + ":" + uuid.NewString()}
		if _, err := r.Records.SetCharter(ctx, actor, op, unit.WorkerID, api.WorkerTaskCharter{Goal: unit.Prompt}); err != nil {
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
