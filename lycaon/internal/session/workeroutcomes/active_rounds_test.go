package workeroutcomes_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestActiveRoundsExcludingCountsOnlyWorkingSiblings(t *testing.T) {
	for _, st := range api.AllWorkerStateValues() {
		t.Run("state_"+string(st), func(t *testing.T) {
			reading := workeroutcomes.ParentReading{
				Known: true,
				Workers: []workeroutcomes.WorkerReading{
					{
						Key:                 workeroutcomes.WorkerRoundKey{JobID: "job-other"},
						State:               st,
						DeliveryOutstanding: true,
						PendingDeliveryJobs: []string{"job-other"},
					},
				},
				PendingDeliveryJobs: []string{"job-other", "job-unbound-finished"},
			}
			want := 0
			if st == api.WorkerStateWorking {
				want = 1
			}
			if got := reading.ActiveRoundsExcluding("job-finishing"); got != want {
				t.Fatalf("ActiveRoundsExcluding(job-finishing) for state %s = %d, want %d", st, got, want)
			}
		})
	}

	t.Run("excludes finishing job itself", func(t *testing.T) {
		reading := workeroutcomes.ParentReading{
			Known: true,
			Workers: []workeroutcomes.WorkerReading{
				{Key: workeroutcomes.WorkerRoundKey{JobID: "job-finishing"}, State: api.WorkerStateWorking},
				{Key: workeroutcomes.WorkerRoundKey{JobID: "job-running"}, State: api.WorkerStateWorking},
				{Key: workeroutcomes.WorkerRoundKey{JobID: "job-queued"}, State: api.WorkerStateWorking, Queued: true},
				{Key: workeroutcomes.WorkerRoundKey{JobID: "job-delivered"}, State: api.WorkerStateDelivered, DeliveryOutstanding: true},
			},
			PendingDeliveryJobs: []string{"job-finishing", "job-delivered"},
		}
		if got := reading.ActiveRoundsExcluding("job-finishing"); got != 2 {
			t.Fatalf("ActiveRoundsExcluding(job-finishing) = %d, want 2", got)
		}
		if got := reading.ActiveRoundsExcluding(""); got != 3 {
			t.Fatalf("ActiveRoundsExcluding(\"\") = %d, want 3", got)
		}
	})
}
