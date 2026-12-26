// Package workerops carries out what a coordinator asks of its workers:
// instructing, shelving changes and reading history. Every operation reads
// the worker's state from workerstate, so admission agrees with what the
// roster shows.
package workerops

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/workerops/observation"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// Jobs reads worker jobs.
type Jobs interface {
	ReadTask(ctx context.Context, jobID string) (*api.WorkerTask, bool, error)
}

// Decisions reads a child session's pending decision.
type Decisions interface {
	Get(ctx context.Context, childSessionID string) (api.WorkerDecisionRequest, bool, error)
}

// Readiness reports a worker whose lane or latest landing needs recovery.
type Readiness func(ctx context.Context, actor workerrecords.Actor, workerID string) (recovery bool, err error)

// Reader gathers the facts a worker's state is derived from.
type Reader struct {
	Records   *workerrecords.Store
	Jobs      Jobs
	Decisions Decisions
	Readiness Readiness
	// ApprovalWait reports a tool approval pending in the child session.
	ApprovalWait func(ctx context.Context, childSessionID string) bool
}

// Snapshot is one worker with its rounds, dispositions and derived state.
type Snapshot struct {
	Worker               workerrecords.Worker
	Rounds               []workerrecords.Round
	Dispositions         map[string]workerrecords.Disposition
	LatestJob            *api.WorkerTask
	LatestResultJob      *api.WorkerTask
	Facts                workerstate.Facts
	View                 workerstate.View
	LatestResultRound    *workerrecords.Round
	LatestChangedSettled *workerrecords.Round
}

// Latest returns the worker's latest round, if any.
func (s Snapshot) Latest() (workerrecords.Round, bool) {
	if len(s.Rounds) == 0 {
		return workerrecords.Round{}, false
	}
	return s.Rounds[len(s.Rounds)-1], true
}

// LatestResult returns the newest round that settled with a result.
func (s Snapshot) LatestResult() (workerrecords.Round, bool) {
	if s.LatestResultRound != nil {
		return *s.LatestResultRound, true
	}
	for i := len(s.Rounds) - 1; i >= 0; i-- {
		if s.Rounds[i].SettledAt != "" && s.Rounds[i].ResultID != "" {
			return s.Rounds[i], true
		}
	}
	return workerrecords.Round{}, false
}

// LatestChanged returns the newest settled round that recorded file changes.
func (s Snapshot) LatestChanged() (workerrecords.Round, bool) {
	if s.LatestChangedSettled != nil {
		return *s.LatestChangedSettled, true
	}
	for i := len(s.Rounds) - 1; i >= 0; i-- {
		if s.Rounds[i].SettledAt != "" && s.Rounds[i].CheckpointID != "" && s.Rounds[i].ResultID != "" {
			return s.Rounds[i], true
		}
	}
	return workerrecords.Round{}, false
}

// Read derives one worker's state.
func (r Reader) Read(ctx context.Context, actor workerrecords.Actor, w workerrecords.Worker) (Snapshot, error) {
	snap, err := r.ReadBounded(ctx, actor, w, 0)
	if err != nil {
		return Snapshot{}, err
	}
	latest, ok := snap.Latest()
	if !ok || latest.Ordinal <= 1 {
		return snap, nil
	}
	// Keep the round used to choose the operation even if a newer round starts.
	for before := latest.Ordinal; before > 1; {
		older, err := r.Records.RoundsBefore(ctx, actor, w.ID, before, workerrecords.MaxPageRounds)
		if err != nil {
			return Snapshot{}, err
		}
		if len(older) == 0 {
			break
		}
		snap.Rounds = append(snap.Rounds, older...)
		before = older[len(older)-1].Ordinal
	}
	slices.Reverse(snap.Rounds)
	dispositions, err := r.Records.Dispositions(ctx, actor, w.ID)
	if err != nil {
		return Snapshot{}, err
	}
	for _, d := range dispositions {
		if _, seen := snap.Dispositions[d.ResultID]; !seen {
			snap.Dispositions[d.ResultID] = d
		}
	}
	return snap, nil
}

// ReadBounded derives one worker's state and loads at most recentLimit newest
// rounds (zero loads only the latest round when present), keeping query work
// independent of total round history.
func (r Reader) ReadBounded(ctx context.Context, actor workerrecords.Actor, w workerrecords.Worker, recentLimit int) (Snapshot, error) {
	summary, err := r.Records.ReadStateSummary(ctx, actor, w.ID)
	if err != nil {
		return Snapshot{}, err
	}
	reader := observation.Reader{Jobs: r.Jobs, Decisions: r.Decisions, ApprovalWait: r.ApprovalWait, Readiness: r.Readiness}
	state, err := reader.Observe(ctx, actor, w, summary, nil)
	if err != nil {
		return Snapshot{}, err
	}
	snap := Snapshot{
		Worker:               w,
		Dispositions:         map[string]workerrecords.Disposition{},
		LatestResultRound:    summary.LatestResult,
		LatestChangedSettled: summary.LatestChangedSettled,
	}
	if summary.LatestResult != nil {
		snap.Dispositions[summary.LatestResult.ResultID] = summary.LatestResultDisp
	}
	if summary.LatestChangedSettled != nil && summary.LatestChangedSettled.ResultID != "" {
		if _, exists := snap.Dispositions[summary.LatestChangedSettled.ResultID]; !exists {
			snap.Dispositions[summary.LatestChangedSettled.ResultID] = summary.LatestChangedDisp
		}
	}
	snap.Facts, snap.View = state.Facts, state.View
	snap.LatestJob, snap.LatestResultJob = state.LatestJob, state.LatestResultJob
	if latest := summary.LatestRound; latest != nil {
		if recentLimit > 1 && latest.Ordinal > 1 {
			older, err := r.Records.RoundsBefore(ctx, actor, w.ID, latest.Ordinal, recentLimit-1)
			if err != nil {
				return Snapshot{}, err
			}
			slices.Reverse(older)
			snap.Rounds = older
		}
		snap.Rounds = append(snap.Rounds, *latest)
	}
	return snap, nil
}

// LatestResultJob names the job of the named worker's latest result. ok is
// false for a name with no worker or a worker with no result yet.
func (r Reader) LatestResultJob(ctx context.Context, actor workerrecords.Actor, name string) (string, bool, error) {
	w, err := r.Records.Resolve(ctx, actor, strings.TrimSpace(name))
	if errors.Is(err, workerrecords.ErrWorkerNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	snap, err := r.ReadBounded(ctx, actor, w, 0)
	if err != nil {
		return "", false, err
	}
	round, ok := snap.LatestResult()
	return round.JobID, ok, nil
}

// CountState counts the actor's session's workers in state.
func (r Reader) CountState(ctx context.Context, actor workerrecords.Actor, state workerstate.State) (int, error) {
	ids, err := r.StateResultJobIDs(ctx, actor, state)
	if err != nil {
		return 0, err
	}
	return len(ids), nil
}

// StateResultJobIDs returns the latest result job ID (or worker ID when no round
// job ID exists) for each worker of actor's session currently in state.
func (r Reader) StateResultJobIDs(ctx context.Context, actor workerrecords.Actor, state workerstate.State) ([]string, error) {
	workers, err := r.Records.Workers(ctx, actor)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, w := range workers {
		snap, err := r.ReadBounded(ctx, actor, w, 0)
		if err != nil {
			return nil, err
		}
		if snap.View.State != state {
			continue
		}
		if round, ok := snap.LatestResult(); ok && strings.TrimSpace(round.JobID) != "" {
			ids = append(ids, strings.TrimSpace(round.JobID))
		} else {
			ids = append(ids, strings.TrimSpace(w.ID))
		}
	}
	return ids, nil
}
