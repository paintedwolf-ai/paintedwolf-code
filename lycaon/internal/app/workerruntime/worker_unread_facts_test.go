package workerruntime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbseed"
	guidancetestsetup "github.com/lycaon/lycaon/internal/testsetup/guidance"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workermessaging"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/pkg/api"
)

// parentTranscript records what the delivery of an outcome writes for the coordinator.
type parentTranscript struct {
	*worker.SessionOutcomeBridge
	card *api.WorkerSummaryMeta
}

func newParentTranscript(queue *worker.SQLQueue) *parentTranscript {
	p := &parentTranscript{}
	results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{
		Tasks: queue, Digests: workeroutcomes.NewDigests(), Summaries: p, Proofs: p, WorkflowSource: p,
		Cancellations: workeroutcomes.NewCancellations(workeroutcomes.CancellationPorts{Cards: p}),
	})
	p.SessionOutcomeBridge = &worker.SessionOutcomeBridge{Results: results}
	return p
}

func (p *parentTranscript) Project(_ context.Context, _, _ string, card *api.WorkerSummaryMeta) error {
	p.card = card
	return nil
}

func (p *parentTranscript) ProjectOccurrence(ctx context.Context, parentID, jobID, _ string, card *api.WorkerSummaryMeta) error {
	return p.Project(ctx, parentID, jobID, card)
}

func (*parentTranscript) Append(context.Context, string, workeroutcomes.SummaryInput) (string, error) {
	return "", nil
}
func (*parentTranscript) Tags(context.Context, string) ([]api.WorkerSummaryMeta, error) {
	return nil, nil
}
func (*parentTranscript) RecordWorkerTerminalProof(context.Context, string, string, string) error {
	return nil
}
func (*parentTranscript) ScaffoldVarsForSession(context.Context, string) (map[string]any, error) {
	return nil, nil
}

// onePassQueue ends the poller when its first maintenance pass is over and it asks for work.
type onePassQueue struct {
	*worker.SQLQueue
	passed context.CancelFunc
}

func (q onePassQueue) ClaimNext(context.Context, worker.ClaimRequest) (*api.WorkerTask, error) {
	q.passed()
	return nil, worker.ErrNoPendingJobs
}

func (w *laneWorker) roster() workerroster.Source {
	queue := w.engine.Queue
	return workerroster.Source{
		Reader: workerops.NewReader(w.records, queue, nil, nil), Shown: workerroster.NewShownQuestions(), MissingWork: queue.Branches.MissingWork,
	}
}

// The outcome of a stopped worker reaches its coordinator whatever its job cannot say, names that,
// and then no longer waits.
func TestTheOutcomeOfAStoppedDamagedWorkerIsDelivered(t *testing.T) {
	guidancetestsetup.Install()
	for column, c := range map[string]struct{ value, fact string }{
		"scope_json":            {`{"mode":7}`, "scope"},
		"workspace_relpath":     {"/elsewhere", "workspace"},
		"workspace_baseline_id": {"../elsewhere", "workspace"},
		"merge_status":          {"unheard-of", "landing"},
		"created_at":            {"yesterday", "times"},
		"started_at":            {"yesterday", "times"},
		"prerequisite":          {"", "prerequisites"},
	} {
		t.Run(column, func(t *testing.T) {
			w := newLaneWorker(t)
			round := w.startRound("job-1")
			mutate(t, w.liveView(round.WorkspaceRoot), "edit\n")
			queue := w.engine.Queue
			if column == "prerequisite" {
				_, err := queue.Enqueue(t.Context(), api.WorkerTask{
					ID: "job-0", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: w.project, WorkspaceRootID: fixtureRootID,
					AgentType: "implementer", Prompt: "before", Brief: "before", ExecutionTarget: api.ExecutionTargetLocal,
				})
				testutil.FailErr(t, "enqueue the prerequisite", err)
				_, err = w.database.ExecContext(t.Context(), `INSERT INTO worker_prerequisites (worker_job_id, prerequisite_id) VALUES ('job-1', 'job-0')`)
				testutil.FailErr(t, "add the prerequisite", err)
				_, err = w.database.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'complete', merge_status = 'unheard-of' WHERE id = 'job-0'`)
				testutil.FailErr(t, "damage the prerequisite", err)
			} else {
				_, err := w.database.ExecContext(t.Context(), `UPDATE worker_jobs SET `+column+` = ? WHERE id = 'job-1'`, c.value)
				testutil.FailErr(t, "damage the job", err)
			}
			testutil.FailErr(t, "stop", queue.Cancel(t.Context(), "job-1", nil))

			parent := newParentTranscript(queue)
			ctx, passed := context.WithCancel(t.Context())
			defer passed()
			poller := worker.NewLocalWorkerPoller(onePassQueue{SQLQueue: queue, passed: passed}, &contextExecutor{}, worker.DefaultWorkersConfig(), parent)
			if err := poller.Run(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("poller: %v", err)
			}

			var stored api.WorkerResult
			var raw string
			testutil.FailErr(t, "read the result", w.database.QueryRowContext(t.Context(), `SELECT result_json FROM worker_jobs WHERE id = 'job-1'`).Scan(&raw))
			testutil.FailErr(t, "decode the result", json.Unmarshal([]byte(raw), &stored))
			if !slices.Equal(stored.UnreadFacts, []string{c.fact}) {
				t.Fatalf("the stop recorded unread facts %v, want %s", stored.UnreadFacts, c.fact)
			}
			if parent.card == nil || parent.card.Status != api.WorkerSummaryStatusCanceled || !strings.Contains(parent.card.Envelope, c.fact) {
				t.Fatalf("the coordinator was told %+v", parent.card)
			}
			reader := workerops.NewReader(w.records, queue, nil, nil)
			reading, err := workeroutcomes.ReadParent(t.Context(), workeroutcomes.ReadParentRequest{
				ProjectID: testdbseed.DefaultProjectID, CoordinatorSessionID: "coord", WorkerEnabled: true, Ledger: queue,
				Facts: workeroutcomes.WorkerFactsPort{Records: w.records, Readiness: workeroutcomes.WorkerReadiness(reader.Readiness)},
			})
			testutil.FailErr(t, "read the parent", err)
			if !reading.Known || len(reading.PendingDeliveryJobs) != 0 || len(reading.Workers) != 1 || reading.Workers[0].ScopeMode != api.TaskScopeModeWrite {
				t.Fatalf("the parent reads %+v", reading)
			}
			_, err = w.roster().Board(t.Context(), "coord")
			testutil.FailErr(t, "show the coordinator its workers", err)
		})
	}
}

// A round that an interruption cut into says so to its worker, its coordinator and the person, and
// says when that cannot be read. The worker's next round does not repeat it.
func TestAnInterruptedRoundSaysWhatMayBeMissing(t *testing.T) {
	w := newLaneWorker(t)
	round := w.startRound("job-1")
	lane := *round
	lane.ID = filepath.Base(round.WorkspaceRoot)
	w.recordConnection(round.WorkspaceRoot)
	view := w.liveView(round.WorkspaceRoot)
	mutate(t, view, "checkpoint-A\n")
	w.publish(&lane, view, "cp-A")
	if told := w.missingWork(); told != nil {
		t.Fatalf("before any interruption: %+v", told)
	}
	mutate(t, view, "unsaved\n")

	engine := w.boot()
	w.useRecords(w.records)
	testutil.FailErr(t, "startup recovery", engine.RecoverWorkerViews(t.Context()))
	claimed, err := engine.Queue.Branches.ClaimWorkerBranch(t.Context(), round.ID)
	testutil.FailErr(t, "claim again", err)
	if got := w.readBranch(claimed.WorkspaceRoot, "app.txt"); got != "checkpoint-A\n" {
		t.Fatalf("resumed branch shows %q", got)
	}
	told := w.missingWork()
	if told == nil || !slices.Equal(told.Paths, []string{"app.txt"}) || told.Unread || len(told.Folders) != 1 || !quarantineHolds(t, told.Folders[0], "unsaved\n") {
		t.Fatalf("after the interruption: %+v", told)
	}

	records, err := engine.Recovery.ListInterruptedRecords(lane.ID)
	testutil.FailErr(t, "interrupted records", err)
	record := records[0].QuarantineDir + ".json"
	raw, err := os.ReadFile(record)
	testutil.FailErr(t, "read the record", err)
	testutil.FailErr(t, "damage the record", os.WriteFile(record, []byte("{"), 0o600))
	if told := w.missingWork(); told == nil || !told.Unread {
		t.Fatalf("with an unreadable record: %+v", told)
	}
	testutil.FailErr(t, "restore the record", os.WriteFile(record, raw, 0o600))

	_, err = engine.Queue.Complete(t.Context(), claimed, api.WorkerResult{Status: "complete", Summary: "done"})
	testutil.FailErr(t, "finish the round", err)
	w.startRound("job-2")
	if told := w.missingWork(); told != nil {
		t.Fatalf("in the next round: %+v", told)
	}
}

// missingWork is what the running round's worker and its coordinator are told, which is the same.
func (w *laneWorker) missingWork() *api.WorkerMissingWork {
	w.t.Helper()
	delivery := workermessaging.Delivery{Records: w.records, MissingWork: w.engine.Queue.Branches.MissingWork}
	frame, running, err := delivery.RoundFrame(w.t.Context(), &api.Session{ID: "child", ParentSessionID: "coord", ProjectID: testdbseed.DefaultProjectID})
	testutil.FailErr(w.t, "read the round", err)
	board, err := w.roster().Board(w.t.Context(), "coord")
	testutil.FailErr(w.t, "read the board", err)
	if !running || len(board) != 1 || !reflect.DeepEqual(board[0].MissingWork, frame.MissingWork) {
		w.t.Fatalf("running=%v: the worker is told %+v, the board shows %+v", running, frame.MissingWork, board)
	}
	return frame.MissingWork
}
