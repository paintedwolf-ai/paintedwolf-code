package workerseed

import (
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerseed/workerport"
	"github.com/lycaon/lycaon/pkg/api"
)

func init() { workerport.Link(linkedSeeder{}) }

// linkedSeeder serves tests that cannot name the queue's package.
type linkedSeeder struct{}

func open(t testing.TB, handle db.Handle) (db.ReadHandle, *worker.SQLQueue) {
	t.Helper()
	database, ok := handle.(db.ReadHandle)
	if !ok {
		t.Fatalf("test database %T has no read snapshots", handle)
	}
	return database, worker.NewSQLServices(database, 1).Queue
}

func (linkedSeeder) Send(t testing.TB, handle db.Handle, task api.WorkerTask) (string, string) {
	t.Helper()
	database, queue := open(t, handle)
	sent := Send(t, database, queue, task)
	return sent.WorkerID, sent.JobID
}

func (linkedSeeder) SendNext(t testing.TB, handle db.Handle, workerID string, task api.WorkerTask) string {
	t.Helper()
	database, queue := open(t, handle)
	return SendNext(t, database, queue, workerID, task).JobID
}

func (linkedSeeder) OpenChat(t testing.TB, handle db.Handle, jobID string) *api.Session {
	t.Helper()
	database, queue := open(t, handle)
	return OpenChat(t, database, queue, jobID)
}

func (linkedSeeder) Claim(t testing.TB, handle db.Handle, jobID string) *api.WorkerTask {
	t.Helper()
	_, queue := open(t, handle)
	return Claim(t, queue, jobID)
}

func (linkedSeeder) Reach(t testing.TB, handle db.Handle, claimed *api.WorkerTask, status api.WorkerStatus) {
	t.Helper()
	database, queue := open(t, handle)
	Reach(t, database, queue, claimed, status)
}

func (linkedSeeder) Resume(t testing.TB, handle db.Handle, jobID string) *api.WorkerTask {
	t.Helper()
	database, queue := open(t, handle)
	return Resume(t, database, queue, jobID)
}

func (linkedSeeder) Finish(t testing.TB, handle db.Handle, claimed *api.WorkerTask, result api.WorkerResult) string {
	t.Helper()
	database, queue := open(t, handle)
	return Finish(t, database, queue, claimed, result).ResultID
}
