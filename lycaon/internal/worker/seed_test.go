package worker

import (
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// Seeder is the part of workerseed the tests inside this package use. They
// cannot import workerseed, which imports this package.
type Seeder struct {
	Send     func(t testing.TB, database db.Handle, queue *SQLQueue, task api.WorkerTask) (workerID, jobID string)
	SendNext func(t testing.TB, database db.Handle, queue *SQLQueue, workerID string, task api.WorkerTask) (jobID string)
	OpenChat func(t testing.TB, database db.Handle, queue *SQLQueue, jobID string) *api.Session
}

// Seed is set by seed_external_test.go.
var Seed Seeder

// sendWorker sends a new worker its first round and returns the job.
func sendWorker(t testing.TB, queue *SQLQueue, task api.WorkerTask) string {
	t.Helper()
	_, jobID := Seed.Send(t, queue.store.db, queue, task)
	return jobID
}

// openWorkerChat gives a sent job the chat it runs in and returns the chat.
func openWorkerChat(t testing.TB, queue *SQLQueue, jobID string) string {
	t.Helper()
	return Seed.OpenChat(t, queue.store.db, queue, jobID).ID
}
