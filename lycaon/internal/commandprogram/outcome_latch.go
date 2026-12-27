package commandprogram

import (
	"fmt"
	"sync"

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
	mu     sync.Mutex
	stop   *HostStop
	parent *OutcomeLatch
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
	return l.stop != nil && l.stop.Kind == StopInterrupted && l.stop.Cause == InterruptConsumerClosed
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
	}
	if kind != "" {
		stopCause := InterruptProgramStopped
		l.mu.Lock()
		if kind == StopInterrupted && l.parent != nil {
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

func (l *OutcomeLatch) Stop() (HostStop, bool) {
	l.mu.Lock()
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
