package worker_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerseed"
	"github.com/lycaon/lycaon/pkg/api"
)

func init() {
	worker.Seed = worker.Seeder{
		Send: func(t testing.TB, database db.ReadHandle, queue *worker.SQLQueue, task api.WorkerTask) (string, string) {
			t.Helper()
			sent := workerseed.Send(t, database, queue, task)
			return sent.WorkerID, sent.JobID
		},
		SendNext: func(t testing.TB, database db.ReadHandle, queue *worker.SQLQueue, workerID string, task api.WorkerTask) string {
			t.Helper()
			return workerseed.SendNext(t, database, queue, workerID, task).JobID
		},
		OpenChat: func(t testing.TB, database db.ReadHandle, queue *worker.SQLQueue, jobID string) *api.Session {
			t.Helper()
			return workerseed.OpenChat(t, database, queue, jobID)
		},
	}
}
