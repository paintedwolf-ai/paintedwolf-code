package workerops_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// observedChain drives one worker through rounds that settlement admits after a
// part, and rounds an instruction starts after a finished one.
type observedChain struct {
	queue   *worker.SQLQueue
	tasks   *worker.TaskReads
	records *workerrecords.Store
	svc     *workerops.Service
	coord   workerrecords.Actor
	child   workerrecords.Actor
	worker  string
}

func newObservedChain(t *testing.T) *observedChain {
	t.Helper()
	_, services, records, svc, coord, child, workerID := newOrderedFixture(t)
	c := &observedChain{queue: services.Queue, tasks: services.Tasks, records: records, svc: svc, coord: coord, child: child, worker: workerID}
	c.admit(t, "job-1")
	return c
}

// holdAndAdmit atomically queues the held job and admits its round in one tx.
func (c *observedChain) holdAndAdmit(ctx context.Context, jobID string, admit workerops.RoundAdmitter) (workerrecords.RoundReceipt, error) {
	var rec workerrecords.RoundReceipt
	_, err := c.queue.EnqueueWithRound(ctx, api.WorkerTask{
		Status: api.WorkerStatusHeld,
		ID:     jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		AgentType: "repo-researcher", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
		Prompt: "work", Brief: "initial brief", ExecutionTarget: api.ExecutionTargetLocal,
	}, func(admitCtx context.Context, tx *sql.Tx, id, target string) error {
		var aErr error
		rec, aErr = admit(admitCtx, tx, id, target)
		return aErr
	})
	return rec, err
}

func (c *observedChain) enqueue(t *testing.T, jobID string, status api.WorkerStatus) {
	t.Helper()
	_, err := c.queue.Enqueue(t.Context(), api.WorkerTask{
		Status: status,
		ID:     jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		AgentType: "repo-researcher", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
		Prompt: "work", Brief: "initial brief", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue "+jobID, err)
}

// admit starts a round outside the service, as another instruction would.
func (c *observedChain) admit(t *testing.T, jobID string) {
	t.Helper()
	c.enqueue(t, jobID, api.WorkerStatusPending)
	_, err := c.records.AdmitRound(t.Context(), c.coord, workerrecords.Op{ID: "admit-" + jobID}, c.worker, workerrecords.RoundSpec{
		JobID: jobID, StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "start " + jobID,
	})
	testutil.FailErr(t, "admit "+jobID, err)
}

// settle has the worker read its instructions and complete its running round,
// then delivers the outcome. A partial leg makes settlement admit the next one.
func (c *observedChain) settle(t *testing.T, leg api.CompletionLegStatus) {
	t.Helper()
	claimed := c.claim(t)
	msgs, err := c.records.Messages.History(t.Context(), c.coord, c.worker, 0, 20)
	testutil.FailErr(t, "history", err)
	refs := make([]workerrecords.MessageRef, 0, len(msgs))
	for _, m := range msgs {
		refs = append(refs, workerrecords.MessageRef{WorkerID: c.worker, Seq: m.Seq})
	}
	_, err = c.records.Messages.RecordOutcomes(t.Context(), c.child, workerrecords.MessageOutcomes{Presented: refs}, "resp-"+claimed.ID)
	testutil.FailErr(t, "read instructions", err)
	c.complete(t, claimed, leg)
}

func (c *observedChain) claim(t *testing.T) *api.WorkerTask {
	t.Helper()
	claimed, err := c.queue.ClaimNext(t.Context(), worker.ClaimRequest{
		ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "claim", err)
	return claimed
}

func (c *observedChain) complete(t *testing.T, claimed *api.WorkerTask, leg api.CompletionLegStatus) {
	t.Helper()
	committed, err := c.queue.Complete(t.Context(), claimed, api.WorkerResult{
		Status:           string(api.WorkerSummaryStatusComplete),
		Provenance:       api.WorkerResultProvenanceCompleteLeg,
		CompletionReport: &api.WorkerCompletionReport{LegStatus: leg, Brief: "done"},
	})
	testutil.FailErr(t, "complete", err)
	if !committed {
		t.Fatal("completion did not commit")
	}
	testutil.FailErr(t, "deliver outcome", c.queue.MarkOutcomeDelivered(t.Context(), claimed.ID))
}

func (c *observedChain) instruct(ctx context.Context, observed int64, agent string, enqueue workerops.Enqueuer) (workerops.Receipt, error) {
	return c.svc.Instruct(ctx, c.coord, workerrecords.Op{ID: "instruct"}, workerops.Instruction{
		Worker: "surveyor", Instructions: "check the edge case", AskMode: agent != "", AgentType: agent,
		RoundCheck: workerops.RoundCheckExact, ExpectedRound: observed,
	}, enqueue)
}

func (c *observedChain) stored(t *testing.T) []workerrecords.Message {
	t.Helper()
	msgs, err := c.records.Messages.History(t.Context(), c.coord, c.worker, 0, 20)
	testutil.FailErr(t, "history", err)
	var out []workerrecords.Message
	for _, m := range msgs {
		if m.Body == "check the edge case" {
			out = append(out, m)
		}
	}
	return out
}

// checkOpensRound checks that the worker's newest round is ordinal, that the
// instruction started it, and that it opens with that instruction alone.
func (c *observedChain) checkOpensRound(t *testing.T, ordinal, seq int64) {
	t.Helper()
	rounds, err := c.records.Rounds(t.Context(), c.coord, c.worker)
	testutil.FailErr(t, "rounds", err)
	last := rounds[len(rounds)-1]
	if last.Ordinal != ordinal || last.StartedBy != api.WorkerRoundStartedByInstruction || last.SettledAt != "" {
		t.Fatalf("newest round = %+v, want round %d started by the instruction", last, ordinal)
	}
	frame, ok, err := c.records.RoundFrame(t.Context(), c.child)
	testutil.FailErr(t, "round frame", err)
	if !ok || frame.Ordinal != ordinal || len(frame.Instructions) != 1 || frame.Instructions[0].Seq != seq {
		t.Fatalf("opening = %+v, want instruction %d in round %d", frame, seq, ordinal)
	}
}

// An instruction reaches a round the host admitted after the observed one, and
// refuses when any round between them was started by another instruction. It
// joins that round while it runs, and opens the next one when the round has
// finished or finishes before it was shown.
func TestInstructionFollowsOnlyRoundsSettlementAdmitted(t *testing.T) {
	const partial, complete = api.CompletionLegStatusPartial, api.CompletionLegStatusComplete
	for name, tc := range map[string]struct {
		drive  func(*testing.T, *observedChain)
		live   int64
		admits bool
		starts bool
	}{
		"part delivered":            {func(t *testing.T, c *observedChain) { c.settle(t, partial) }, 2, true, false},
		"two parts delivered":       {func(t *testing.T, c *observedChain) { c.settle(t, partial); c.settle(t, partial) }, 3, true, false},
		"part, then a finished one": {func(t *testing.T, c *observedChain) { c.settle(t, partial); c.settle(t, complete) }, 2, true, true},
		"another instruction":       {func(t *testing.T, c *observedChain) { c.settle(t, complete); c.admit(t, "job-2") }, 2, false, false},
		"part, then instruction":    {func(t *testing.T, c *observedChain) { c.settle(t, partial); c.settle(t, complete); c.admit(t, "job-3") }, 3, false, false},
		"instruction, then a part":  {func(t *testing.T, c *observedChain) { c.settle(t, complete); c.admit(t, "job-2"); c.settle(t, partial) }, 3, false, false},
		"round newer than live one": {func(*testing.T, *observedChain) {}, 1, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			c := newObservedChain(t)
			observed := int64(1)
			if tc.live == 1 {
				observed = 2
			}
			tc.drive(t, c)
			receipt, err := c.instruct(t.Context(), observed, "", func(ctx context.Context, _ workerops.RoundJob, admit workerops.RoundAdmitter) (workerrecords.RoundReceipt, error) {
				if !tc.starts {
					return workerrecords.RoundReceipt{}, errors.New("no new round is expected")
				}
				return c.holdAndAdmit(ctx, "next", admit)
			})
			stored := c.stored(t)
			if tc.admits {
				testutil.FailErr(t, "instruct", err)
				outcome, round := api.WorkerInstructOutcomeQueued, tc.live
				if tc.starts {
					outcome, round = api.WorkerInstructOutcomeStarted, tc.live+1
				}
				if receipt.Outcome != outcome || receipt.Round != round || len(stored) != 1 || stored[0].RoundOrdinal != round {
					t.Fatalf("receipt = %+v, stored = %+v, want %s in round %d", receipt, stored, outcome, round)
				}
				if !tc.starts {
					c.complete(t, c.claim(t), complete)
				}
				c.checkOpensRound(t, tc.live+1, stored[0].Seq)
				return
			}
			var stale *workerops.StaleRoundError
			if !errors.As(err, &stale) || stale.Reason != workerops.StaleRoundChanged || stale.ExpectedRound != observed || stale.ActualRound != tc.live {
				t.Fatalf("err = %v, want a stale round at %d", err, tc.live)
			}
			if len(stored) != 0 {
				t.Fatalf("refused instruction was stored: %+v", stored)
			}
		})
	}
}

// The round is checked in the transaction that sends, so a round another
// instruction starts after the first check still refuses.
func TestInstructionChecksTheObservedRoundWhereItCommits(t *testing.T) {
	t.Run("running round", func(t *testing.T) {
		c := newObservedChain(t)
		moved := false
		c.svc.Agents = func(string) (bool, bool) {
			if !moved {
				moved = true
				c.settle(t, api.CompletionLegStatusComplete)
				c.admit(t, "job-2")
			}
			return false, true
		}
		_, err := c.instruct(t.Context(), 1, "repo-researcher", nil)
		var stale *workerops.StaleRoundError
		if !moved || !errors.As(err, &stale) || stale.ActualRound != 2 || len(c.stored(t)) != 0 {
			t.Fatalf("moved = %v, err = %v, stored = %+v", moved, err, c.stored(t))
		}
	})
}

// Whatever refuses a new round after its job is queued, the job ends, stores no
// message and reports nothing of its own; an admitted round keeps its job.
func TestRefusedRoundEndsItsQueuedJob(t *testing.T) {
	const body = "check the edge case"
	stale := func(err error) bool {
		var moved *workerops.StaleRoundError
		return errors.As(err, &moved) && moved.Reason == workerops.StaleRoundChanged && moved.ActualRound == 2
	}
	is := func(target error) func(error) bool { return func(err error) bool { return errors.Is(err, target) } }
	for name, tc := range map[string]struct {
		body     string
		meantime func(*testing.T, *observedChain)
		refused  func(error) bool
	}{
		"nothing changed":          {body, func(*testing.T, *observedChain) {}, nil},
		"another round is running": {body, func(t *testing.T, c *observedChain) { c.admit(t, "job-2") }, stale},
		"another round has finished": {body, func(t *testing.T, c *observedChain) {
			c.admit(t, "job-2")
			c.settle(t, api.CompletionLegStatusComplete)
		}, stale},
		"the worker was closed": {body, func(t *testing.T, c *observedChain) {
			_, err := c.records.Close(t.Context(), c.coord, workerrecords.Op{ID: "close"}, c.worker, "done")
			testutil.FailErr(t, "close", err)
		}, is(workerrecords.ErrWorkerClosed)},
		"the instruction is too large": {strings.Repeat("a", workerrecords.MaxMessageBodyBytes+1), func(*testing.T, *observedChain) {}, is(workerrecords.ErrMessageTooLarge)},
	} {
		t.Run(name, func(t *testing.T) {
			c := newObservedChain(t)
			c.settle(t, api.CompletionLegStatusComplete)
			_, err := c.svc.Instruct(t.Context(), c.coord, workerrecords.Op{ID: "instruct"}, workerops.Instruction{
				Worker: "surveyor", Instructions: tc.body, RoundCheck: workerops.RoundCheckExact, ExpectedRound: 1,
			}, func(ctx context.Context, _ workerops.RoundJob, admit workerops.RoundAdmitter) (workerrecords.RoundReceipt, error) {
				tc.meantime(t, c)
				return c.holdAndAdmit(ctx, "queued", admit)
			})
			job, ok := c.tasks.Get("queued")
			if tc.refused == nil {
				testutil.FailErr(t, "instruct", err)
				if !ok || job.Status.IsTerminal() || len(c.stored(t)) != 1 {
					t.Fatalf("ok = %v, job = %+v, stored = %+v, want a live job with its instruction", ok, job, c.stored(t))
				}
				return
			}
			if !tc.refused(err) || len(c.stored(t)) != 0 {
				t.Fatalf("err = %v, stored = %+v", err, c.stored(t))
			}
			if ok {
				t.Errorf("refused round left job %+v, want no job stored", job)
			}
			pending, err := c.tasks.ListPendingOutcomes(t.Context())
			testutil.FailErr(t, "pending outcomes", err)
			if slices.ContainsFunc(pending, func(task api.WorkerTask) bool { return task.ID == "queued" }) {
				t.Error("the job that never began reports an outcome")
			}
		})
	}
}
