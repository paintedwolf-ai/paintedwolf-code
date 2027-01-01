package workerops

import (
	"context"
	"errors"
	"fmt"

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

func (s *Service) validateObservedRound(ctx context.Context, snap Snapshot, check RoundCheck, expected int64) error {
	var actual int64
	if latest, ok := snap.Latest(); ok {
		actual = latest.Ordinal
	}
	switch check {
	case RoundCheckExact:
		return staleRound(snap.Worker.Name, s.Reader.Records.CheckObservedRound(ctx, snap.Worker.ID, expected))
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
	Wait           bool
	AnswerDecision bool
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
	if a.Wait {
		names = append(names, "wait")
	}
	return names
}

// SessionAffordances derives transient worker-control affordances and observed
// worker round ordinals for actor's coordinator session.
func (r Reader) SessionAffordances(ctx context.Context, actor workerrecords.Actor) (SessionAffordances, error) {
	if r.Records == nil {
		return SessionAffordances{}, nil
	}
	workers, err := r.Records.Workers(ctx, actor)
	if err != nil {
		return SessionAffordances{}, err
	}
	aff := SessionAffordances{ObservedRounds: make(map[string]int64, len(workers))}
	for _, w := range workers {
		snap, err := r.ReadBounded(ctx, actor, w, 0)
		if err != nil {
			return SessionAffordances{}, err
		}
		if snap.View.State == api.WorkerStateClosed {
			continue
		}
		var ordinal int64
		if latest, ok := snap.Latest(); ok {
			ordinal = latest.Ordinal
		}
		aff.ObservedRounds[w.Name] = ordinal
		aff.AnswerDecision = aff.AnswerDecision || snap.View.Admits(workerstate.OpAnswer)
		aff.Wait = aff.Wait || snap.View.State == api.WorkerStateWorking || snap.View.State == api.WorkerStateAsking
	}
	return aff, nil
}
