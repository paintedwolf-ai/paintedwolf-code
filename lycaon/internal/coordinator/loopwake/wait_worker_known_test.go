package loopwake

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type fakeWaitRecords struct {
	namesBySession map[string]map[string]bool
	rounds         map[string]bool
}

func (f fakeWaitRecords) ResolveIdentity(_ context.Context, actor workerrecords.Actor, name string) (workerrecords.Worker, error) {
	if f.namesBySession[actor.SessionID][name] {
		return workerrecords.Worker{}, nil
	}
	return workerrecords.Worker{}, workerrecords.ErrWorkerNotFound
}

func (f fakeWaitRecords) RoundByJob(_ context.Context, jobID string) (workerrecords.Round, bool, error) {
	return workerrecords.Round{}, f.rounds[jobID], nil
}

type fakeWaitJobs map[string]string

func (f fakeWaitJobs) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	parent, ok := f[id]
	if !ok {
		return nil, false, nil
	}
	return &api.WorkerTask{ID: id, ParentSessionID: parent}, true, nil
}

// A wait names a worker by its session name; a raw job id is a handle only for a job without a worker round.
func TestWaitWorkerKnownAcceptsNamesAndRoundlessJobs(t *testing.T) {
	known := WaitWorkerKnown(
		fakeWaitRecords{
			namesBySession: map[string]map[string]bool{
				"parent":       {"ada": true},
				"other-parent": {"grace": true},
			},
			rounds: map[string]bool{"job-ada": true},
		},
		fakeWaitJobs{"job-ada": "parent", "job-scan": "parent", "job-other": "other-parent"},
	)
	for handle, want := range map[string]bool{
		"ada":       true,
		"grace":     false,
		"job-ada":   false,
		"job-scan":  true,
		"job-other": false,
		"nobody":    false,
	} {
		if got, err := known(t.Context(), "parent", handle); err != nil || got != want {
			t.Errorf("handle %q known = %v, want %v", handle, got, want)
		}
	}
}
