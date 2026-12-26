package workerlane

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
)

// Workspaces prepares and evicts workspace branches for a lane.
type Workspaces interface {
	CreateWorkerBranch(ctx context.Context, roots []projectroot.RootRef, activeRootID, viewID string) (*workspace.Binding, workspace.SandboxLayout, error)
	CreateStackedWorkerBranch(ctx context.Context, roots []projectroot.RootRef, activeRootID, viewID, parentCheckpointID string) (*workspace.Binding, workspace.SandboxLayout, error)
	EvictWorkerBranch(ctx context.Context, branchRoot string) error
}

var (
	// ErrHeld reports a lane that admits nothing until its hold clears.
	ErrHeld = errors.New("lane is held")
	// ErrNotPrepared reports a write round on a worker with no lane.
	ErrNotPrepared = errors.New("worker has no prepared lane")
	// ErrClosed reports a worker that was closed before its lane switched.
	ErrClosed = errors.New("worker is closed")
	// ErrWorkspaceMismatch reports a lane that holds unsettled work for
	// different folders than the requested round.
	ErrWorkspaceMismatch = errors.New("lane workspace does not match requested folders")
)

// WorkspaceMismatchError names the folder an unsettled lane belongs to when
// admission requests a different workspace, or reports unreadable lane folder
// metadata.
type WorkspaceMismatchError struct {
	LanePath      string
	LaneLabel     string
	RequestedPath string
	BaseResultID  string
	Err           error
}

func (e *WorkspaceMismatchError) Error() string {
	if e.Err != nil {
		if e.BaseResultID != "" {
			return fmt.Sprintf("result %q workspace folders unknown or unreadable: %v", e.BaseResultID, e.Err)
		}
		return fmt.Sprintf("lane %q workspace metadata unreadable: %v", e.LanePath, e.Err)
	}
	if e.BaseResultID != "" {
		return fmt.Sprintf("lane belongs to %q (builds on unlanded base result %q), requested workspace is %q", e.LanePath, e.BaseResultID, e.RequestedPath)
	}
	if e.RequestedPath != "" {
		return fmt.Sprintf("lane belongs to %q, requested workspace is %q", e.LanePath, e.RequestedPath)
	}
	return fmt.Sprintf("lane belongs to %q", e.LanePath)
}

func (e *WorkspaceMismatchError) Unwrap() error { return ErrWorkspaceMismatch }

// HoldError names the hold that refused admission.
type HoldError struct{ Reason HoldReason }

func (e *HoldError) Error() string { return "lane is held: " + string(e.Reason) }
func (e *HoldError) Unwrap() error { return ErrHeld }

// Binding is the workspace a round runs in. Root is empty for a read round.
type Binding struct {
	Root       string `json:"root,omitempty"`
	Generation int64  `json:"generation,omitempty"`
	Action     Action `json:"action"`
}

// Service keeps lanes. One worker's admissions run one at a time.
type Service struct {
	workspaces Workspaces
	records    *workerrecords.Store
	locks      sync.Map
	// afterBranchCreated is an optional test hook invoked after workspace
	// branch creation returns and before durable preparation is recorded.
	afterBranchCreated func(viewID, root string)
}

// New returns a lane service.
func New(workspaces Workspaces, records *workerrecords.Store) *Service {
	return &Service{workspaces: workspaces, records: records}
}

// lock serializes one worker's lane operations.
func (s *Service) lock(workerID string) func() {
	mu, _ := s.locks.LoadOrStore(workerID, &sync.Mutex{})
	m := mu.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}

// Request is one admission.
type Request struct {
	Actor        workerrecords.Actor
	Op           workerrecords.Op
	WorkerID     string
	Facts        Facts
	Roots        []projectroot.RootRef
	ActiveRootID string
}

// Admit selects and readies the workspace for a worker's next round.
func (s *Service) Admit(ctx context.Context, req Request) (Binding, error) {
	unlock := s.lock(req.WorkerID)
	defer unlock()
	if closed, err := s.isClosed(ctx, req.Actor, req.WorkerID); err != nil {
		return Binding{}, err
	} else if closed {
		return Binding{}, ErrClosed
	}
	sel := Select(req.Facts)
	switch sel.Action {
	case ActionHold:
		return Binding{}, &HoldError{Reason: sel.Hold}
	case ActionSource:
		return Binding{Action: sel.Action}, nil
	case ActionSubject:
		// A review runs in the folders of its subject; an existing view in
		// those same folders is kept across rounds.
		targetRoots := req.Roots
		if len(req.Roots) > 0 && sel.FromCheckpoint != "" {
			subjectRoots, _, err := s.resolveSubjectCheckpointRoots(ctx, sel.FromCheckpoint)
			if err != nil {
				return Binding{}, err
			}
			targetRoots = subjectRoots
		}
		current, ok, err := s.current(ctx, req.Actor, req.WorkerID)
		if err != nil {
			return Binding{}, err
		}
		if ok {
			matched, _, err := LaneMatchesRoots(current.Root, targetRoots)
			if err != nil {
				return Binding{}, workspaceMismatchForReadErr(current.Root, targetRoots, err)
			}
			if matched {
				current.Action = ActionSubject
				return current, nil
			}
		}
		// The view follows the subject, never one of the reviewer's results.
		req.Facts.LastResultID = ""
		return s.switchLane(ctx, req, sel)
	case ActionKeep:
		current, ok, err := s.current(ctx, req.Actor, req.WorkerID)
		if err != nil {
			return Binding{}, err
		}
		if !ok {
			return Binding{}, ErrNotPrepared
		}
		matched, laneRoots, err := LaneMatchesRoots(current.Root, req.Roots)
		if err != nil {
			return Binding{}, workspaceMismatchForReadErr(current.Root, req.Roots, err)
		}
		if !matched {
			if !req.Facts.HoldsOpenWork() {
				req.Facts.LastResultID = ""
				return s.switchLane(ctx, req, Selection{Action: ActionRefresh})
			}
			return Binding{}, workspaceMismatchForFacts(laneRoots, req.Roots, req.Facts)
		}
		current.Action = ActionKeep
		return current, nil
	case ActionPrepare, ActionRefresh, ActionReset:
		return s.switchLane(ctx, req, sel)
	}
	return s.switchLane(ctx, req, sel)
}

// RefreshIdle prepares a fresh lane view after a landing while the worker has
// no unsettled round. Closing the worker before or during preparation leaves
// its recorded binding untouched.
func (s *Service) RefreshIdle(ctx context.Context, req Request) (Binding, bool, error) {
	unlock := s.lock(req.WorkerID)
	defer unlock()
	if closed, err := s.isClosed(ctx, req.Actor, req.WorkerID); err != nil || closed {
		return Binding{}, false, err
	}
	rounds, err := s.records.Rounds(ctx, req.Actor, req.WorkerID)
	if err != nil {
		return Binding{}, false, err
	}
	for _, r := range rounds {
		if r.SettledAt == "" {
			return Binding{}, false, nil
		}
	}
	sel := Select(req.Facts)
	if sel.Action != ActionRefresh {
		return Binding{}, false, nil
	}
	b, err := s.switchLane(ctx, req, sel)
	if errors.Is(err, ErrClosed) {
		return Binding{}, false, nil
	}
	return b, err == nil, err
}

func (s *Service) isClosed(ctx context.Context, actor workerrecords.Actor, workerID string) (bool, error) {
	w, err := s.records.Worker(ctx, actor, workerID)
	if err != nil {
		return false, err
	}
	return w.ClosedAt != "", nil
}

// switchLane prepares the next generation and records it only when
// preparation succeeds. The earlier generation is then offered to retention,
// which keeps any checkpoint still referenced.
func (s *Service) switchLane(ctx context.Context, req Request, sel Selection) (Binding, error) {
	latest, hadLane, err := s.records.LatestPreparation(ctx, req.Actor, req.WorkerID)
	if err != nil {
		return Binding{}, err
	}
	previous := Binding{Root: latest.PreparationRef, Generation: latest.BindingGeneration}
	// A replay after the switch committed returns that switch instead of
	// preparing an orphan view.
	source := req.Facts.LastResultID
	prepBaseResultID := ""
	if sel.FromCheckpoint != "" && req.Facts.HasUnlandedBase() {
		prepBaseResultID = req.Facts.BaseResultID
	}
	if hadLane && source != "" && latest.SourceResultID == source && latest.BaseResultID == prepBaseResultID {
		previous.Action = sel.Action
		return previous, nil
	}
	targetRoots := req.Roots
	targetActiveRootID := req.ActiveRootID
	if sel.FromCheckpoint != "" && len(req.Roots) > 0 {
		if sel.Action == ActionSubject {
			subjectRoots, _, err := s.resolveSubjectCheckpointRoots(ctx, sel.FromCheckpoint)
			if err != nil {
				return Binding{}, err
			}
			targetRoots = subjectRoots
			targetActiveRootID = primaryRootID(subjectRoots)
		} else if err := s.verifyCheckpointMatchesRoots(ctx, sel.FromCheckpoint, req.Facts.BaseResultID, req.Roots); err != nil {
			return Binding{}, err
		}
	}
	generation := previous.Generation + 1
	viewID := laneViewID(req.WorkerID, generation)
	releasePrep, err := workspace.AcquireBranchPreparation(ctx, viewID)
	if err != nil {
		return Binding{}, fmt.Errorf("prepare lane generation %d: %w", generation, err)
	}
	defer releasePrep()
	var binding *workspace.Binding
	if sel.FromCheckpoint != "" {
		binding, _, err = s.workspaces.CreateStackedWorkerBranch(ctx, targetRoots, targetActiveRootID, viewID, sel.FromCheckpoint)
	} else {
		binding, _, err = s.workspaces.CreateWorkerBranch(ctx, targetRoots, targetActiveRootID, viewID)
	}
	if err != nil {
		return Binding{}, fmt.Errorf("prepare lane generation %d: %w", generation, err)
	}
	if binding == nil || strings.TrimSpace(binding.Root) == "" {
		return Binding{}, fmt.Errorf("prepare lane generation %d: no branch root", generation)
	}
	if s.afterBranchCreated != nil {
		s.afterBranchCreated(viewID, binding.Root)
	}
	if closed, err := s.isClosed(ctx, req.Actor, req.WorkerID); err != nil {
		_ = s.workspaces.EvictWorkerBranch(context.WithoutCancel(ctx), binding.Root)
		return Binding{}, err
	} else if closed {
		_ = s.workspaces.EvictWorkerBranch(context.WithoutCancel(ctx), binding.Root)
		return Binding{}, ErrClosed
	}
	if _, err := s.records.RecordPreparation(ctx, req.Actor, req.Op, req.WorkerID, workerrecords.Preparation{
		SourceResultID: source, BaseResultID: prepBaseResultID, PreparationRef: binding.Root, BindingGeneration: generation,
	}); err != nil {
		return Binding{}, err
	}
	if hadLane && previous.Root != "" && previous.Root != binding.Root {
		// Retention refuses a branch that holds the only copy of a result
		// or unsettled work; the lane has already moved on either way.
		_ = s.workspaces.EvictWorkerBranch(context.WithoutCancel(ctx), previous.Root)
	}
	return Binding{Root: binding.Root, Generation: generation, Action: sel.Action}, nil
}

// current reads the worker's recorded lane binding.
func (s *Service) current(ctx context.Context, actor workerrecords.Actor, workerID string) (Binding, bool, error) {
	prep, ok, err := s.records.LatestPreparation(ctx, actor, workerID)
	if err != nil || !ok {
		return Binding{}, false, err
	}
	return Binding{Root: prep.PreparationRef, Generation: prep.BindingGeneration}, true, nil
}

func laneViewID(workerID string, generation int64) string {
	return strings.TrimSpace(workerID) + "." + strconv.FormatInt(generation, 10)
}

// CheckNextRoundWorkspace verifies that a worker's existing lane can accept a
// write round in requested folders without losing open work or silently
// reusing a damaged lane record.
func (s *Service) CheckNextRoundWorkspace(
	ctx context.Context,
	state LaneState,
	checkpoints Checkpoints,
	actor workerrecords.Actor,
	workerID string,
	requested []projectroot.RootRef,
) error {
	if len(requested) == 0 {
		return nil
	}
	current, ok, err := s.current(ctx, actor, workerID)
	if err != nil || !ok || strings.TrimSpace(current.Root) == "" {
		return err
	}
	matched, laneRoots, err := LaneMatchesRoots(current.Root, requested)
	if err != nil {
		return workspaceMismatchForReadErr(current.Root, requested, err)
	}
	if matched {
		return nil
	}
	facts, err := s.FactsFor(ctx, state, checkpoints, actor, workerID, Assignment{Write: true})
	if err != nil {
		return err
	}
	if !facts.HoldsOpenWork() {
		return nil
	}
	return workspaceMismatchForFacts(laneRoots, requested, facts)
}

// CheckResultWorkspace verifies that the job producing a base result belongs
// to the same workspace folders as requested. Unknown or unreadable folder
// metadata is refused rather than treated as a match.
func (s *Service) CheckResultWorkspace(
	ctx context.Context,
	jobID, resultID string,
	requested []projectroot.RootRef,
) error {
	if len(requested) == 0 || strings.TrimSpace(jobID) == "" {
		return nil
	}
	src, ok, err := s.records.JobFolderSource(ctx, jobID)
	if err != nil {
		return err
	}
	resID := strings.TrimSpace(resultID)
	if resID == "" {
		resID = strings.TrimSpace(src.ResultID)
	}
	if !ok {
		return workspaceMismatchForCheckpointErr(resID, requested, fmt.Errorf("job %q not found", jobID))
	}
	cpRoots, rErr := resolveFolderSource(src)
	if rErr != nil {
		return workspaceMismatchForCheckpointErr(resID, requested, rErr)
	}
	matched, _, _ := SameRootSet(cpRoots, requested)
	if !matched {
		return workspaceMismatchForCheckpoint(resID, cpRoots, requested)
	}
	return nil
}

func (s *Service) verifyCheckpointMatchesRoots(
	ctx context.Context,
	checkpointID, fallbackResultID string,
	requested []projectroot.RootRef,
) error {
	src, ok, err := s.records.CheckpointFolderSource(ctx, checkpointID)
	if err != nil {
		return err
	}
	resID := strings.TrimSpace(src.ResultID)
	if resID == "" {
		resID = strings.TrimSpace(fallbackResultID)
	}
	if !ok {
		return workspaceMismatchForCheckpointErr(resID, requested, fmt.Errorf("checkpoint %q folders are unknown", checkpointID))
	}
	cpRoots, rErr := resolveFolderSource(src)
	if rErr != nil {
		return workspaceMismatchForCheckpointErr(resID, requested, rErr)
	}
	matched, _, _ := SameRootSet(cpRoots, requested)
	if !matched {
		return workspaceMismatchForCheckpoint(resID, cpRoots, requested)
	}
	return nil
}

func (s *Service) resolveSubjectCheckpointRoots(
	ctx context.Context,
	checkpointID string,
) ([]projectroot.RootRef, string, error) {
	src, ok, err := s.records.CheckpointFolderSource(ctx, checkpointID)
	if err != nil {
		return nil, "", err
	}
	if !ok {
		return nil, "", fmt.Errorf("review subject checkpoint %q workspace folders are unknown", checkpointID)
	}
	cpRoots, rErr := resolveFolderSource(src)
	if rErr != nil {
		return nil, src.ResultID, fmt.Errorf("review subject %q workspace folders unavailable: %w", src.ResultID, rErr)
	}
	if err := verifyRootsExist(cpRoots); err != nil {
		return nil, src.ResultID, fmt.Errorf("review subject %q workspace folders gone: %w", src.ResultID, err)
	}
	return cpRoots, src.ResultID, nil
}
