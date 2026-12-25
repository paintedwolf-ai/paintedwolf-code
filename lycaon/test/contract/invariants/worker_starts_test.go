package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestEveryWorkerStartAsksTheCoordinationGate(t *testing.T) {
	t.Parallel()
	const (
		imports = "import (\n" +
			"\t\"github.com/lycaon/lycaon/internal/session/workeradmission\"\n" +
			"\t\"github.com/lycaon/lycaon/internal/worker\"\n)\n\n"
		toolFile     = "lycaon/internal/worker/tools.go"
		dispatchFile = "lycaon/internal/workertopology/dispatch.go"
	)
	rule := invariantstest.Rule(t, forbiddencalls.Family, "worker-starts-ask-the-coordination-gate")
	clean := map[string]string{
		"lycaon/internal/db/db.go": "package db\n\ntype Queries struct{}\n\nfunc (*Queries) InsertWorkerJob() {}\n",
		"lycaon/internal/session/workeradmission/gate.go": "package workeradmission\n\ntype CoordinationRecordsGate struct{}\n\n" +
			"func (*CoordinationRecordsGate) CheckStart() {}\n\nfunc (*CoordinationRecordsGate) CheckInstruct() {}\n",
		"lycaon/internal/worker/queue.go": "package worker\n\nimport \"github.com/lycaon/lycaon/internal/db\"\n\n" +
			"type WorkerQueue interface{ Enqueue() }\n\ntype SQLQueue struct{ store SQLStore }\n\ntype SQLStore struct{ q *db.Queries }\n\n" +
			"func (q *SQLQueue) Enqueue() { q.EnqueueWithProjectID() }\n\n" +
			"func (q *SQLQueue) EnqueueWithProjectID() { q.store.InsertTask() }\n\n" +
			"func (s *SQLStore) InsertTask() { insertTask(s.q) }\n\n" +
			"func (s *SQLStore) settleWorkerRoundTx() { insertTask(s.q) }\n\n" +
			"func insertTask(q *db.Queries) { q.InsertWorkerJob() }\n",
		toolFile: "package worker\n\nimport \"github.com/lycaon/lycaon/internal/session/workeradmission\"\n\n" +
			"func RegisterTaskTool(q WorkerQueue, gate *workeradmission.CoordinationRecordsGate) func() {\n" +
			"\treturn func() {\n\t\tgate.CheckStart()\n\t\tq.Enqueue()\n\t}\n}\n\n" +
			"func roundEnqueuer(q WorkerQueue) func() { return func() { q.Enqueue() } }\n",
		"lycaon/internal/workerops/ops.go": "package workerops\n\nimport \"github.com/lycaon/lycaon/internal/session/workeradmission\"\n\n" +
			"type Service struct{ gate *workeradmission.CoordinationRecordsGate }\n\nfunc (s *Service) instruct() { s.gate.CheckInstruct() }\n",
		"lycaon/internal/app/workerruntime/admission.go": "package workerruntime\n\nimport \"github.com/lycaon/lycaon/internal/session/workeradmission\"\n\n" +
			"type Runtime struct{ gate *workeradmission.CoordinationRecordsGate }\n\nfunc (r *Runtime) coordinationRefusal() { r.gate.CheckInstruct() }\n",
		dispatchFile: "package workertopology\n\n" + imports +
			"type Runtime struct {\n\tqueue worker.WorkerQueue\n\tgate  *workeradmission.CoordinationRecordsGate\n}\n\n" +
			"func (r *Runtime) DispatchUnit() {\n\tr.gate.CheckStart()\n\tr.queue.Enqueue()\n}\n",
		"lycaon/cmd/lycaon/main.go": "package main\n\nfunc main() {}\n",
		"lycaon/internal/harnessfixture/seed.go": "package harnessfixture\n\nimport \"github.com/lycaon/lycaon/internal/worker\"\n\n" +
			"func Seed(q *worker.SQLQueue) { q.Enqueue() }\n",
	}
	without := func(file, call string) map[string]string {
		t.Helper()
		if !strings.Contains(clean[file], call) {
			t.Fatalf("%s has no %q", file, call)
		}
		return invariantstest.With(clean, map[string]string{file: strings.Replace(clean[file], call, "", 1)})
	}
	for name, tc := range map[string]struct {
		files map[string]string
		want  invariantstest.Outcome
		count int
	}{
		"every start asks":              {clean, invariantstest.Passes, 0},
		"a tool no longer asks":         {without(toolFile, "\t\tgate.CheckStart()\n"), invariantstest.Violates, 1},
		"a dispatch no longer asks":     {without(dispatchFile, "\tr.gate.CheckStart()\n"), invariantstest.Violates, 1},
		"an instruction no longer asks": {without("lycaon/internal/workerops/ops.go", "s.gate.CheckInstruct()"), invariantstest.Violates, 1},
		"a next round no longer asks":   {without("lycaon/internal/app/workerruntime/admission.go", "r.gate.CheckInstruct()"), invariantstest.Violates, 1},
		"a new path starts a worker": {invariantstest.With(clean, map[string]string{
			"lycaon/internal/schedule/start.go": "package schedule\n\nimport \"github.com/lycaon/lycaon/internal/worker\"\n\n" +
				"func Start(q *worker.SQLQueue) { q.EnqueueWithProjectID() }\n",
		}), invariantstest.Violates, 1},
		"a listed path starts none": {without(dispatchFile, "\tr.queue.Enqueue()\n"), invariantstest.Violates, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, tc.files), rule), tc.want, tc.count)
		})
	}
}
