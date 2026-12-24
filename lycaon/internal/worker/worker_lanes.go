package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerLanes runs a worker round's write job in the worker's lane: one
// branch per worker kept across rounds, refreshed after a landing and reset
// after a rejection. A reviewer's lane is a view of its sealed subject, kept
// across its rounds. A job that runs no worker round keeps its own branch.
type WorkerLanes struct {
	Lanes   *workerlane.Service
	Records *workerrecords.Store
	State   workerlane.LaneState
	// Checkpoints confirms a result can still be reconstructed before a lane
	// is prepared from it.
	Checkpoints CheckpointVerifier
	// branches finds the checkpoint of a result that has none recorded. The
	// service the lanes are given to is the one that holds their branches.
	branches *BranchService
}

// CheckpointVerifier confirms a checkpoint can still be reconstructed.
type CheckpointVerifier interface {
	VerifyCheckpointReconstructible(ctx context.Context, checkpointID string) (checkpoint.Manifest, error)
}

// laneCheckpoints reads the checkpoints lanes start from.
type laneCheckpoints struct {
	CheckpointVerifier
	*BranchService
}

func (c laneCheckpoints) verified(ctx context.Context, checkpointID string) (string, error) {
	if checkpointID == "" {
		return "", nil
	}
	if c.CheckpointVerifier == nil {
		return "", errors.New("no checkpoint store")
	}
	if _, err := c.VerifyCheckpointReconstructible(ctx, checkpointID); err != nil {
		return "", err
	}
	return checkpointID, nil
}

// ErrStackedBaseUnavailable refuses a stacked worker whose base result
// cannot be named or reconstructed.
var ErrStackedBaseUnavailable = errors.New("stacked base result is unavailable")

func (l *WorkerLanes) round(ctx context.Context, jobID string) (workerrecords.Round, bool, error) {
	if l == nil || l.Records == nil || l.Lanes == nil {
		return workerrecords.Round{}, false, nil
	}
	return l.Records.RoundByJob(ctx, jobID)
}

// Prepare readies the lane a round's job runs in. ok is false for a job that
// runs no worker round.
func (l *WorkerLanes) Prepare(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef) (string, bool, error) {
	round, ok, err := l.round(ctx, task.ID)
	if err != nil || !ok {
		return "", false, err
	}
	actor := workerrecords.Actor{SessionID: task.ParentSessionID, Role: workerrecords.RoleCoordinator, PrincipalID: task.ParentSessionID}
	checkpoints := laneCheckpoints{l.Checkpoints, l.branches}
	assignment := assignmentFor(checkpoints, task, round, roots)
	facts, err := l.Lanes.FactsFor(ctx, l.State, checkpoints, actor, round.WorkerID, assignment)
	if err != nil {
		return "", true, err
	}
	binding, err := l.Lanes.Admit(ctx, workerlane.Request{
		Actor: actor, Op: workerrecords.Op{ID: "lane:" + task.ID}, WorkerID: round.WorkerID, Facts: facts,
		Roots: roots, ActiveRootID: strings.TrimSpace(task.WorkspaceRootID),
	})
	if err != nil {
		return "", true, err
	}
	return binding.Root, true, nil
}

// Refresh prepares a fresh lane view after a landing while the worker has no
// unsettled round. ok is false when the job ran no write round or the worker
// is already running another round.
func (l *WorkerLanes) Refresh(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef) (bool, error) {
	if task == nil || !task.EffectiveScope().IsWrite() {
		return false, nil
	}
	round, ok, err := l.round(ctx, task.ID)
	if err != nil || !ok {
		return false, err
	}
	if _, reviewer := round.Subject(); reviewer {
		return false, nil
	}
	actor := workerrecords.Actor{SessionID: task.ParentSessionID, Role: workerrecords.RoleCoordinator, PrincipalID: task.ParentSessionID}
	if _, hasLane, err := l.Records.LatestPreparation(ctx, actor, round.WorkerID); err != nil || !hasLane {
		return false, err
	}
	facts, err := l.Lanes.FactsFor(ctx, l.State, laneCheckpoints{l.Checkpoints, l.branches}, actor, round.WorkerID, workerlane.Assignment{Write: true})
	if err != nil {
		return false, err
	}
	_, refreshed, err := l.Lanes.RefreshIdle(ctx, workerlane.Request{
		Actor: actor, Op: workerrecords.Op{ID: "refresh:" + task.ID}, WorkerID: round.WorkerID, Facts: facts,
		Roots: roots, ActiveRootID: strings.TrimSpace(task.WorkspaceRootID),
	})
	return refreshed, err
}

// Holds reports whether a job's workspace is its worker's lane, which
// outlives the job: completion, failure and cancellation leave it in place.
func (l *WorkerLanes) Holds(ctx context.Context, task *api.WorkerTask) bool {
	if task == nil {
		return false
	}
	round, ok, err := l.round(ctx, task.ID)
	if err != nil || !ok {
		return false
	}
	_, reviewer := round.Subject()
	return task.EffectiveScope().IsWrite() || reviewer
}

// Reviews reports whether a read job reviews a sealed result, and so runs in
// a view of it rather than in current source.
func (l *WorkerLanes) Reviews(ctx context.Context, task *api.WorkerTask) bool {
	if task == nil || task.EffectiveScope().IsWrite() {
		return false
	}
	round, ok, err := l.round(ctx, task.ID)
	if err != nil || !ok {
		return false
	}
	_, reviewer := round.Subject()
	return reviewer
}

// assignmentFor is a round's lane assignment: a reviewer reads its sealed
// subject; a stacked write task starts on its base job's result.
func assignmentFor(checkpoints laneCheckpoints, task *api.WorkerTask, round workerrecords.Round, roots []projectroot.RootRef) workerlane.Assignment {
	if subject, ok := round.Subject(); ok {
		return workerlane.Assignment{Reviewer: true, SubjectResultID: subject.ResultID}
	}
	return workerlane.Assignment{Write: true, Base: func(ctx context.Context) (string, error) {
		checkpointID, err := checkpoints.stackedParentCheckpoint(ctx, task, roots)
		if err == nil {
			checkpointID, err = checkpoints.verified(ctx, checkpointID)
		}
		if err != nil {
			return "", fmt.Errorf("%w: %w", ErrStackedBaseUnavailable, err)
		}
		return checkpointID, nil
	}}
}
