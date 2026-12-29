package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"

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
	// Checkpoints confirms a stacked worker's base result can still be
	// reconstructed before its first lane is prepared from it.
	Checkpoints workerlane.Checkpoints
}

// ErrStackedBaseUnavailable refuses a stacked worker whose base result
// cannot be named or reconstructed.
var ErrStackedBaseUnavailable = errors.New("stacked base result is unavailable")

// laneRound selects the record that owns a folder. A read without a
// subject runs on the project. A failed lookup cannot make that choice.
func (l *WorkerLanes) laneRound(ctx context.Context, task *api.WorkerTask) (*workerrecords.Round, error) {
	if task == nil {
		return nil, nil
	}
	if l == nil || l.Records == nil || l.Lanes == nil {
		if task.ReviewOf != "" || task.WorkerRecordID != "" {
			return nil, fmt.Errorf("worker lane unavailable for %s", task.ID)
		}
		return nil, nil
	}
	round, ok, err := l.Records.RoundByJob(ctx, task.ID)
	if err != nil {
		return nil, err
	}
	if !ok {
		if task.WorkerRecordID != "" || task.ReviewOf != "" {
			return nil, fmt.Errorf("missing worker round for %s", task.ID)
		}
		return nil, nil
	}
	subject, review, err := round.Subject()
	if err != nil {
		return nil, err
	}
	if task.ReviewOf != "" && task.ReviewOf != subject.ResultID {
		return nil, fmt.Errorf("review subject changed for %s", task.ID)
	}
	if !review && !task.EffectiveScope().IsWrite() {
		return nil, nil
	}
	return &round, nil
}

func (l *WorkerLanes) prepare(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, round workerrecords.Round) (string, error) {
	actor := workerrecords.Actor{SessionID: task.ParentSessionID, Role: workerrecords.RoleCoordinator, PrincipalID: task.ParentSessionID}
	assignment, err := l.assignment(ctx, task, round)
	if err != nil {
		return "", err
	}
	facts, err := l.Lanes.FactsFor(ctx, l.State, l.Checkpoints, actor, round.WorkerID, assignment)
	if err != nil {
		return "", err
	}
	binding, err := l.Lanes.Admit(ctx, workerlane.Request{
		Actor: actor, Op: workerrecords.Op{ID: "lane:" + task.ID}, ProjectID: task.ProjectID, WorkerID: round.WorkerID, Facts: facts,
		Roots: roots, ActiveRootID: strings.TrimSpace(task.WorkspaceRootID),
	})
	if err != nil {
		return "", err
	}
	return binding.Root, nil
}

// Refresh prepares a fresh lane view after a landing while the worker has no
// unsettled round. ok is false when the job ran no write round or the worker
// is already running another round.
func (l *WorkerLanes) Refresh(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef) (bool, error) {
	if task == nil || !task.EffectiveScope().IsWrite() {
		return false, nil
	}
	round, err := l.laneRound(ctx, task)
	if err != nil || round == nil {
		return false, err
	}
	if _, reviewer, err := round.Subject(); err != nil || reviewer {
		return false, err
	}
	actor := workerrecords.Actor{SessionID: task.ParentSessionID, Role: workerrecords.RoleCoordinator, PrincipalID: task.ParentSessionID}
	facts, err := l.Lanes.FactsFor(ctx, l.State, l.Checkpoints, actor, round.WorkerID, workerlane.Assignment{Write: true})
	if err != nil {
		return false, err
	}
	_, refreshed, err := l.Lanes.RefreshIdle(ctx, workerlane.Request{
		Actor: actor, Op: workerrecords.Op{ID: "refresh:" + task.ID}, ProjectID: task.ProjectID, WorkerID: round.WorkerID, Facts: facts,
		Roots: roots, ActiveRootID: strings.TrimSpace(task.WorkspaceRootID),
	})
	return refreshed, err
}

// Holds reports whether a job's workspace is its worker's lane, which
// outlives the job: completion, failure and cancellation leave it in place.
func (l *WorkerLanes) Holds(ctx context.Context, task *api.WorkerTask) (bool, error) {
	round, err := l.laneRound(ctx, task)
	return round != nil, err
}

// assignment is a round's lane assignment: a reviewer reads its sealed
// subject; a stacked write task starts on its base job's settled result.
func (l *WorkerLanes) assignment(ctx context.Context, task *api.WorkerTask, round workerrecords.Round) (workerlane.Assignment, error) {
	if subject, ok, err := round.Subject(); err != nil {
		return workerlane.Assignment{}, err
	} else if ok {
		return workerlane.Assignment{Reviewer: true, SubjectResultID: subject.ResultID}, nil
	}
	a := workerlane.Assignment{Write: true}
	baseJob := strings.TrimSpace(task.EffectiveScope().BaseOverlayID)
	if baseJob == "" {
		return a, nil
	}
	names, ok, err := l.Records.NamesByJob(ctx, baseJob)
	if err != nil {
		return a, err
	}
	if !ok || names.Handle == "" {
		return a, fmt.Errorf("%w: %s has no settled result", ErrStackedBaseUnavailable, baseJob)
	}
	if l.Checkpoints == nil {
		return a, fmt.Errorf("%w: no checkpoint store", ErrStackedBaseUnavailable)
	}
	a.BaseResultID = names.Handle
	return a, nil
}
