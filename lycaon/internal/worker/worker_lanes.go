package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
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
	// lineage is set by the branch service the lanes are given to.
	lineage func(ctx context.Context, projectID, sessionID string) (*resultlineage.Lineage, error)
}

// ErrStackedBaseUnavailable refuses a stacked worker whose base result
// cannot be named or reconstructed.
var ErrStackedBaseUnavailable = errors.New("stacked base result is unavailable")

func (l *WorkerLanes) round(ctx context.Context, jobID string) (workerrecords.Round, bool, error) {
	if l == nil || l.Records == nil || l.Lanes == nil {
		return workerrecords.Round{}, false, nil
	}
	round, ok, err := l.Records.RoundByJob(ctx, jobID)
	if err != nil {
		return round, false, fmt.Errorf("%w: round of %s: %w", ErrWorkerBranchUnread, jobID, err)
	}
	return round, ok, nil
}

func (l *WorkerLanes) laneRound(ctx context.Context, task *api.WorkerTask) (*workerrecords.Round, error) {
	if task == nil {
		return nil, nil
	}
	round, ok, err := l.round(ctx, task.ID)
	if err != nil || !ok {
		return nil, err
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

func (l *WorkerLanes) prepare(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, _ workerrecords.Round) (string, error) {
	root, _, err := l.Prepare(ctx, task, roots)
	return root, err
}

// Prepare readies the lane a round's job runs in. ok is false for a job that
// runs no worker round.
func (l *WorkerLanes) Prepare(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef) (string, bool, error) {
	round, ok, err := l.round(ctx, task.ID)
	if err != nil || !ok {
		return "", false, err
	}
	actor := workerrecords.Actor{SessionID: task.ParentSessionID, Role: workerrecords.RoleCoordinator, PrincipalID: task.ParentSessionID}
	assignment, err := l.assignment(ctx, actor, round)
	if err != nil {
		return "", true, err
	}
	lineage, err := l.lineage(ctx, task.ProjectID, task.ParentSessionID)
	if err != nil {
		return "", true, err
	}
	facts, err := l.Lanes.FactsFor(ctx, l.State, lineage, l.Checkpoints, actor, round.WorkerID, assignment)
	if err != nil {
		return "", true, err
	}
	binding, err := l.Lanes.Admit(ctx, workerlane.Request{
		Actor: actor, Op: workerrecords.Op{ID: "lane:" + task.ID}, ProjectID: task.ProjectID, WorkerID: round.WorkerID, Facts: facts,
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
	if _, reviewer, err := round.Subject(); err != nil || reviewer {
		return false, err
	}
	actor := workerrecords.Actor{SessionID: task.ParentSessionID, Role: workerrecords.RoleCoordinator, PrincipalID: task.ParentSessionID}
	lineage, err := l.lineage(ctx, task.ProjectID, task.ParentSessionID)
	if err != nil {
		return false, err
	}
	facts, err := l.Lanes.FactsFor(ctx, l.State, lineage, l.Checkpoints, actor, round.WorkerID, workerlane.Assignment{Write: true})
	if err != nil {
		return false, err
	}
	if pid := strings.TrimSpace(task.ProjectID); pid != "" {
		ctx = workspace.WithWorkspaceProject(ctx, pid)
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
	if task == nil {
		return false, nil
	}
	round, ok, err := l.round(ctx, task.ID)
	if err != nil || !ok {
		return false, err
	}
	_, reviewer, err := round.Subject()
	if err != nil {
		return false, err
	}
	return task.EffectiveScope().IsWrite() || reviewer, nil
}

// Reviews reports whether a read job reviews a sealed result, and so runs in
// a view of it rather than in current source.
func (l *WorkerLanes) Reviews(ctx context.Context, task *api.WorkerTask) (bool, error) {
	if task == nil || task.EffectiveScope().IsWrite() {
		return false, nil
	}
	return l.Holds(ctx, task)
}

// assignment is a round's lane assignment: a reviewer reads its sealed
// subject; a stacked worker's first lane starts on its base job's settled result.
func (l *WorkerLanes) assignment(ctx context.Context, actor workerrecords.Actor, round workerrecords.Round) (workerlane.Assignment, error) {
	if subject, ok, err := round.Subject(); err != nil {
		return workerlane.Assignment{}, err
	} else if ok {
		return workerlane.Assignment{Reviewer: true, SubjectResultID: subject.ResultID}, nil
	}
	a := workerlane.Assignment{Write: true}
	base, stacked, err := l.Records.StartBase(ctx, actor, round.WorkerID)
	if err != nil || !stacked {
		return a, err
	}
	names, ok, err := l.Records.NamesByJob(ctx, base.JobID)
	if err != nil {
		return a, err
	}
	if !ok || names.Handle == "" {
		return a, fmt.Errorf("%w: %s has no settled result", ErrStackedBaseUnavailable, base.JobID)
	}
	a.BaseJobID = base.JobID
	return a, nil
}
