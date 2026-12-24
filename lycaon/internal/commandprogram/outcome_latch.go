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
	settled   *OutcomeLatch
	parent    *OutcomeLatch
	abandoned bool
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
		l.hold(HostStop{Kind: kind, ExecutionID: executionID, Result: result})
	}
	return err
}

// hold keeps stop unless a stop is already held. A stream passes its stops on
// to its parent, except an interruption after its consumer abandoned it.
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
	parent := l.parent
	if l.abandoned && stop.Kind == StopInterrupted {
		parent = nil
	}
	l.mu.Unlock()
	if parent != nil {
		parent.hold(stop)
	}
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
