// Package workertest builds isolated queues over the production SQL store.
package workertest

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

// NewQueue seeds the declared project and sessions in a disposable database,
// returning its queue and the task reads over the same store.
func NewQueue(t testing.TB, maxRunning int, projectID string, sessionIDs ...string) (*worker.SQLQueue, *worker.TaskReads) {
	t.Helper()
	database := testdbfixture.Open(t, "workers.db")
	testdbseed.InsertProject(t, database, projectID)
	for _, sessionID := range sessionIDs {
		testdbseed.InsertSession(t, database, sessionID, projectID)
	}
	return OnDatabase(t, database, maxRunning)
}

// NewTasks is NewQueue for fixtures that only read worker tasks.
func NewTasks(t testing.TB, maxRunning int, projectID string, sessionIDs ...string) *worker.TaskReads {
	t.Helper()
	_, tasks := NewQueue(t, maxRunning, projectID, sessionIDs...)
	return tasks
}

// OnDatabase shares durable worker and session state in one fixture installation.
func OnDatabase(t testing.TB, database db.Handle, maxRunning int) (*worker.SQLQueue, *worker.TaskReads) {
	t.Helper()
	services := worker.NewSQLServices(database, maxRunning)
	root := db.DataDir(database)
	services.Queue.Branches.SetBaselineStore(workspacebaseline.New(database, sourceblob.New(filepath.Join(root, "source-content")), filepath.Join(root, "worker-baselines")))
	return services.Queue, services.Tasks
}
