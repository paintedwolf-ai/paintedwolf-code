package bgprocess

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

// A stop hides no other error, in whatever way the program joined the two.
func TestOnlyABareCancellationIsNoFailure(t *testing.T) {
	disk := errors.New("disk full")
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{disk, false},
		{context.Canceled, true},
		{fmt.Errorf("run: %w", context.Canceled), true},
		{errors.Join(context.Canceled), true},
		{errors.Join(context.Canceled, fmt.Errorf("settle: %w", context.Canceled)), true},
		{errors.Join(context.Canceled, disk), false},
		{fmt.Errorf("%w: %w", context.Canceled, disk), false},
	} {
		if got := onlyCanceled(tc.err); got != tc.want {
			t.Errorf("%v: only a cancellation = %t", tc.err, got)
		}
	}
}
