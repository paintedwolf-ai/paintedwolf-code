package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestWorkerJobsStartThroughOneDoor(t *testing.T) {
	rule := invariantstest.Rule(t, forbiddencalls.Family, "worker-jobs-start-through-one-door")
	baseFiles := map[string]string{
		"lycaon/go.mod": "module github.com/lycaon/lycaon\n\ngo 1.26\n",
		"lycaon/internal/db/queries.go": `package db
type Queries struct{}
func (*Queries) InsertWorkerJob() error { return nil }
`,
		"lycaon/internal/workerrecords/store.go": `package workerrecords
type Store struct{}
func (*Store) StartWorkerRound() error { return nil }
func (*Store) AdmitRound() error { return nil }
func (*Store) AdmitRoundTx() error { return nil }
`,
		"lycaon/internal/worker/queue.go": `package worker
import (
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/workerrecords"
)
type WorkerQueue interface {
	Enqueue() error
	EnqueueWithTx() error
	InsertTaskTx() error
}
type SQLStore struct {
	q       *db.Queries
	records *workerrecords.Store
}
func (s *SQLStore) InsertTask() error { return insertTask(s.q) }
func insertTask(q *db.Queries) error { return q.InsertWorkerJob() }
func (s *SQLStore) admitContinuationRoundTx() error { _ = insertTask(s.q); return s.records.AdmitRoundTx() }
type SQLQueue struct{ store *SQLStore }
func (q *SQLQueue) Enqueue() error { return q.EnqueueWithProjectID() }
func (q *SQLQueue) EnqueueWithProjectID() error { _ = q.EnqueueWithTx(); return q.store.InsertTask() }
func (q *SQLQueue) EnqueueWithTx() error { return q.InsertTaskTx() }
func (q *SQLQueue) InsertTaskTx() error { return insertTask(q.store.q) }
type WorkerStarts struct{ queue WorkerQueue }
func (s *WorkerStarts) StartTx() error { return s.queue.InsertTaskTx() }
func roundEnqueuer(q WorkerQueue) error { return q.EnqueueWithTx() }
`,
		"lycaon/internal/workertopology/dispatch.go": `package workertopology
import "github.com/lycaon/lycaon/internal/worker"
type Runtime struct{ Queue worker.WorkerQueue }
func (r *Runtime) DispatchUnit() error { return r.Queue.EnqueueWithTx() }
`,
	}

	t.Run("passes with only the allowed start doors", func(t *testing.T) {
		result := invariants.Evaluate(invariantstest.Fixture(t, baseFiles), rule)
		invariantstest.Expect(t, result, invariantstest.Passes, 0)
	})

	for _, method := range []string{"Enqueue", "EnqueueWithTx", "InsertTaskTx"} {
		t.Run("rejects production "+method+" outside the start doors", func(t *testing.T) {
			files := make(map[string]string, len(baseFiles)+1)
			for k, v := range baseFiles {
				files[k] = v
			}
			files["lycaon/internal/other/start.go"] = `package other
import "github.com/lycaon/lycaon/internal/worker"
func rogue(q worker.WorkerQueue) error { return q.` + method + `() }
`
			result := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
			invariantstest.Expect(t, result, invariantstest.Violates, 0)
			invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/other/start.go", 3, 51, invariants.ID{Call: "check", Finding: "violation", Key: "internal/other/start.go:rogue"})
		})
	}

	for _, method := range []string{"AdmitRound", "AdmitRoundTx"} {
		t.Run("rejects production "+method+" outside fixtures", func(t *testing.T) {
			files := make(map[string]string, len(baseFiles)+1)
			for k, v := range baseFiles {
				files[k] = v
			}
			files["lycaon/internal/other/round.go"] = `package other
import "github.com/lycaon/lycaon/internal/workerrecords"
func rogue(s *workerrecords.Store) error { return s.` + method + `() }
`
			result := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
			invariantstest.Expect(t, result, invariantstest.Violates, 0)
			invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/other/round.go", 3, 53, invariants.ID{Call: "check", Finding: "violation", Key: "internal/other/round.go:rogue"})
		})
	}
}
