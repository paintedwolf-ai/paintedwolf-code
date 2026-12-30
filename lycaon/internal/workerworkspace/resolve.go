package workerworkspace

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workeridentity"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Intent selects how Resolve acquires a worker workspace.
type Intent string

const (
	// IntentLive leases an existing tree without renewing retention or rebuilding.
	IntentLive Intent = "live"
	// IntentRestore explicitly rebuilds an evicted tree, serialized per binding.
	IntentRestore Intent = "restore"
)

// FaultKind classifies typed worker workspace resolution failures.
type FaultKind string

const (
	FaultNotFound          FaultKind = "not_found"
	FaultReplaced          FaultKind = "replaced"
	FaultCleared           FaultKind = "cleared"
	FaultGone              FaultKind = "gone"
	FaultVolumeUnavailable FaultKind = "volume_unavailable"
	FaultUnavailable       FaultKind = "unavailable"
)

// Fault is a typed worker workspace resolution error.
type Fault struct {
	Kind       FaultKind
	Restorable bool
	Message    string
	Cause      error
}

func (f *Fault) Error() string {
	if f == nil {
		return ""
	}
	if f.Message != "" {
		return f.Message
	}
	return string(f.Kind)
}

func (f *Fault) Unwrap() error {
	if f == nil {
		return nil
	}
	return f.Cause
}

// Resolved holds an active lease and captured root map for one worker workspace.
// Always call Release when finished.
type Resolved struct {
	Lease          *worker.BranchLease
	RootMap        []projectroot.RootRef
	Incarnation    string
	Descriptor     Descriptor
	BindingJobID   string
	Restore        *RestoreResult
	incarnations   interface{ TokenForLane(string, int64) string }
	laneGeneration int64
}

// Release releases the held branch lease. Safe to call more than once.
func (r *Resolved) Release() {
	if r == nil || r.Lease == nil {
		return
	}
	r.Lease.Release()
}

// Revalidate verifies that the leased branch's incarnation has not advanced
// since acquisition. A mismatch returns a FaultReplaced error.
func (r *Resolved) Revalidate() error {
	if r == nil || r.Lease == nil || r.incarnations == nil {
		return nil
	}
	current := r.incarnations.TokenForLane(r.Lease.Root, r.laneGeneration)
	if current != r.Incarnation {
		return &Fault{
			Kind:    FaultReplaced,
			Message: "worker workspace was replaced while reading",
		}
	}
	return nil
}

// Resolve validates session-family and project membership for workspaceKey and
// resolves it according to intent.
//
// IntentLive never rebuilds. IntentRestore shares a restore only for the
// same binding and returns the report alongside a live lease.
func (s *Service) Resolve(
	ctx context.Context,
	person people.Person,
	projectID, sessionID, workspaceKey, expectedIncarnation string,
	intent Intent,
) (*Resolved, error) {
	workspaceKey = strings.TrimSpace(workspaceKey)
	expectedIncarnation = strings.TrimSpace(expectedIncarnation)
	if workspaceKey == "" {
		return nil, &Fault{Kind: FaultNotFound, Message: "worker workspace not found"}
	}
	bindings, err := s.familyBindings(ctx, person, projectID, sessionID)
	if err != nil {
		return nil, &Fault{Kind: FaultUnavailable, Message: "worker workspace unavailable", Cause: err}
	}
	matched := bindingForKey(bindings, workspaceKey)
	if matched == nil {
		return nil, &Fault{Kind: FaultNotFound, Message: "worker workspace not found"}
	}

	switch intent {
	case IntentLive:
		return s.resolveLive(ctx, matched, expectedIncarnation)
	case IntentRestore:
		return s.resolveRestore(ctx, matched)
	default:
		return nil, fmt.Errorf("unknown worker workspace resolve intent %q", intent)
	}
}

func (s *Service) leaseLive(ctx context.Context, b *laneBinding) (*worker.BranchLease, error) {
	if b.bindingTask != nil {
		return worker.LeaseExistingBranch(ctx, b.bindingTask, worker.BranchLeaseOptions{})
	}
	if s.branches == nil {
		return nil, worker.ErrWorkerBranchUnread
	}
	lease, _, err := s.branches.LeasePreparedBranch(ctx, b.descriptor.WorkerRecordID, b.descriptor.Preparation, false)
	return lease, err
}

func (s *Service) resolveLive(ctx context.Context, b *laneBinding, expectedIncarnation string) (*Resolved, error) {
	if b.descriptor.State == StatePreparing || b.descriptor.State == StateRecovering {
		return nil, &Fault{
			Kind:    FaultUnavailable,
			Message: "worker workspace is not ready yet",
		}
	}
	lease, err := s.leaseLive(ctx, b)
	if err != nil {
		return nil, mapBranchLeaseError(err)
	}
	if err := ctx.Err(); err != nil {
		lease.Release()
		return nil, err
	}
	if err := s.lifeCtx.Err(); err != nil {
		lease.Release()
		return nil, err
	}
	inc := s.incarnations.TokenForLane(lease.Root, b.descriptor.LaneGeneration)
	if expectedIncarnation != "" && expectedIncarnation != inc {
		lease.Release()
		return nil, &Fault{
			Kind:    FaultReplaced,
			Message: "worker workspace was replaced",
		}
	}
	rootMap, err := workspace.BranchRootRefs(lease.Root)
	if err != nil {
		lease.Release()
		return nil, &Fault{Kind: FaultUnavailable, Message: "worker workspace root layout unavailable", Cause: err}
	}
	desc := b.descriptor
	desc.State = StateReady
	desc.Incarnation = inc
	return &Resolved{
		Lease:          lease,
		RootMap:        rootMap,
		Incarnation:    inc,
		Descriptor:     desc,
		BindingJobID:   b.descriptor.BindingJobID,
		incarnations:   s.incarnations,
		laneGeneration: b.descriptor.LaneGeneration,
	}, nil
}

func (s *Service) resolveRestore(ctx context.Context, b *laneBinding) (*Resolved, error) {
	if b.descriptor.State == StatePreparing || b.descriptor.State == StateRecovering {
		return nil, &Fault{
			Kind:    FaultUnavailable,
			Message: "worker workspace is not ready to restore",
		}
	}
	if s.branches == nil {
		return nil, &Fault{Kind: FaultUnavailable, Message: "worker branch service unavailable"}
	}
	res, err := s.runRestoreSingleFlight(ctx, b)
	if err != nil {
		return nil, err
	}
	// Acquire a non-touching lease on the now-present tree so callers hold a
	// proper lease, and verify the lease matches the incarnation produced by
	// the restore flight.
	lease, err := s.leaseLive(ctx, b)
	if err != nil {
		return nil, mapBranchLeaseError(err)
	}
	if err := ctx.Err(); err != nil {
		lease.Release()
		return nil, err
	}
	if err := s.lifeCtx.Err(); err != nil {
		lease.Release()
		return nil, err
	}
	inc := s.incarnations.TokenForLane(lease.Root, b.descriptor.LaneGeneration)
	if inc != res.Incarnation {
		lease.Release()
		return nil, &Fault{
			Kind:    FaultReplaced,
			Message: "worker workspace was replaced during restore",
		}
	}
	rootMap, err := workspace.BranchRootRefs(lease.Root)
	if err != nil {
		lease.Release()
		return nil, &Fault{Kind: FaultUnavailable, Message: "worker workspace root layout unavailable", Cause: err}
	}
	res.Incarnation = inc
	res.Descriptor.Incarnation = inc
	return &Resolved{
		Lease:          lease,
		RootMap:        rootMap,
		Incarnation:    inc,
		Descriptor:     res.Descriptor,
		BindingJobID:   b.descriptor.BindingJobID,
		Restore:        &res,
		incarnations:   s.incarnations,
		laneGeneration: b.descriptor.LaneGeneration,
	}, nil
}

func (s *Service) runRestoreSingleFlight(ctx context.Context, b *laneBinding) (RestoreResult, error) {
	if err := ctx.Err(); err != nil {
		return RestoreResult{}, err
	}
	key := restoreKey{workspace: b.descriptor.WorkspaceKey, job: b.descriptor.BindingJobID, preparation: b.descriptor.Preparation}
	s.restoreMu.Lock()
	if s.closed {
		s.restoreMu.Unlock()
		return RestoreResult{}, context.Canceled
	}
	flight, exists := s.restores[key]
	var launch func()
	if !exists {
		flight = &restoreFlight{done: make(chan struct{})}
		s.restores[key] = flight
		s.flights.Add(1)
		binding := *b
		bg := s.background
		launch = func() {
			if bg != nil {
				bg.Go(ctx, func(flightCtx context.Context) {
					s.runRestoreFlight(flightCtx, key, flight, binding)
				})
				return
			}
			go s.runRestoreFlight(context.WithoutCancel(ctx), key, flight, binding)
		}
	}
	s.restoreMu.Unlock()
	if launch != nil {
		launch()
	}
	if exists && s.restoreJoinHook != nil {
		s.restoreJoinHook()
	}

	select {
	case <-flight.done:
		return flight.result, flight.err
	case <-ctx.Done():
		return RestoreResult{}, ctx.Err()
	}
}

func (s *Service) runRestoreFlight(flightCtx context.Context, key restoreKey, f *restoreFlight, binding laneBinding) {
	defer s.flights.Done()
	runCtx, cancel := context.WithCancel(flightCtx)
	stopLife := context.AfterFunc(s.lifeCtx, cancel) //nolint:contextcheck // Service shutdown triggers cancellation.
	defer stopLife()
	defer cancel()
	defer func() {
		s.restoreMu.Lock()
		delete(s.restores, key)
		s.restoreMu.Unlock()
		close(f.done)
	}()

	if err := runCtx.Err(); err != nil {
		f.err = err
		return
	}
	var (
		lease  *worker.BranchLease
		report worker.BranchEnsureReport
		err    error
	)
	if binding.bindingTask == nil {
		lease, report.Rebuilt, err = s.branches.LeasePreparedBranch(runCtx, binding.descriptor.WorkerRecordID, binding.descriptor.Preparation, true)
	} else {
		_, lease, report, err = s.branches.EnsureWorkerBranch(runCtx, binding.bindingTask.ID)
	}
	if err != nil {
		f.err = mapBranchLeaseError(err)
		return
	}
	if err := runCtx.Err(); err != nil {
		lease.Release()
		f.err = err
		return
	}
	root := lease.Root
	inc := s.incarnations.TokenForLane(root, binding.descriptor.LaneGeneration)
	lease.Release()

	desc := binding.descriptor
	desc.State = StateReady
	desc.Incarnation = inc
	f.result = RestoreResult{
		Descriptor:       desc,
		Restored:         report.Rebuilt,
		Incarnation:      inc,
		UnavailableFiles: append([]string(nil), report.Materialize.Unavailable...),
		SubstitutedFiles: append([]string(nil), report.Materialize.Substituted...),
		Materialize:      report.Materialize,
	}
}

// ResolveForJob leases the current folder only if it contains this job's work.
func (s *Service) ResolveForJob(ctx context.Context, person people.Person, projectID, sessionID, jobID string) (*Resolved, *wire.WorkerTask, error) {
	binding, task, err := s.bindingForJob(ctx, person, projectID, sessionID, jobID)
	if err != nil {
		return nil, nil, err
	}
	resolved, err := s.resolveLive(ctx, binding, "")
	return resolved, task, err
}

// jobWorkspaceKey names the workspace key of jobID's worker record when jobID
// works in its own folder.
func (s *Service) jobWorkspaceKey(projectID, jobID string) (string, *wire.WorkerTask, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" || s == nil || s.tasks == nil {
		return "", nil, &Fault{Kind: FaultNotFound, Message: "worker workspace not found"}
	}
	task, ok := s.tasks.Get(jobID)
	if !ok || task == nil {
		return "", nil, &Fault{Kind: FaultNotFound, Message: "worker workspace not found"}
	}
	if workerrecords.WorkspaceKindOf(task) != wire.WorkerWorkspaceKindOwnFolder {
		return "", nil, &Fault{Kind: FaultNotFound, Message: "worker workspace not found"}
	}
	return workeridentity.WorkspaceKey(projectID, task.WorkerRecordID, task.ID), task, nil
}

// DescriptorForJob inspects the current folder without leasing or rebuilding it.
// Shared, review and superseded jobs have no current private workspace.
func (s *Service) DescriptorForJob(ctx context.Context, person people.Person, projectID, sessionID, jobID string) (Descriptor, error) {
	binding, _, err := s.bindingForJob(ctx, person, projectID, sessionID, jobID)
	if err != nil {
		return Descriptor{}, err
	}
	return binding.descriptor, nil
}

func (s *Service) bindingForJob(ctx context.Context, person people.Person, projectID, sessionID, jobID string) (*laneBinding, *wire.WorkerTask, error) {
	jobID = strings.TrimSpace(jobID)
	bindings, err := s.familyBindings(ctx, person, projectID, sessionID)
	if err != nil {
		return nil, nil, &Fault{Kind: FaultUnavailable, Message: "worker workspace unavailable", Cause: err}
	}
	for i := range bindings {
		binding := &bindings[i]
		for j := range binding.members {
			if binding.members[j].ID == jobID {
				return binding, &binding.members[j], nil
			}
		}
	}
	return nil, nil, &Fault{Kind: FaultNotFound, Message: "worker workspace not found"}
}

func bindingForKey(bindings []laneBinding, workspaceKey string) *laneBinding {
	for i := range bindings {
		if bindings[i].descriptor.WorkspaceKey == workspaceKey {
			return &bindings[i]
		}
	}
	return nil
}

func mapBranchLeaseError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	switch {
	case errors.Is(err, workspace.ErrBranchVolumeUnavailable):
		return &Fault{Kind: FaultVolumeUnavailable, Message: "worker workspace volume is not connected", Cause: err}
	case errors.Is(err, worker.ErrWorkerBranchCleared):
		return &Fault{Kind: FaultCleared, Restorable: true, Message: "worker workspace was cleared to save space", Cause: err}
	case errors.Is(err, worker.ErrWorkerBranchGone):
		return &Fault{Kind: FaultGone, Message: "worker workspace is no longer available", Cause: err}
	default:
		return &Fault{Kind: FaultUnavailable, Message: "worker workspace is temporarily unavailable", Cause: err}
	}
}
