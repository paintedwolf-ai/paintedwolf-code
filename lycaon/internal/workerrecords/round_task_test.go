package workerrecords_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// A round works on its brief until an earlier round completed it. From then on
// it works on what it was last told, and a round the host continues keeps the
// instructions of the unfinished round before it.
func TestARoundWorksOnItsCurrentTask(t *testing.T) {
	type round struct {
		instruction, goal string // both empty for a round the host continues
		ends              string
		doneIn            int64
		open              []string
	}
	for name, rounds := range map[string][]round{
		"brief completed, then other work": {
			{ends: "complete"},
			{instruction: "add a flag", ends: "complete", doneIn: 1, open: []string{"add a flag"}},
			{instruction: "rename it", ends: "complete", doneIn: 2, open: []string{"rename it"}},
		},
		"other work goes on for several rounds": {
			{ends: "complete"},
			{instruction: "add a flag", ends: "partial", doneIn: 1, open: []string{"add a flag"}},
			{ends: "partial", doneIn: 1, open: []string{"add a flag"}},
			{instruction: "name it -q", ends: "complete", doneIn: 1, open: []string{"name it -q"}},
			{instruction: "write the docs", ends: "complete", doneIn: 4, open: []string{"write the docs"}},
		},
		"brief not completed yet": {
			{ends: "partial"},
			{instruction: "start with the lexer", ends: "partial", open: []string{"start with the lexer"}},
			{ends: "complete"},
		},
		"a new goal is the task": {
			{ends: "complete"},
			{instruction: "see the issue", goal: "Write a formatter", ends: "partial", open: []string{"see the issue"}},
			{ends: "complete"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			child := f.childActor(t, "child-1")
			goal := "Write a parser"
			w := f.createWorker(t, "create", workerrecords.WorkerSpec{Name: "fixer", ChildSessionID: "child-1", Charter: api.WorkerTaskCharter{Goal: goal}})
			for i, r := range rounds {
				job := "job-" + string(rune('1'+i))
				spec := workerrecords.RoundSpec{JobID: job, ExecutionTarget: "local", Instruction: r.instruction, Goal: r.goal, StartedBy: api.WorkerRoundStartedByContinuation}
				switch {
				case i == 0:
					spec.StartedBy = api.WorkerRoundStartedByDispatch
				case r.instruction != "":
					spec.StartedBy = api.WorkerRoundStartedByInstruction
				}
				f.insertJob(t, job, coordSession, "child-1", "running")
				_, err := f.store.AdmitRound(t.Context(), f.coord, op("admit-"+job), w.WorkerID, spec)
				testutil.FailErr(t, "admit "+job, err)
				if r.goal != "" {
					goal = r.goal
				}

				frame, ok, err := f.store.RoundFrame(t.Context(), child)
				testutil.FailErr(t, "read frame", err)
				var open []string
				var read []workerrecords.MessageRef
				for _, m := range frame.Instructions {
					open = append(open, m.Body)
					read = append(read, workerrecords.MessageRef{WorkerID: w.WorkerID, Seq: m.Seq})
				}
				if !ok || frame.BriefDoneIn != r.doneIn || !slices.Equal(open, r.open) {
					t.Fatalf("round %d: brief completed in %d, open %q; want %d, %q", i+1, frame.BriefDoneIn, open, r.doneIn, r.open)
				}
				want := goal
				if r.doneIn > 0 {
					want = strings.Join(r.open, "\n\n")
				}
				if got, ok, err := f.store.RoundRequest(t.Context(), job); err != nil || !ok || got != want {
					t.Fatalf("round %d request = %q %v %v, want %q", i+1, got, ok, err, want)
				}
				_, err = f.store.Messages.RecordOutcomes(t.Context(), child, workerrecords.MessageOutcomes{Presented: read}, "resp-"+job)
				testutil.FailErr(t, "record reads", err)
				_, err = f.db.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, result_json, created_at) VALUES (?, ?, 'complete', json_object('completion_report', json_object('leg_status', ?)), ?)`, "result-"+job, job, r.ends, stamp())
				testutil.FailErr(t, "insert result", err)
				f.settle(t, job, "")
			}
		})
	}
}
