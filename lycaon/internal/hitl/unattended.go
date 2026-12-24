package hitl

import (
	"context"
	"errors"
)

// ErrNobodyToAsk refuses a question to a person from work that no person and
// no agent turn started.
var ErrNobodyToAsk = errors.New("this run started by itself and may not ask a person")

type unattendedKey struct{}

// WithoutAsking marks work the host starts by itself. Nothing in it puts a card
// before a person or waits for one. wanted learns of each refused question,
// since the work may go on after the refusal.
func WithoutAsking(ctx context.Context, wanted func()) context.Context {
	return context.WithValue(ctx, unattendedKey{}, wanted)
}

// MayAsk returns ErrNobodyToAsk inside WithoutAsking.
func MayAsk(ctx context.Context) error {
	wanted, unattended := ctx.Value(unattendedKey{}).(func())
	if !unattended {
		return nil
	}
	if wanted != nil {
		wanted()
	}
	return ErrNobodyToAsk
}
