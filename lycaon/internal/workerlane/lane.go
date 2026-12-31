package workerlane

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

// Workspaces prepares lane branches and discards unpublished attempts.
type Workspaces interface {
	BranchCreator
	CheckFolder(context.Context, string) error
	DestroyWorkerWorkspace(ctx context.Context, binding *workspace.Binding) error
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
// metadata. LaneRoot is empty when the request only adds RequestedPath to the
// lane's folders.
type WorkspaceMismatchError struct {
	LaneRoot      projectroot.RootRef
	RequestedPath string
	BaseResultID  string
	Err           error
}

func (e *WorkspaceMismatchError) Error() string {
	if e.Err != nil {
		if e.BaseResultID != "" {
			return fmt.Sprintf("result %q workspace folders unknown or unreadable: %v", e.BaseResultID, e.Err)
		}
		return fmt.Sprintf("lane %q workspace metadata unreadable: %v", e.LaneRoot.Path, e.Err)
	}
	if e.LaneRoot.Path == "" {
		return fmt.Sprintf("lane was prepared without %q", e.RequestedPath)
	}
	if e.BaseResultID != "" {
		return fmt.Sprintf("lane belongs to %q (builds on unlanded base result %q), requested workspace is %q", e.LaneRoot.Path, e.BaseResultID, e.RequestedPath)
	}
	if e.RequestedPath != "" {
		return fmt.Sprintf("lane belongs to %q, requested workspace is %q", e.LaneRoot.Path, e.RequestedPath)
	}
	return fmt.Sprintf("lane belongs to %q", e.LaneRoot.Path)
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

// SourceSnapshotter captures one consistent indexed trunk snapshot before a
// lane branch is created or refreshed from trunk.
type SourceSnapshotter func(ctx context.Context, projectID string) (*workspacebaseline.SourceSnapshot, error)

// Service keeps lanes. One worker's admissions run one at a time.
type Service struct {
	workspaces  Workspaces
	records     *workerrecords.Store
	jobs        workerrecords.Jobs
	snapshotter SourceSnapshotter
	locks       sync.Map
	// afterBranchCreated is an optional test hook invoked after workspace
	// branch creation returns and before durable preparation is recorded.
	afterBranchCreated func(viewID, root string)
}

// New returns a lane service.
func New(workspaces Workspaces, records *workerrecords.Store) *Service {
	if workspaces == nil || (reflect.ValueOf(workspaces).Kind() == reflect.Pointer && reflect.ValueOf(workspaces).IsNil()) {
		panic("workerlane: New requires workspaces")
	}
	return &Service{workspaces: workspaces, records: records, jobs: workerrecords.JobsOf(records)}
}

// SetSnapshotter installs the trunk source-snapshot provider invoked before
// creating or refreshing a trunk-based lane branch.
func (s *Service) SetSnapshotter(fn SourceSnapshotter) {
	if s == nil {
		return
	}
	s.snapshotter = fn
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
	ProjectID    string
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
			subjectRoots, err := s.resolveSubjectCheckpointRoots(ctx, sel.FromCheckpoint)
			if err != nil {
				return Binding{}, err
			}
			targetRoots = subjectRoots
		}
		current, ok, err := s.current(ctx, req.Actor, req.WorkerID)
		if err != nil {
			return Binding{}, err
		}
		if ok && !req.Facts.lost(current) {
			matched, _, err := LaneMatchesRoots(current.PreparationRef, targetRoots)
			if err != nil {
				return Binding{}, workspaceMismatchForReadErr(current.PreparationRef, targetRoots, err)
			}
			if matched {
				return Binding{Root: current.PreparationRef, Generation: current.BindingGeneration, Action: ActionSubject}, nil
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
		if !ok || req.Facts.lost(current) {
			return Binding{}, ErrNotPrepared
		}
		matched, laneRoots, err := LaneMatchesRoots(current.PreparationRef, req.Roots)
		if err != nil {
			return Binding{}, workspaceMismatchForReadErr(current.PreparationRef, req.Roots, err)
		}
		if !matched {
			if !req.Facts.HoldsOpenWork() {
				req.Facts.LastResultID = ""
				return s.switchLane(ctx, req, Selection{Action: ActionRefresh})
			}
			return Binding{}, workspaceMismatchForFacts(laneRoots, req.Roots, req.Facts)
		}
		return Binding{Root: current.PreparationRef, Generation: current.BindingGeneration, Action: ActionKeep}, nil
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
// preparation succeeds. The prior record keeps its address until
// reconciliation verifies release, even across a crash after publication.
func (s *Service) switchLane(ctx context.Context, req Request, sel Selection) (Binding, error) {
	latest, ok, err := s.current(ctx, req.Actor, req.WorkerID)
	if err != nil {
		return Binding{}, err
	}
	prepBaseResultID := ""
	if sel.FromCheckpoint != "" && req.Facts.HasUnlandedBase() {
		prepBaseResultID = req.Facts.BaseResultID
	}
	targetRoots := req.Roots
	targetActiveRootID := req.ActiveRootID
	if sel.FromCheckpoint != "" && len(req.Roots) > 0 {
		if sel.Action == ActionSubject {
			subjectRoots, err := s.resolveSubjectCheckpointRoots(ctx, sel.FromCheckpoint)
			if err != nil {
				return Binding{}, err
			}
			targetRoots = subjectRoots
			targetActiveRootID = primaryRootID(subjectRoots)
		} else if err := s.verifyCheckpointMatchesRoots(ctx, sel.FromCheckpoint, req.Facts.BaseResultID, req.Roots); err != nil {
			return Binding{}, err
		}
	}
	if ok && latest.BindingGeneration != req.Facts.Generation {
		// Another switch won. Its lane serves when it is for the same folders.
		matched, priorRoots, err := LaneMatchesRoots(latest.PreparationRef, targetRoots)
		if err != nil {
			return Binding{}, workspaceMismatchForReadErr(latest.PreparationRef, targetRoots, err)
		}
		if matched {
			return Binding{Root: latest.PreparationRef, Generation: latest.BindingGeneration, Action: sel.Action}, nil
		}
		if req.Facts.HoldsOpenWork() {
			return Binding{}, workspaceMismatchForFacts(priorRoots, targetRoots, req.Facts)
		}
	}
	generation := latest.BindingGeneration + 1
	// A generation advances at commit. A failed attempt must never name
	// the next one's files, even when its view remains in custody.
	prep := Preparation{
		ViewID: uuid.NewString(), ProjectID: req.ProjectID, Roots: targetRoots,
		ActiveRootID: targetActiveRootID, Checkpoint: sel.FromCheckpoint, Snapshot: s.snapshotter,
	}
	discard := func(ctx context.Context, binding *workspace.Binding) error {
		return s.workspaces.DestroyWorkerWorkspace(ctx, binding)
	}
	var root string
	err = prep.Publish(ctx, s.workspaces, discard, func(binding *workspace.Binding, _ workspace.SandboxLayout, _ *workspacebaseline.SourceSnapshot) error {
		root = binding.Root
		if s.afterBranchCreated != nil {
			s.afterBranchCreated(prep.ViewID, root)
		}
		if closed, err := s.isClosed(ctx, req.Actor, req.WorkerID); err != nil {
			return errors.Join(err, discard(context.WithoutCancel(ctx), binding))
		} else if closed {
			return errors.Join(ErrClosed, discard(context.WithoutCancel(ctx), binding))
		}
		_, err := s.records.RecordPreparation(ctx, req.Actor, req.Op, req.WorkerID, workerrecords.Preparation{
			SourceResultID: req.Facts.LastResultID, BaseResultID: prepBaseResultID, PreparationRef: root, BindingGeneration: generation,
			StartLeftOut: req.Facts.StartLeftOut,
		})
		return err
	})
	if err != nil {
		return Binding{}, fmt.Errorf("prepare lane generation %d: %w", generation, err)
	}
	return Binding{Root: root, Generation: generation, Action: sel.Action}, nil
}

// lost reports a lane whose tree the facts found gone. A lane recorded since
// they were read is not.
func (f Facts) lost(lane workerrecords.PreparationRecord) bool {
	return f.LaneLost && lane.BindingGeneration == f.Generation
}

// current checks the folder before handing out a recorded preparation.
// Replace only the generation we observed. When another switch won,
// validate its folder before handing it out, even when both lack a result.
func (s *Service) current(ctx context.Context, actor workerrecords.Actor, workerID string) (workerrecords.PreparationRecord, bool, error) {
	prep, ok, err := s.records.LatestPreparation(ctx, actor, workerID)
	if err != nil || !ok {
		return workerrecords.PreparationRecord{}, false, err
	}
	if prep.PreparationRef == "" {
		return workerrecords.PreparationRecord{}, false, fmt.Errorf("worker %s has an empty folder record", workerID)
	}
	if err := s.workspaces.CheckFolder(ctx, prep.PreparationRef); err != nil {
		return workerrecords.PreparationRecord{}, false, err
	}
	return prep, true, nil
}

// CheckNextRoundWorkspace verifies that a worker's existing lane can accept a
// write round in requested folders without losing open work or silently
// reusing a damaged lane record.
func (s *Service) CheckNextRoundWorkspace(
	ctx context.Context,
	state LaneState,
	lineage *resultlineage.Lineage,
	checkpoints Checkpoints,
	actor workerrecords.Actor,
	workerID string,
	requested []projectroot.RootRef,
) error {
	if len(requested) == 0 {
		return nil
	}
	current, ok, err := s.current(ctx, actor, workerID)
	if err != nil || !ok || strings.TrimSpace(current.PreparationRef) == "" {
		return err
	}
	matched, laneRoots, err := LaneMatchesRoots(current.PreparationRef, requested)
	if err != nil {
		return workspaceMismatchForReadErr(current.PreparationRef, requested, err)
	}
	if matched {
		return nil
	}
	facts, err := s.FactsFor(ctx, state, lineage, checkpoints, actor, workerID, Assignment{Write: true})
	if err != nil {
		return err
	}
	if !facts.HoldsOpenWork() {
		return nil
	}
	return workspaceMismatchForFacts(laneRoots, requested, facts)
}

// CheckResultWorkspace verifies that the folders of the job producing a base
// result are among the requested ones. A folder attached since then takes
// nothing from the result. Unknown or unreadable folder
// metadata is refused rather than treated as a match.
func (s *Service) CheckResultWorkspace(
	ctx context.Context,
	jobID, resultID string,
	requested []projectroot.RootRef,
) error {
	if len(requested) == 0 || strings.TrimSpace(jobID) == "" {
		return nil
	}
	src, ok, err := s.jobs.JobFolderSource(ctx, jobID)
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
	matched, changed, _ := SameRootSet(cpRoots, requested)
	if !matched && changed.ID != "" {
		return workspaceMismatchForCheckpoint(resID, cpRoots, requested)
	}
	return nil
}

func (s *Service) verifyCheckpointMatchesRoots(
	ctx context.Context,
	checkpointID, fallbackResultID string,
	requested []projectroot.RootRef,
) error {
	src, ok, err := s.jobs.CheckpointFolderSource(ctx, checkpointID)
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
) ([]projectroot.RootRef, error) {
	src, ok, err := s.jobs.CheckpointFolderSource(ctx, checkpointID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("review subject checkpoint %q workspace folders are unknown", checkpointID)
	}
	cpRoots, rErr := resolveFolderSource(src)
	if rErr != nil {
		return nil, fmt.Errorf("review subject %q workspace folders unavailable: %w", src.ResultID, rErr)
	}
	if _, err := CheckFolders(cpRoots); err != nil {
		return nil, fmt.Errorf("review subject %q workspace folders unavailable: %w", src.ResultID, err)
	}
	return cpRoots, nil
}
