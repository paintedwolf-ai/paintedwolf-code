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
	mu   sync.Mutex
	stop *HostStop
	// settled is the pipeline latch a stage latch forwards to once every
	// stage has settled.
	settled *OutcomeLatch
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
		l.hold(HostStop{Kind: kind, ExecutionID: executionID, Result: result})
	}
	return err
}

// hold keeps stop unless a stop is already held.
func (l *OutcomeLatch) hold(stop HostStop) {
	l.mu.Lock()
	if settled := l.settled; settled != nil {
		l.mu.Unlock()
		settled.hold(stop)
		return
	}
	if l.stop == nil {
		l.stop = &stop
	}
	l.mu.Unlock()
}

// settleStages runs once every pipeline stage has settled. The leftmost stage
// that stopped stops the pipeline, and a stop a stage records later, such as
// a refused publication, goes to the pipeline.
func (l *OutcomeLatch) settleStages(stages []*OutcomeLatch) {
	for _, stage := range stages {
		stage.mu.Lock()
		stop := stage.stop
		stage.settled = l
		stage.mu.Unlock()
		if stop != nil {
			l.hold(*stop)
		}
	}
}

func (l *OutcomeLatch) Stop() (HostStop, bool) {
	l.mu.Lock()
	if settled := l.settled; settled != nil {
		l.mu.Unlock()
		return settled.Stop()
	}
	defer l.mu.Unlock()
	if l.stop == nil {
		return HostStop{}, false
	}
	return *l.stop, true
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
