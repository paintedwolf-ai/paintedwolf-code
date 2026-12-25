package checkpointcontrol

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestRewindRefusalTellsATurnFromWorkers(t *testing.T) {
	workers := 0
	rewinds := &Rewinds{runtime: Runtime{WorkersInFlight: func(context.Context, *api.Session) int { return workers }}}
	for _, tc := range []struct {
		status          api.SessionStatus
		workers         int
		refused, worker bool
	}{
		{status: api.SessionStatusIdle},
		{status: api.SessionStatusBusy, workers: 1, refused: true},
		{status: api.SessionStatusIdle, workers: 1, refused: true, worker: true},
	} {
		workers = tc.workers
		err := rewinds.assertRewindIdle(t.Context(), &api.Session{Status: tc.status})
		if errors.Is(err, ErrSessionNotIdle) != tc.refused || errors.Is(err, ErrWorkersInFlight) != tc.worker {
			t.Errorf("%s with %d workers: %v", tc.status, tc.workers, err)
		}
	}
}
