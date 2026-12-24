package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type stoppedWorkerRead struct {
	name    string
	stopped bool
	err     error
}

func (r stoppedWorkerRead) WorkerStoppedWithWorkLeft(context.Context, workerrecords.Actor, string) (string, bool, error) {
	return r.name, r.stopped, r.err
}

// A reply distinguishes a worker with nothing to report from one that could not be read.
func TestResultWorkerStateKeepsAFailedRead(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		read stoppedWorkerRead
		want api.ResultWorkerState
	}{
		"stopped with work left": {stoppedWorkerRead{name: "fixer", stopped: true}, api.ResultWorkerState{Worker: "fixer", WorkerStoppedWithWorkLeft: true}},
		"nothing left":           {stoppedWorkerRead{name: "fixer"}, api.ResultWorkerState{}},
		"unreadable":             {stoppedWorkerRead{err: errors.New("database read failed")}, api.ResultWorkerState{WorkerStateUnavailable: true}},
	} {
		if got := ReadResultWorkerState(t.Context(), tc.read, workerrecords.Actor{}, "result-1"); got != tc.want {
			t.Errorf("%s: state = %+v, want %+v", name, got, tc.want)
		}
	}
}
