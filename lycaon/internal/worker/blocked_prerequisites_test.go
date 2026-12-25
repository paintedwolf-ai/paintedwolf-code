package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

type blockedJobs map[string]*api.WorkerTask

func (j blockedJobs) Get(id string) (*api.WorkerTask, bool) { t, ok := j[id]; return t, ok }

func (j blockedJobs) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	t, ok := j[id]
	return t, ok, nil
}

// unreadableOnce fails its first read.
type unreadableOnce struct {
	blockedJobs
	failed bool
}

func (j *unreadableOnce) Get(id string) (*api.WorkerTask, bool) {
	t, ok, _ := j.ReadTask(context.Background(), id)
	return t, ok
}

func (j *unreadableOnce) ReadTask(ctx context.Context, id string) (*api.WorkerTask, bool, error) {
	if !j.failed {
		j.failed = true
		return nil, false, errors.New("job unreadable")
	}
	return j.blockedJobs.ReadTask(ctx, id)
}

// Each waiting job whose prerequisite cannot be met is reported to its
// coordinator once, naming its producer and why, also after its job could not
// be read the first time.
func TestBlockedPrerequisitesNotifyOncePerJob(t *testing.T) {
	type notice struct{ parent, consumer, producer, reason string }
	var got []notice
	b := &BlockedPrerequisites{
		List: func(context.Context) ([]BlockedPrerequisite, error) {
			return []BlockedPrerequisite{{ConsumerJobID: "consumer", ProducerJobID: "producer", Reason: "closed"}}, nil
		},
		Jobs: &unreadableOnce{blockedJobs: blockedJobs{"consumer": {ID: "consumer", ParentSessionID: "coord", Status: api.WorkerStatusPending}}},
		Notify: func(_ context.Context, parent, consumer, producer, reason string) {
			got = append(got, notice{parent, consumer, producer, reason})
		},
	}
	for range 3 {
		b.Check(t.Context())
	}
	if len(got) != 1 || got[0] != (notice{"coord", "consumer", "producer", "closed"}) {
		t.Fatalf("notices = %+v", got)
	}
}
