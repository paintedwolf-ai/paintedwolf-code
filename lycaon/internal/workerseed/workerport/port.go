// Package workerport reaches the worker seeder from the internal tests of
// packages the seeder itself is built on. Their external tests link the seeder
// with a blank import of workerseed.
package workerport

import (
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// Seeder drives workers through the product's queue over a test database.
type Seeder interface {
	Send(t testing.TB, database db.Handle, task api.WorkerTask) (workerID, jobID string)
	SendNext(t testing.TB, database db.Handle, workerID string, task api.WorkerTask) (jobID string)
	OpenChat(t testing.TB, database db.Handle, jobID string) *api.Session
	Claim(t testing.TB, database db.Handle, jobID string) *api.WorkerTask
	Reach(t testing.TB, database db.Handle, claimed *api.WorkerTask, status api.WorkerStatus)
	Resume(t testing.TB, database db.Handle, jobID string) *api.WorkerTask
	// Finish settles a claimed job and returns the id of its result.
	Finish(t testing.TB, database db.Handle, claimed *api.WorkerTask, result api.WorkerResult) (resultID string)
}

var linked Seeder

// Link makes seeder the one Workers returns.
func Link(seeder Seeder) { linked = seeder }

// Workers returns the linked seeder.
func Workers(t testing.TB) Seeder {
	t.Helper()
	if linked == nil {
		t.Fatal("no worker seeder is linked: import workerseed in this package's external tests")
	}
	return linked
}
