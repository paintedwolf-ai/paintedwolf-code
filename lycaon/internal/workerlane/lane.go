package workerlane

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

// Workspaces prepares and evicts workspace branches for a lane.
type Workspaces interface {
	BranchCreator
	EvictWorkerBranch(ctx context.Context, branchRoot string) error
}

var (
	// ErrHeld reports a lane that admits nothing until its hold clears.
	ErrHeld = errors.New("lane is held")
	// ErrNotPrepared reports a write round on a worker with no lane.
	ErrNotPrepared = errors.New("worker has no prepared lane")
	// ErrClosed reports a worker that was closed before its lane switched.
	ErrClosed = errors.New("worker is closed")
)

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
	snapshotter SourceSnapshotter
	locks       sync.Map
	// afterBranchCreated is an optional test hook invoked after workspace
	// branch creation returns and before durable preparation is recorded.
	afterBranchCreated func(viewID, root string)
}

// New returns a lane service.
func New(workspaces Workspaces, records *workerrecords.Store) *Service {
	return &Service{workspaces: workspaces, records: records}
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
		// The subject is sealed: a reviewer's view, once prepared, is kept.
		current, ok, err := s.current(ctx, req.Actor, req.WorkerID)
		if err != nil {
			return Binding{}, err
		}
		if ok {
			current.Action = ActionSubject
			return current, nil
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
	if hadLane && source != "" && latest.SourceResultID == source {
		previous.Action = sel.Action
		return previous, nil
	}
	generation := previous.Generation + 1
	// A generation advances at commit. A failed attempt must never name
	// the next one's files, even when its view remains in custody.
	prep := Preparation{
		ViewID: uuid.NewString(), ProjectID: req.ProjectID, Roots: req.Roots,
		ActiveRootID: req.ActiveRootID, Checkpoint: sel.FromCheckpoint, Snapshot: s.snapshotter,
	}
	discard := func(ctx context.Context, binding *workspace.Binding) error {
		return s.workspaces.EvictWorkerBranch(ctx, binding.Root)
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
			SourceResultID: source, PreparationRef: root, BindingGeneration: generation,
		})
		return err
	})
	if err != nil {
		return Binding{}, fmt.Errorf("prepare lane generation %d: %w", generation, err)
	}
	if hadLane && previous.Root != "" && previous.Root != root {
		// The old preparation no longer holds this folder, but an earlier
		// job can still need it even when there is no checkpoint journal.
		refs, err := s.records.ReferencedBranchNames(ctx)
		if _, held := refs[filepath.Base(previous.Root)]; err == nil && !held {
			_ = s.workspaces.EvictWorkerBranch(context.WithoutCancel(ctx), previous.Root)
		}
	}
	return Binding{Root: root, Generation: generation, Action: sel.Action}, nil
}

// current reads the worker's recorded lane binding.
func (s *Service) current(ctx context.Context, actor workerrecords.Actor, workerID string) (Binding, bool, error) {
	prep, ok, err := s.records.LatestPreparation(ctx, actor, workerID)
	if err != nil || !ok {
		return Binding{}, false, err
	}
	return Binding{Root: prep.PreparationRef, Generation: prep.BindingGeneration}, true, nil
}
