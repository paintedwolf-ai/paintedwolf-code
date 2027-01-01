package commandprogram

import (
	"errors"
	"fmt"
	"sync"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// HostStopKind distinguishes terminal host facts from ordinary utility status.
type HostStopKind string

const (
	StopInvalidResult HostStopKind = "invalid_result"
	StopAuthority     HostStopKind = "authority_refused"
	StopInterrupted   HostStopKind = "interrupted"
	StopRequiredInput HostStopKind = "required_input_incomplete"
	StopOwner         HostStopKind = "owner_stop"
	// StopTurnDecided ends the program without a failure: an operation wrote
	// the record row that ends or parks the turn.
	StopTurnDecided HostStopKind = "turn_decided"
)

// InterruptionCause distinguishes why a stream or command was interrupted.
type InterruptionCause uint8

const (
	InterruptProgramStopped InterruptionCause = iota
	InterruptConsumerClosed
)

// HostStop retains the first stopping fact. It is neither a new effect domain nor
// a replacement for the original domain's rejection and recovery evidence.
type HostStop struct {
	Kind        HostStopKind
	Cause       InterruptionCause
	ExecutionID string
	Result      toolcontract.ProducerResult
}

// OutcomeLatch guards further admission, independently of conditionals, negation
// or explicit exit. Existing operations still settle through their own domains.
type OutcomeLatch struct {
	mu        sync.Mutex
	stop      *HostStop
	parent    *OutcomeLatch
	settled   *OutcomeLatch
	stage     bool
	recordErr error
}

// Stream returns the latch of a <(list) producer evaluated under l. Its stops
// latch l as well, except an interruption caused by the consumer closing the
// stream and any missing-input stop that follows inside that closed stream.
func (l *OutcomeLatch) Stream() *OutcomeLatch { return &OutcomeLatch{parent: l} }

// Contained reports a stop that ended only this stream because its reader
// closed it.
func (l *OutcomeLatch) Contained() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.parent != nil && l.stop != nil && l.stop.Kind == StopInterrupted && l.stop.Cause == InterruptConsumerClosed
}

func (l *OutcomeLatch) Record(executionID string, result toolcontract.ProducerResult, requiredInputComplete bool) error {
	return l.RecordWithCause(executionID, result, requiredInputComplete, InterruptProgramStopped)
}

func (l *OutcomeLatch) RecordWithCause(executionID string, result toolcontract.ProducerResult, requiredInputComplete bool, cause InterruptionCause) error {
	err := result.Validate()
	if executionID == "" {
		err = fmt.Errorf("producer result requires execution identity")
	}
	var kind HostStopKind
	switch {
	case err != nil:
		kind = StopInvalidResult
	case result.Terminal == toolcontract.ProducerRefused:
		kind = StopAuthority
	case result.Terminal == toolcontract.ProducerInterrupted:
		kind = StopInterrupted
	case !result.StopCode.IsZero():
		kind = StopOwner
	case !requiredInputComplete:
		kind = StopRequiredInput
	case result.DecidesTurn:
		kind = StopTurnDecided
	}
	if kind != "" {
		stopCause := InterruptProgramStopped
		l.mu.Lock()
		if settled := l.settled; settled != nil {
			l.mu.Unlock()
			return settled.RecordWithCause(executionID, result, requiredInputComplete, cause)
		}
		if kind == StopInterrupted && (l.parent != nil || l.stage) {
			stopCause = cause
		}
		first := l.stop == nil
		if first {
			l.stop = &HostStop{Kind: kind, Cause: stopCause, ExecutionID: executionID, Result: result}
		}
		contained := l.stop != nil && l.stop.Kind == StopInterrupted && l.stop.Cause == InterruptConsumerClosed
		forward := l.parent != nil &&
			!(kind == StopInterrupted && stopCause == InterruptConsumerClosed) &&
			!(kind == StopRequiredInput && contained) &&
			(first || kind != StopInterrupted)
		l.mu.Unlock()
		if forward {
			_ = l.parent.RecordWithCause(executionID, result, requiredInputComplete, stopCause)
		}
	}
	return err
}

// settleStages runs once every pipeline stage has settled. The leftmost stage
// that stopped stops the pipeline, and a stop a stage records later, such as
// a refused publication, goes to the pipeline.
func (l *OutcomeLatch) settleStages(stages []*OutcomeLatch) {
	for _, stage := range stages {
		stage.mu.Lock()
		stop := stage.stop
		recErr := stage.recordErr
		stage.settled = l
		stage.mu.Unlock()
		if recErr != nil {
			l.recordingFailed("", recErr)
		}
		if stop != nil {
			_ = l.RecordWithCause(stop.ExecutionID, stop.Result, stop.Kind != StopRequiredInput, stop.Cause)
		}
	}
}

func (l *OutcomeLatch) Stop() (HostStop, bool) {
	l.mu.Lock()
	if settled := l.settled; settled != nil {
		l.mu.Unlock()
		return settled.Stop()
	}
	stop, parent := l.stop, l.parent
	l.mu.Unlock()
	if stop != nil {
		return *stop, true
	}
	if parent != nil {
		return parent.Stop()
	}
	return HostStop{}, false
}

func (l *OutcomeLatch) AdmitNext() error {
	if stop, ok := l.Stop(); ok {
		return &AdmissionStoppedError{Stop: stop}
	}
	return nil
}

type AdmissionStoppedError struct{ Stop HostStop }

func (e *AdmissionStoppedError) Error() string {
	return fmt.Sprintf("program admission stopped at execution %s: %s", e.Stop.ExecutionID, e.Stop.Kind)
}

// ResultNotRecorded preserves the actual terminal result when storing it failed.
type ResultNotRecorded struct {
	ExecutionID string
	Result      toolcontract.ProducerResult
	Cause       error
	Redirect    string
}

func (e *ResultNotRecorded) Error() string { return "command result could not be recorded" }
func (e *ResultNotRecorded) Unwrap() error { return e.Cause }

// A deferred close or a concurrent stage can fail even after an earlier stop.
// Keep the first stop and retain the recording failure for the caller as well.
func (l *OutcomeLatch) recordingFailed(id string, err error) {
	l.mu.Lock()
	if settled := l.settled; settled != nil {
		l.mu.Unlock()
		settled.recordingFailed(id, err)
		return
	}
	if l.recordErr == nil {
		l.recordErr = err
	}
	if l.stop == nil {
		l.stop = &HostStop{Kind: StopOwner, ExecutionID: id, Result: toolcontract.ProducerResult{
			Status: 1, Terminal: toolcontract.ProducerFailed, StopCode: policycode.ToolOwnerFailed, EffectCertainty: toolcontract.EffectUnknown,
		}}
	}
	l.mu.Unlock()
	if l.parent != nil {
		l.parent.recordingFailed(id, err)
	}
}

func (l *OutcomeLatch) withRecordingError(err error) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.recordErr == nil || errors.Is(err, l.recordErr) {
		return err
	}
	return errors.Join(err, l.recordErr)
}

// halted reports that err ends this run here. A stream its reader closed ends
// without stopping the run.
func (l *OutcomeLatch) halted(err error) bool {
	if err == nil || l.Contained() {
		return false
	}
	_, stopped := l.Stop()
	return stopped || !errors.Is(err, ErrConsumerClosed)
}
