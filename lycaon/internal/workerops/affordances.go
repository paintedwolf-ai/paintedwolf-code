package workerops

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// RoundCheck describes how Instruct validates the worker's current round
// against the turn's observed roster snapshot under the worker lock.
type RoundCheck uint8

const (
	// RoundCheckUnreadable (zero value) fails closed when the turn's worker
	// roster was not observed or could not be read.
	RoundCheckUnreadable RoundCheck = iota
	// RoundCheckExact requires ExpectedRound (0 for a roundless worker) to be
	// the worker's live round, or to lead to it through rounds settlement
	// admitted. A round another instruction started refuses.
	RoundCheckExact
	// RoundCheckAbsent rejects a worker that was not present when the turn was compiled.
	RoundCheckAbsent
)

// StaleRoundReason identifies why round revalidation rejected an instruction.
type StaleRoundReason string

const (
	StaleRoundChanged    StaleRoundReason = "round_changed"
	StaleRoundUnobserved StaleRoundReason = "worker_unobserved"
	StaleRoundUnreadable StaleRoundReason = "roster_unreadable"
)

// StaleRoundError reports that a worker's live round did not match the turn's
// observed roster snapshot under the worker lock.
type StaleRoundError struct {
	Worker        string
	Reason        StaleRoundReason
	ExpectedRound int64
	ActualRound   int64
}

func (e *StaleRoundError) Error() string {
	switch e.Reason {
	case StaleRoundUnreadable:
		return fmt.Sprintf("worker %s cannot be instructed: turn worker roster was unreadable (actual round %d)", e.Worker, e.ActualRound)
	case StaleRoundUnobserved:
		return fmt.Sprintf("worker %s was not observed when this turn was compiled (actual round %d)", e.Worker, e.ActualRound)
	default:
		return fmt.Sprintf("worker %s is on round %d, expected round %d", e.Worker, e.ActualRound, e.ExpectedRound)
	}
}

func (s *Service) validateObservedRound(ctx context.Context, snap Snapshot, in Instruction) error {
	var actual int64
	if latest, ok := snap.Latest(); ok {
		actual = latest.Ordinal
	}
	switch in.RoundCheck {
	case RoundCheckExact:
		return staleRound(snap.Worker.Name, s.Reader.Records.CheckObservedRound(ctx, snap.Worker.ID, in.ExpectedRound))
	case RoundCheckAbsent:
		return &StaleRoundError{Worker: snap.Worker.Name, Reason: StaleRoundUnobserved, ActualRound: actual}
	default:
		// Zero value (RoundCheckUnreadable) and unknown enum values fail closed.
		return &StaleRoundError{Worker: snap.Worker.Name, Reason: StaleRoundUnreadable, ActualRound: actual}
	}
}

// staleRound names the worker on a refusal the records store raised.
func staleRound(worker string, err error) error {
	var moved *workerrecords.RoundMovedError
	if errors.As(err, &moved) {
		return &StaleRoundError{Worker: worker, Reason: StaleRoundChanged, ExpectedRound: moved.Observed, ActualRound: moved.Live}
	}
	return err
}

// SessionAffordances summarizes transient worker-control tools justified by a
// coordinator session's current workers, plus the latest observed round ordinal
// per non-closed worker for invocation-time round revalidation.
type SessionAffordances struct {
	InstructWorker bool
	WorkerHistory  bool
	Wait           bool
	AnswerDecision bool
	WorkerCancel   bool
	// ObservedRounds maps each non-closed worker name to its latest observed
	// round ordinal when this snapshot was taken.
	ObservedRounds map[string]int64
}

// ToolNames returns the sorted tool names justified by these affordances.
func (a SessionAffordances) ToolNames() []string {
	var names []string
	if a.AnswerDecision {
		names = append(names, "answer_decision")
	}
	if a.InstructWorker {
		names = append(names, "instruct_worker")
	}
	if a.Wait {
		names = append(names, "wait")
	}
	if a.WorkerCancel {
		names = append(names, "worker_cancel")
	}
	if a.WorkerHistory {
		names = append(names, "worker_history")
	}
	return names
}

// SessionAffordances derives transient worker-control affordances and observed
// worker round ordinals for actor's coordinator session. A worker that ran a
// round since the person's current request keeps instruct_worker and
// worker_history until the next one; requestedAt is zero when no request is known.
func (r Reader) SessionAffordances(ctx context.Context, actor workerrecords.Actor, requestedAt time.Time) (SessionAffordances, error) {
	if r.Records == nil {
		return SessionAffordances{}, nil
	}
	workers, err := r.Records.Workers(ctx, actor)
	if err != nil {
		return SessionAffordances{}, err
	}
	var aff SessionAffordances
	aff.ObservedRounds = make(map[string]int64, len(workers))
	for _, w := range workers {
		snap, err := r.ReadBounded(ctx, actor, w, 0)
		if err != nil {
			return SessionAffordances{}, err
		}
		if snap.View.State == api.WorkerStateClosed {
			if snap.Facts.OpenChanges && snap.View.Admits(workerstate.OpHistory) {
				aff.WorkerHistory = true
			}
			continue
		}
		var ordinal int64
		if latest, ok := snap.Latest(); ok {
			ordinal = latest.Ordinal
		}
		aff.ObservedRounds[w.Name] = ordinal
		if snap.View.Admits(workerstate.OpAnswer) {
			aff.AnswerDecision = true
			if snap.View.Admits(workerstate.OpHistory) {
				aff.WorkerHistory = true
			}
		}
		if snap.View.Admits(workerstate.OpCancel) || snap.View.Admits(workerstate.OpWithdraw) {
			aff.WorkerCancel = true
			if snap.View.Admits(workerstate.OpHistory) {
				aff.WorkerHistory = true
			}
		}
		if snap.View.State == api.WorkerStateWorking || snap.View.State == api.WorkerStateAsking {
			aff.Wait = true
		}
		tookPart, err := ranSince(snap, requestedAt)
		if err != nil {
			return SessionAffordances{}, err
		}
		if tookPart {
			aff.InstructWorker, aff.WorkerHistory = true, true
			continue
		}
		open, err := r.workerHasOpenWork(ctx, snap)
		if err != nil {
			return SessionAffordances{}, err
		}
		if open {
			if snap.View.Admits(workerstate.OpInstruct) {
				aff.InstructWorker = true
			}
			if snap.View.Admits(workerstate.OpHistory) {
				aff.WorkerHistory = true
			}
		}
	}
	return aff, nil
}

// workerHasOpenWork reports whether a worker asks for the coordinator whatever
// the current request is about.
func (r Reader) workerHasOpenWork(ctx context.Context, snap Snapshot) (bool, error) {
	switch snap.View.State {
	case api.WorkerStateWorking, api.WorkerStateDelivered:
		return true, nil
	case api.WorkerStatePlanned, api.WorkerStateWaiting, api.WorkerStateAsking, api.WorkerStateRecovering, api.WorkerStateClosed:
		return false, nil
	case api.WorkerStateFailed, api.WorkerStateIdle:
		latest, ok := snap.Latest()
		if !ok {
			return false, nil
		}
		need, err := r.need(ctx, snap, latest)
		return need.NeedsCoordinator, err
	}
	return false, nil
}

func ranSince(snap Snapshot, requestedAt time.Time) (bool, error) {
	latest, ok := snap.Latest()
	if !ok || requestedAt.IsZero() {
		return false, nil
	}
	started, err := time.Parse(time.RFC3339Nano, latest.CreatedAt)
	if err != nil {
		return false, fmt.Errorf("worker %s round %d start: %w", snap.Worker.Name, latest.Ordinal, err)
	}
	return !started.Before(requestedAt), nil
}
