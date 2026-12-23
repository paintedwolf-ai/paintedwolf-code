package toolhost

import (
	"errors"
	"io"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// Preserve the immediate writer's witness. The command evaluator alone can
// match it to a consumer. Never recover authority from a wrapped or joined
// writer error, a numeric shell status or a generic broken pipe.
type databaseOutput struct {
	sink        io.Writer
	witness     error
	marker      *databaseStopMarker
	onRecordPin func(toolcontract.SourcePin)
}

type databaseStopMarker struct{ owner *databaseOutput }

func (*databaseStopMarker) Error() string { return "database output stopped" }

// A stop that carries no witness is still an interruption, not a failed statement.
func (*databaseStopMarker) Is(target error) bool { return target == io.ErrClosedPipe }

func (o *databaseOutput) Write(p []byte) (int, error) {
	if o.marker != nil {
		return 0, o.marker
	}
	n, err := o.sink.Write(p)
	if errors.Is(err, commandprogram.ErrConsumerClosed) {
		o.witness = err
		o.marker = &databaseStopMarker{owner: o}
		return n, o.marker
	}
	return n, err
}

func (o *databaseOutput) stopped() bool { return o.marker != nil }

func (o *databaseOutput) RecordEmittedPin(pin toolcontract.SourcePin) {
	if o.onRecordPin != nil && pin.SourceID != "" {
		o.onRecordPin(pin)
	}
}

func (o *databaseOutput) RecordSourceMapping(m toolcontract.StreamSourceMapping) error {
	o.RecordEmittedPin(m.Source)
	if o.stopped() {
		return nil
	}
	if recorder, ok := o.sink.(commandprogram.SourceMappingRecorder); ok {
		return recorder.RecordSourceMapping(m)
	}
	return nil
}

// SQL diagnostics add a statement number and wrap cleanup errors. A second
// error means settlement failed independently and cannot be suppressed.
func (o *databaseOutput) closure(err error) error {
	if o.marker == nil {
		return nil
	}
	for err != nil {
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			causes := joined.Unwrap()
			if len(causes) != 1 {
				return nil
			}
			err = causes[0]
		} else {
			if next := errors.Unwrap(err); next != nil {
				err = next
				continue
			}
			var marker *databaseStopMarker
			if errors.As(err, &marker) && marker == o.marker && marker.owner == o {
				return o.witness
			}
			return nil
		}
	}
	return nil
}
