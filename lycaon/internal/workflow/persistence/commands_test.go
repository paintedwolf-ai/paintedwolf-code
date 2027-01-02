package persistence_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate/runstatetest"
	"github.com/lycaon/lycaon/pkg/api"
)

type countingRunnableNotifier struct {
	calls    int
	onNotify func()
}

func (n *countingRunnableNotifier) NotifyRunnable() {
	n.calls++
	if n.onNotify != nil {
		n.onNotify()
	}
}

func TestWorkflowReleaseWakesWorkerClaimerAfterCommit(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, sqlDB, "session-release", testdbseed.DefaultProjectID)
	store := workflowpersistence.New(sqlDB)
	run := &api.WorkflowRun{
		SessionID: "session-release", WorkflowID: "plan", WorkflowVersion: "1",
		Status: api.WorkflowRunStatusPaused, CurrentPhase: "work",
	}
	testutil.FailErr(t, "create workflow run", runstatetest.Start(t.Context(), store, run, "", nil))
	var observedStatus string
	notifier := &countingRunnableNotifier{
		onNotify: func() {
			testutil.FailErr(t, "read committed status on notify", sqlDB.QueryRowContext(
				t.Context(), `SELECT status FROM workflow_runs WHERE id = ?`, run.ID,
			).Scan(&observedStatus))
		},
	}
	store.Transactions.SetWorkerRunnableNotifier(notifier)
	run.Status, run.UpdatedAt = api.WorkflowRunStatusRunning, time.Now().UTC()
	err := store.Commands.CommitCommand(t.Context(), run, runstate.CommandMutation{
		OperationID: "release-operation", Kind: "resume", InputDigest: "release-digest",
	})
	testutil.FailErr(t, "commit workflow release", err)
	if notifier.calls != 1 {
		t.Fatalf("runnable notifications = %d want 1", notifier.calls)
	}
	if observedStatus != string(api.WorkflowRunStatusRunning) {
		t.Fatalf("status visible during NotifyRunnable = %q, want %q", observedStatus, api.WorkflowRunStatusRunning)
	}
}

func TestCommitCommandReplayPreservesReplayedRevision(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, sqlDB, "session-replay", testdbseed.DefaultProjectID)
	store := workflowpersistence.New(sqlDB)
	run := &api.WorkflowRun{
		SessionID: "session-replay", WorkflowID: "plan", WorkflowVersion: "1",
		Status: api.WorkflowRunStatusPaused, CurrentPhase: "work",
	}
	testutil.FailErr(t, "create workflow run", runstatetest.Start(t.Context(), store, run, "", nil))
	sourceRev := run.Revision

	first := *run
	first.Status, first.UpdatedAt = api.WorkflowRunStatusRunning, time.Now().UTC()
	mut := runstate.CommandMutation{OperationID: "op-resume", Kind: "resume", InputDigest: "digest-resume"}
	testutil.FailErr(t, "first CommitCommand", store.Commands.CommitCommand(t.Context(), &first, mut))
	if first.Revision != sourceRev+1 {
		t.Fatalf("first revision = %d, want %d", first.Revision, sourceRev+1)
	}

	replay := *run
	replay.Revision = sourceRev
	replay.Status, replay.UpdatedAt = api.WorkflowRunStatusRunning, time.Now().UTC()
	testutil.FailErr(t, "replay CommitCommand", store.Commands.CommitCommand(t.Context(), &replay, mut))
	if replay.Revision != first.Revision || replay.Status != first.Status {
		t.Fatalf("replayed run = (rev %d, status %q), want (rev %d, status %q)", replay.Revision, replay.Status, first.Revision, first.Status)
	}
}

type noopTranscript struct{}

func (noopTranscript) AppendMessagesTx(context.Context, *sql.Tx, string, ...api.Message) error {
	return nil
}

func TestCancelActiveTreePausedRunWithNilTeardownEnqueuesReleasedJobEvent(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, sqlDB, "session-tree-cancel", testdbseed.DefaultProjectID)
	store := workflowpersistence.New(sqlDB)
	outbox := eventoutbox.New(sqlDB, nil)
	store.Transactions.SetEventOutbox(outbox)
	store.Transactions.SetSessionPersistence(nil, noopTranscript{})
	run := &api.WorkflowRun{
		SessionID: "session-tree-cancel", WorkflowID: "plan", WorkflowVersion: "1",
		Status: api.WorkflowRunStatusPaused, CurrentPhase: "work",
	}
	testutil.FailErr(t, "create paused workflow run", runstatetest.Start(t.Context(), store, run, "", nil))
	_, err := sqlDB.ExecContext(t.Context(), `UPDATE workflow_runs SET holds_workers = 1 WHERE id = ?`, run.ID)
	testutil.FailErr(t, "hold workers on paused run", err)
	now := timelayout.Format(time.Now().UTC())
	_, err = sqlDB.ExecContext(t.Context(), `
		INSERT INTO worker_jobs (
			id, project_id, parent_session_id, workflow_run_id, agent_type,
			status, prompt, brief, created_at, hold_reason
		) VALUES (?, ?, ?, ?, 'implementer', 'held', 'work', 'brief', ?, 'pause')
	`, "job-released-by-tree-cancel", testdbseed.DefaultProjectID, "session-tree-cancel", run.ID, now)
	testutil.FailErr(t, "insert held worker job", err)

	_, err = store.Commands.CancelActiveTree(
		t.Context(), run, runstate.TreeExit{Reason: "stop", Teardowns: map[string]*runstate.TeardownIntent{run.ID: nil}},
	)
	testutil.FailErr(t, "cancel active tree", err)

	var status, holdReason string
	testutil.FailErr(t, "read released job", sqlDB.QueryRowContext(
		t.Context(), `SELECT status, hold_reason FROM worker_jobs WHERE id = ?`, "job-released-by-tree-cancel",
	).Scan(&status, &holdReason))
	if status != string(api.WorkerStatusPending) || holdReason != "" {
		t.Fatalf("job status=%q hold_reason=%q want pending/empty", status, holdReason)
	}

	var workerEvents int
	testutil.FailErr(t, "count worker outbox events", sqlDB.QueryRowContext(
		t.Context(), `SELECT count(*) FROM event_outbox WHERE topic = ? AND facet = ?`,
		string(api.EventTopicWorker), "job-released-by-tree-cancel",
	).Scan(&workerEvents))
	if workerEvents != 1 {
		t.Fatalf("worker outbox events = %d want 1", workerEvents)
	}
}

func TestCancelActiveTreeReceiptAndPausedWorkerHoldQueries(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "tree-receipt.db")
	testdbseed.InsertSession(t, sqlDB, "session-tree-receipt", testdbseed.DefaultProjectID)
	store := workflowpersistence.New(sqlDB)
	store.Transactions.SetSessionPersistence(nil, noopTranscript{})

	holdsMissing, err := store.Runs.HoldsWorkers(t.Context(), "missing-run")
	testutil.FailErr(t, "HoldsWorkers missing", err)
	if holdsMissing {
		t.Fatal("missing run must not hold workers")
	}

	run := &api.WorkflowRun{
		SessionID: "session-tree-receipt", WorkflowID: "plan", WorkflowVersion: "1",
		Status: api.WorkflowRunStatusPaused, CurrentPhase: "work",
	}
	testutil.FailErr(t, "create paused workflow run", runstatetest.Start(t.Context(), store, run, "", nil))
	_, err = sqlDB.ExecContext(t.Context(), `UPDATE workflow_runs SET holds_workers = 1 WHERE id = ?`, run.ID)
	testutil.FailErr(t, "mark holds_workers", err)

	held, err := store.Runs.HoldsWorkers(t.Context(), run.ID)
	testutil.FailErr(t, "HoldsWorkers paused", err)
	if !held {
		t.Fatal("expected paused run to hold workers")
	}
	pausedRuns, err := store.Runs.ListPausedHoldingWorkers(t.Context())
	testutil.FailErr(t, "ListPausedHoldingWorkers", err)
	if len(pausedRuns) != 1 || pausedRuns[0].ID != run.ID {
		t.Fatalf("ListPausedHoldingWorkers = %+v, want [%s]", pausedRuns, run.ID)
	}

	_, err = store.Commands.CancelActiveTree(t.Context(), run, runstate.TreeExit{Reason: "stop tree"})
	testutil.FailErr(t, "cancel active tree", err)

	digest, err := runstate.CommandDigest("cancel", runstate.CancelCommandPayload{Reason: "stop tree", Boundary: true})
	testutil.FailErr(t, "digest", err)
	replayed, ok, err := store.Commands.ReplayCommand(t.Context(), run.ID, run.Revision, "cancel", digest)
	testutil.FailErr(t, "ReplayCommand", err)
	if !ok || replayed == nil || replayed.Status != api.WorkflowRunStatusCanceled {
		t.Fatalf("replayed = (%+v, ok=%v), want canceled receipt", replayed, ok)
	}
}

func TestCancelActiveTreeAfterAnInterveningWrite(t *testing.T) {
	for _, tc := range []struct {
		name     string
		reviewed bool
		want     api.WorkflowRunStatus
	}{
		{name: "without a reviewed revision", want: api.WorkflowRunStatusCanceled},
		{name: "with a reviewed revision", reviewed: true, want: api.WorkflowRunStatusRunning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sqlDB := testdbfixture.Open(t, "store.db")
			testdbseed.InsertSession(t, sqlDB, "session-intervening", testdbseed.DefaultProjectID)
			store := workflowpersistence.New(sqlDB)
			store.Transactions.SetSessionPersistence(nil, noopTranscript{})
			run := &api.WorkflowRun{
				SessionID: "session-intervening", WorkflowID: "plan", WorkflowVersion: "1",
				Status: api.WorkflowRunStatusRunning, CurrentPhase: "work",
			}
			testutil.FailErr(t, "create workflow run", runstatetest.Start(t.Context(), store, run, "", nil))
			read := *run
			testutil.FailErr(t, "intervening write", store.State.UpdateVars(t.Context(), run, "", map[string]any{"note": "later"}))

			ctx := t.Context()
			if tc.reviewed {
				ctx = runstate.WithExpectedRevision(ctx, read.Revision)
			}
			_, err := store.Commands.CancelActiveTree(ctx, &read, runstate.TreeExit{Reason: "stop"})
			if conflict := errors.Is(err, runstate.ErrRevisionConflict); conflict != tc.reviewed || (err != nil && !conflict) {
				t.Fatalf("CancelActiveTree error = %v, want conflict %v", err, tc.reviewed)
			}
			current, err := store.Runs.Get(t.Context(), run.ID)
			testutil.FailErr(t, "read run", err)
			if current.Status != tc.want {
				t.Fatalf("run status = %s, want %s", current.Status, tc.want)
			}
		})
	}
}
