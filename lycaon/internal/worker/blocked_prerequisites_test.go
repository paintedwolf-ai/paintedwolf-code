package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

type blockedJobs map[string]*api.WorkerTask

func (j blockedJobs) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	t, ok := j[id]
	return t, ok, nil
}

// unreadableOnce fails its first read.
type unreadableOnce struct {
	blockedJobs
	failed bool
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
	fail := true
	b := &BlockedPrerequisites{
		List: func(context.Context) ([]BlockedPrerequisite, error) {
			return []BlockedPrerequisite{{ConsumerJobID: "consumer", ProducerJobID: "producer", Reason: "closed"}}, nil
		},
		Jobs: &unreadableOnce{blockedJobs: blockedJobs{"consumer": {ID: "consumer", ParentSessionID: "coord", Status: api.WorkerStatusPending}}},
		Notify: func(_ context.Context, parent, consumer, producer, _, reason string) error {
			if fail {
				fail = false
				return errors.New("not recorded")
			}
			got = append(got, notice{parent, consumer, producer, reason})
			return nil
		},
	}
	for range 4 {
		b.Check(t.Context())
	}
	if len(got) != 1 || got[0] != (notice{"coord", "consumer", "producer", "closed"}) {
		t.Fatalf("notices = %+v", got)
	}
}

// A producer that becomes ready (clearing an earlier block) and later blocks a
// different dependent for a different reason — or re-blocks the same dependent
// for a new reason — raises its own fresh notice.
func TestBlockedPrerequisitesResetsWhenUnblockedAndKeysByDependentAndReason(t *testing.T) {
	type notice struct{ parent, consumer, producer, reason string }
	var got []notice
	var current []BlockedPrerequisite
	b := &BlockedPrerequisites{
		List: func(context.Context) ([]BlockedPrerequisite, error) { return current, nil },
		Jobs: blockedJobs{
			"consumer-1": {ID: "consumer-1", ParentSessionID: "coord", Status: api.WorkerStatusPending},
			"consumer-2": {ID: "consumer-2", ParentSessionID: "coord", Status: api.WorkerStatusPending},
		},
		Notify: func(_ context.Context, parent, consumer, producer, _, reason string) error {
			got = append(got, notice{parent, consumer, producer, reason})
			return nil
		},
	}

	// First block: consumer-1 blocked because producer was rejected.
	current = []BlockedPrerequisite{{ConsumerJobID: "consumer-1", ProducerJobID: "producer", BlockingJobID: "round-1", Reason: "rejected"}}
	b.Check(t.Context())
	b.Check(t.Context())

	// The producer's next round is rejected too, before a check saw it run.
	current = []BlockedPrerequisite{{ConsumerJobID: "consumer-1", ProducerJobID: "producer", BlockingJobID: "round-2", Reason: "rejected"}}
	b.Check(t.Context())

	// Producer runs another round and becomes ready: block clears.
	current = nil
	b.Check(t.Context())

	// Later producer is closed while not ready, blocking consumer-2 (and consumer-1 if still pending).
	current = []BlockedPrerequisite{
		{ConsumerJobID: "consumer-1", ProducerJobID: "producer", Reason: "closed"},
		{ConsumerJobID: "consumer-2", ProducerJobID: "producer", Reason: "closed"},
	}
	b.Check(t.Context())
	b.Check(t.Context())

	want := []notice{
		{"coord", "consumer-1", "producer", "rejected"},
		{"coord", "consumer-1", "producer", "rejected"},
		{"coord", "consumer-1", "producer", "closed"},
		{"coord", "consumer-2", "producer", "closed"},
	}
	if len(got) != len(want) {
		t.Fatalf("notices = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("notices[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}
