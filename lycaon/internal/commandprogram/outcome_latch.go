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
)

// HostStop retains the first stopping fact. It is neither a new effect owner nor
// a replacement for the original domain's rejection and recovery evidence.
type HostStop struct {
	Kind        HostStopKind
	ExecutionID string
	Result      toolcontract.ProducerResult
}

// OutcomeLatch guards further admission, independently of conditionals, negation
// or explicit exit. Existing operations still settle through their own domains.
type OutcomeLatch struct {
	mu        sync.Mutex
	stop      *HostStop
	parent    *OutcomeLatch
	abandoned bool
	recordErr error
}

// Stream returns the latch of a <(list) producer evaluated under l. Its stops
// latch l as well, except an interruption after the consumer abandoned the
// stream: that cancellation ends only the producer.
func (l *OutcomeLatch) Stream() *OutcomeLatch { return &OutcomeLatch{parent: l} }

// Abandon records that the stream's consumer closed it.
func (l *OutcomeLatch) Abandon() {
	l.mu.Lock()
	l.abandoned = true
	l.mu.Unlock()
}

// Contained reports a stop that ended only this abandoned stream.
func (l *OutcomeLatch) Contained() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.abandoned && l.stop != nil && l.stop.Kind == StopInterrupted
}

func (l *OutcomeLatch) Record(executionID string, result toolcontract.ProducerResult, requiredInputComplete bool) error {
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
		l.mu.Lock()
		if l.stop == nil {
			l.stop = &HostStop{Kind: kind, ExecutionID: executionID, Result: result}
		}
		forward := l.parent != nil && !(l.abandoned && kind == StopInterrupted)
		l.mu.Unlock()
		if forward {
			_ = l.parent.Record(executionID, result, requiredInputComplete)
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
