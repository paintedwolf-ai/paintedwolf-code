package fseffect

import "errors"

// Outcome says what became of a move or removal, whether or not an error came
// with it. Only the code that makes the change knows; its paths can have been
// changed by others since.
type Outcome uint8

const (
	// NotMade leaves everything as it was.
	NotMade Outcome = iota
	// Made is complete. An error came from what follows it.
	Made
	// PerhapsMade can be nothing, a part, or all of the change.
	PerhapsMade
)

type outcomeError struct {
	error
	outcome Outcome
}

func (e *outcomeError) Unwrap() error    { return e.error }
func (e *outcomeError) Outcome() Outcome { return e.outcome }

// WithOutcome adds to err what became of the change it interrupted.
func WithOutcome(outcome Outcome, err error) error {
	if err == nil || OutcomeOf(err) == outcome {
		return err
	}
	return &outcomeError{error: err, outcome: outcome}
}

// OutcomeOf reads what became of a change from its error. An error that does not
// say means NotMade.
func OutcomeOf(err error) Outcome {
	if err == nil {
		return Made
	}
	var known interface{ Outcome() Outcome }
	if errors.As(err, &known) {
		return known.Outcome()
	}
	return NotMade
}
