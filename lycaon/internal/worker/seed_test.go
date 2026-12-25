package worker

import (
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// Seeder is the part of workerseed the tests inside this package use. They
// cannot import workerseed, which imports this package.
type Seeder struct {
	Send     func(t testing.TB, database db.ReadHandle, queue *SQLQueue, task api.WorkerTask) (workerID, jobID string)
	SendNext func(t testing.TB, database db.ReadHandle, queue *SQLQueue, workerID string, task api.WorkerTask) (jobID string)
	OpenChat func(t testing.TB, database db.ReadHandle, queue *SQLQueue, jobID string) *api.Session
}

// Seed is set by seed_external_test.go.
var Seed Seeder

// sendWorker sends a new worker its first round and returns the job.
func sendWorker(t testing.TB, queue *SQLQueue, task api.WorkerTask) string {
	t.Helper()
	_, jobID := Seed.Send(t, seedDatabase(t, queue), queue, task)
	return jobID
}

// openWorkerChat gives a sent job the chat it runs in and returns the chat.
func openWorkerChat(t testing.TB, queue *SQLQueue, jobID string) string {
	t.Helper()
	return Seed.OpenChat(t, seedDatabase(t, queue), queue, jobID).ID
}

func seedDatabase(t testing.TB, queue *SQLQueue) db.ReadHandle {
	t.Helper()
	database, ok := queue.store.db.(db.ReadHandle)
	if !ok {
		t.Fatalf("queue store %T has no read snapshots", queue.store.db)
	}
	return database
}
