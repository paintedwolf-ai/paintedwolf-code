package outboundhttp

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestTimeLimitKeepsUnsetApartFromUsedUp(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit TimeLimit
		want  time.Duration
	}{
		{"not set", TimeLimit{}, DefaultTimeout},
		{"used up exactly", Within(0), 0},
		{"used up before", Within(-time.Second), 0},
		{"under a millisecond", Within(time.Microsecond), time.Microsecond},
		{"above the highest", Within(2 * MaxTimeout), MaxTimeout},
	} {
		got, err := tc.limit.Duration()
		if got != tc.want || errors.Is(err, context.DeadlineExceeded) != (tc.want == 0) {
			t.Errorf("%s: %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
}
