package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPrerequisitesWaitForPromotedSuccessfulOutput(t *testing.T) {

	var q WorkerQueue
	var transition func(string, string, api.WorkerMergeStatus)

	database := testdbfixture.Open(t, "workers.db")
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	queueServices := NewSQLServices(database, 2)
	queue := queueServices.Queue
	q = queue
	transition = func(id, status string, merge api.WorkerMergeStatus) {
		_, err := database.ExecContext(t.Context(), `UPDATE worker_jobs SET status='complete', result_json=json_object('status',?), merge_status=? WHERE id=?`, status, string(merge), id)
		testutil.FailErr(t, "set producer outcome", err)
	}

	producer := api.WorkerTask{WorkspacePath: t.TempDir(), ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, Prompt: "produce module", Brief: "produce module", AgentType: "implementer", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}
	id, err := q.Enqueue(t.Context(), producer)
	testutil.FailErr(t, "enqueue producer", err)
	consumer := producer
	consumer.Brief = "integrate"
	consumer.AfterWorkers = []string{id}
	cid, err := q.Enqueue(t.Context(), consumer)
	testutil.FailErr(t, "enqueue consumer", err)
	claim, err := q.ClaimNext(t.Context(), ClaimRequest{})
	testutil.FailErr(t, "claim producer", err)
	if claim.ID != id {
		t.Fatalf("claimed %s before producer %s", claim.ID, id)
	}
	transition(id, "complete", api.WorkerMergeStatusPending)
	if task, err := q.ClaimNext(t.Context(), ClaimRequest{}); !errors.Is(err, ErrNoPendingJobs) {
		t.Fatalf("premature consumer claim: %+v, %v", task, err)
	}
	transition(id, "complete", api.WorkerMergeStatusMerged)
	claim, err = q.ClaimNext(t.Context(), ClaimRequest{})
	testutil.FailErr(t, "claim ready consumer", err)
	if claim.ID != cid {
		t.Fatalf("claimed %s, want consumer %s", claim.ID, cid)
	}

	for _, outcome := range []struct {
		status string
		merge  api.WorkerMergeStatus
	}{{"partial", api.WorkerMergeStatusMerged}, {"complete", api.WorkerMergeStatusRejected}, {"canceled", api.WorkerMergeStatusAborted}} {
		pid, err := q.Enqueue(t.Context(), producer)
		testutil.FailErr(t, "enqueue unusable producer", err)
		consumer.AfterWorkers = []string{pid}
		first, err := q.Enqueue(t.Context(), consumer)
		testutil.FailErr(t, "enqueue blocked consumer", err)
		consumer.AfterWorkers = []string{first}
		second, err := q.Enqueue(t.Context(), consumer)
		testutil.FailErr(t, "enqueue downstream consumer", err)
		if outcome.status == "canceled" {
			testutil.FailErr(t, "cancel producer", q.Cancel(t.Context(), pid, &api.WorkerResult{Status: "canceled"}))
		} else {
			transition(pid, outcome.status, outcome.merge)
		}
		// An unusable producer leaves its consumers waiting for the
		// coordinator to replace or withdraw them; nothing cancels them.
		_, err = q.RecoverExpiredClaims(t.Context())
		testutil.FailErr(t, "recover", err)
		if claim, err := q.ClaimNext(t.Context(), ClaimRequest{}); !errors.Is(err, ErrNoPendingJobs) || claim != nil {
			t.Fatalf("claimed a blocked consumer: %+v, %v", claim, err)
		}
		for _, blocked := range []string{first, second} {
			task, ok := queueServices.Tasks.Get(blocked)
			if !ok || task.Status != api.WorkerStatusPending {
				t.Fatalf("blocked consumer %s: %+v", blocked, task)
			}
			testutil.FailErr(t, "withdraw blocked consumer", q.Cancel(t.Context(), blocked, &api.WorkerResult{Status: "canceled"}))
		}
	}

}

func TestPrerequisitesRejectCrossSessionAndResumedConsumers(t *testing.T) {
	q := newTestQueue(t, 2, testdbseed.DefaultProjectID, "old-child", "other", "parent")
	producer := api.WorkerTask{AgentType: "implementer", ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, Prompt: "fixture", Brief: "fixture"}
	id, err := q.Enqueue(t.Context(), producer)
	testutil.FailErr(t, "enqueue producer", err)
	for _, task := range []api.WorkerTask{
		{ParentSessionID: "other", ProjectID: producer.ProjectID, AfterWorkers: []string{id}},
		{ParentSessionID: "parent", ProjectID: producer.ProjectID, AfterWorkers: []string{id}, ChildSessionID: "old-child"},
		{ParentSessionID: "parent", ProjectID: producer.ProjectID, AfterWorkers: []string{id, id}},
	} {
		task.AgentType = "implementer"
		task.Prompt = "fixture"
		task.Brief = "fixture"
		if _, err := q.Enqueue(t.Context(), task); err == nil {
			t.Fatalf("accepted invalid prerequisites: %+v", task)
		}
	}
}

func TestConsumerCapturesPrimaryAfterProducerPromotion(t *testing.T) {
	canonical := t.TempDir()
	database := testdbfixture.Open(t, "workers.db")
	projects := project.NewSQLRegistry(database)
	p, err := projects.Create(t.Context(), project.CreateParams{Roots: []project.AttachRootParams{{Path: canonical, Label: "app"}}})
	testutil.FailErr(t, "create project", err)
	testdbseed.InsertSession(t, database, "parent", p.ID)
	q := newTestQueueOnDatabase(database, 2)
	q.Branches.SetProjectStore(projects)
	q.Branches.SetWorkerWorkspaceManager(workspace.NewManager(filepath.Join(db.DataDir(q.store.db), "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{}))
	producer := api.WorkerTask{ProjectID: p.ID, WorkspaceRootID: p.Roots[0].ID, WorkspacePath: canonical, ParentSessionID: "parent", AgentType: "implementer", Prompt: "produce", Brief: "produce", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}
	id, err := q.Enqueue(t.Context(), producer)
	testutil.FailErr(t, "enqueue producer", err)
	consumer := producer
	consumer.AfterWorkers = []string{id}
	cid, err := q.Enqueue(t.Context(), consumer)
	testutil.FailErr(t, "enqueue consumer", err)
	if _, err := q.Branches.ClaimWorkerBranch(t.Context(), cid); !errors.Is(err, ErrWorkerPrerequisitesPending) {
		t.Fatalf("premature snapshot: %v", err)
	}
	testutil.FailErr(t, "land producer output", os.WriteFile(filepath.Join(canonical, "producer.go"), []byte("package producer\n"), 0600))
	_, err = q.store.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status='complete', result_json='{"status":"complete"}', merge_status='merged' WHERE id=?`, id)
	testutil.FailErr(t, "complete promoted producer", err)
	branch, err := q.Branches.ClaimWorkerBranch(t.Context(), cid)
	testutil.FailErr(t, "snapshot ready consumer", err)
	body, err := os.ReadFile(filepath.Join(branch.WorkspaceRoot, "producer.go"))
	testutil.FailErr(t, "read producer module in consumer", err)
	if string(body) != "package producer\n" {
		t.Fatalf("consumer snapshot: %q", body)
	}
	testutil.FailErr(t, "later primary edit", os.WriteFile(filepath.Join(canonical, "producer.go"), []byte("package later\n"), 0600))
	again, err := q.Branches.ClaimWorkerBranch(t.Context(), cid)
	testutil.FailErr(t, "reuse consumer snapshot", err)
	body, err = os.ReadFile(filepath.Join(again.WorkspaceRoot, "producer.go"))
	testutil.FailErr(t, "read stable snapshot", err)
	if string(body) != "package producer\n" {
		t.Fatal("consumer snapshot changed after start")
	}
}

func TestProducerPromotionPublishesConsumerReadiness(t *testing.T) {
	database := testdbfixture.Open(t, "events.db")
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	queueServices := NewSQLServices(database, 2)
	queue := queueServices.Queue
	queue.SetEventOutbox(eventoutbox.New(database, nil))
	producer := api.WorkerTask{WorkspacePath: t.TempDir(), ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, Prompt: "produce", Brief: "produce", AgentType: "implementer", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}
	id, err := queue.Enqueue(t.Context(), producer)
	testutil.FailErr(t, "enqueue producer", err)
	consumer := producer
	consumer.AfterWorkers = []string{id}
	cid, err := queue.Enqueue(t.Context(), consumer)
	testutil.FailErr(t, "enqueue consumer", err)
	_, err = database.ExecContext(t.Context(), `UPDATE worker_jobs SET status='complete', result_json='{"status":"complete"}' WHERE id=?`, id)
	testutil.FailErr(t, "complete producer", err)
	testdbseed.SetWorkerMergeStatus(t, database, id, api.WorkerMergeStatusPending)
	testutil.FailErr(t, "promote producer", queueServices.Promotions.SetMergeStatuses(t.Context(), []MergeStatusUpdate{{JobID: id, Status: api.WorkerMergeStatusMerged}}))
	var state string
	err = database.QueryRowContext(t.Context(), `SELECT json_extract(data_json,'$.dependencies[0].state') FROM event_outbox WHERE topic='worker' AND facet=? ORDER BY id DESC LIMIT 1`, cid).Scan(&state)
	testutil.FailErr(t, "read consumer event", err)
	if state != "ready" {
		t.Fatalf("consumer readiness = %q", state)
	}
}

func TestWorkerMergeStatusBoundaryReadsAndWrites(t *testing.T) {
	database := testdbfixture.Open(t, "workers.db")
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	services := NewSQLServices(database, 2)
	q := services.Queue
	prom := services.Promotions
	ctx := t.Context()

	producer := api.WorkerTask{
		WorkspacePath:   t.TempDir(),
		ParentSessionID: "parent",
		ProjectID:       testdbseed.DefaultProjectID,
		Prompt:          "produce",
		Brief:           "produce",
		AgentType:       "implementer",
		Scope:           &api.TaskScope{Mode: api.TaskScopeModeWrite},
	}
	producerID, err := q.Enqueue(ctx, producer)
	testutil.FailErr(t, "enqueue producer", err)

	consumer := producer
	consumer.Brief = "consume"
	consumer.AfterWorkers = []string{producerID}
	consumerID, err := q.Enqueue(ctx, consumer)
	testutil.FailErr(t, "enqueue consumer", err)

	if err := prom.SetMergeStatuses(ctx, []MergeStatusUpdate{{JobID: producerID, Status: api.WorkerMergeStatus("bogus_status")}}); err == nil {
		t.Fatal("SetMergeStatuses accepted unknown status; expected error")
	}

	row, err := db.New(database).GetWorkerJob(ctx, producerID)
	testutil.FailErr(t, "get producer row", err)
	task, err := (jobstate.Reader{}).FromRow(ctx, database, row)
	testutil.FailErr(t, "FromRow empty merge_status", err)
	if task.MergeStatus != "" {
		t.Fatalf("expected empty MergeStatus for NULL/absent column, got %q", task.MergeStatus)
	}

	statuses := api.AllWorkerMergeStatusValues()
	if len(statuses) == 0 {
		t.Fatal("no persisted merge states to round-trip")
	}
	for _, valid := range statuses {
		testdbseed.SetWorkerMergeStatus(t, database, producerID, api.WorkerMergeStatusPending)
		testutil.FailErr(t, "set valid merge status", prom.SetMergeStatuses(ctx, []MergeStatusUpdate{{JobID: producerID, Status: valid}}))
		row, err := db.New(database).GetWorkerJob(ctx, producerID)
		testutil.FailErr(t, "get producer row", err)
		got, err := (jobstate.Reader{}).FromRow(ctx, database, row)
		testutil.FailErr(t, "FromRow valid merge_status", err)
		if got.MergeStatus != valid {
			t.Fatalf("FromRow MergeStatus = %q, want %q", got.MergeStatus, valid)
		}
	}

	_, err = database.ExecContext(ctx, `UPDATE worker_jobs SET status='complete', merge_status='corrupt_persisted' WHERE id=?`, producerID)
	testutil.FailErr(t, "inject corrupt merge_status", err)
	badRow, err := db.New(database).GetWorkerJob(ctx, producerID)
	testutil.FailErr(t, "get corrupt producer row", err)
	if _, err := (jobstate.Reader{}).FromRow(ctx, database, badRow); err == nil {
		t.Fatal("FromRow accepted unknown persisted merge_status on task; expected error")
	}

	consumerRow, err := db.New(database).GetWorkerJob(ctx, consumerID)
	testutil.FailErr(t, "get consumer row", err)
	waiting, err := (jobstate.Reader{}).FromRow(ctx, database, consumerRow)
	testutil.FailErr(t, "read waiting job", err)
	if waiting.Failure == nil || waiting.Failure.Message == "" || len(waiting.Dependencies) != 1 ||
		waiting.Dependencies[0].WorkerID != producerID || waiting.Dependencies[0].State != api.WorkerDependencyStateBlocked {
		t.Fatalf("missing refusal for unknown prerequisite merge status: %+v", waiting)
	}
}

func TestDamagedEventRollsBackOnlyTheAffectedClaim(t *testing.T) {
	for _, damage := range []string{"candidate", "dependent"} {
		t.Run(damage, func(t *testing.T) {
			ctx := t.Context()
			database := testdbfixture.Open(t, "events.db")
			testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
			q := NewSQLServices(database, 2).Queue
			q.SetEventOutbox(eventoutbox.New(database, nil))
			root := t.TempDir()
			enqueue := func(after ...string) string {
				id, err := q.Enqueue(ctx, api.WorkerTask{WorkspacePath: root, ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, Prompt: "review module", Brief: "review module", AgentType: "implementer", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, AfterWorkers: after})
				testutil.FailErr(t, "enqueue", err)
				return id
			}
			first := enqueue()
			bad := first
			if damage == "dependent" {
				bad = enqueue(first)
			}
			_, err := database.ExecContext(ctx, `UPDATE worker_jobs SET merge_status='typo' WHERE id=?`, bad)
			testutil.FailErr(t, "damage event source", err)
			if job, err := q.ClaimNext(ctx, ClaimRequest{}); job != nil || !errors.Is(err, jobstate.ErrUnreadableAssignment) {
				t.Fatalf("unreported event failure: %+v %v", job, err)
			}
			other := enqueue()
			if job, err := q.ClaimNext(ctx, ClaimRequest{}); err != nil || job == nil || job.ID != other {
				t.Fatalf("independent claim: %+v %v", job, err)
			}
			var status string
			var attempts int
			testutil.FailErr(t, "inspect rollback", database.QueryRowContext(ctx, `SELECT status,(SELECT count(*) FROM worker_attempts WHERE worker_job_id=worker_jobs.id) FROM worker_jobs WHERE id=?`, first).Scan(&status, &attempts))
			if status != "pending" || attempts != 0 {
				t.Fatalf("rolled back claim: %s with %d attempts", status, attempts)
			}
		})
	}
}

// Invariant I28 (reproducing queue-level test): a producer whose earlier
// results landed and whose final complete round changed nothing (aborted)
// releases its dependents. While an earlier result still has open or shelved
// changes, the dependent stays held as waiting, and landing that earlier result
// publishes the dependent's ready event and releases it.
func TestDependentReleasesWhenFinalCompleteRoundChangedNothing(t *testing.T) {
	database := testdbfixture.Open(t, "events.db")
	testdbseed.InsertSession(t, database, "coord", testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, database, "child-p", "coord")
	svc := NewSQLServices(database, 2)
	q := svc.Queue
	q.SetEventOutbox(eventoutbox.New(database, nil))
	records := workerrecords.New(database)
	queries := db.New(database)
	now := timelayout.Format(time.Now().UTC())

	// Seed a long-lived write producer worker with Round 1 (changed files, open)
	// and Round 2 (complete, changed nothing -> aborted).
	rootDir := t.TempDir()
	writeScope := &api.TaskScope{Mode: api.TaskScopeModeWrite}
	r1ID, err := q.Enqueue(t.Context(), api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child-p",
		WorkspacePath: rootDir, AgentType: "implementer", Scope: writeScope,
		Prompt: "round 1", Brief: "round 1",
	})
	testutil.FailErr(t, "enqueue r1", err)
	workerID := seedProducerWorker(t, database, "coord", "child-p", "producer", "write", now)
	seedRoundRow(t, database, workerID, 1, r1ID, now, true, "cp-1")
	setJobState(t, database, r1ID, api.WorkerStatusComplete, "complete", api.WorkerMergeStatusPending, now)
	seedResultRow(t, database, "res-r1", r1ID, "complete", now)

	r2ID, err := q.Enqueue(t.Context(), api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child-p",
		WorkspacePath: rootDir, AgentType: "implementer", Scope: writeScope,
		Prompt: "round 2", Brief: "round 2",
	})
	testutil.FailErr(t, "enqueue r2", err)
	seedRoundRow(t, database, workerID, 2, r2ID, now, true, "")
	setJobState(t, database, r2ID, api.WorkerStatusComplete, "complete", api.WorkerMergeStatusAborted, now)
	seedResultRow(t, database, "res-r2", r2ID, "complete", now)

	depID, err := q.Enqueue(t.Context(), api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord",
		WorkspacePath: rootDir, AgentType: "repo-researcher",
		Scope:  &api.TaskScope{Mode: api.TaskScopeModeRead},
		Prompt: "consume", Brief: "consume", AfterWorkers: []string{r1ID},
	})
	testutil.FailErr(t, "enqueue dependent", err)

	// Round 1 still has open changes: dependent must stay held (waiting), never blocked.
	assertDependentState(t, q, queries, records, depID, false, "waiting", false)

	// Shelving Round 1 still holds the dependent and raises a shelved notice.
	_, err = queries.SetWorkerResultChangeState(t.Context(), db.SetWorkerResultChangeStateParams{
		ResultID: "res-r1", WorkerID: workerID, ChangeState: "shelved",
		OperationID: "shelve-r1", ShelveReason: "hold for review", ChangedAt: db.NullString(now),
	})
	testutil.FailErr(t, "shelve r1", err)
	assertDependentState(t, q, queries, records, depID, false, "waiting", true)

	// Landing Round 1 satisfies the producer's assignment even though Round 2 is aborted.
	_, err = queries.DisposeWorkerResultsByJob(t.Context(), db.DisposeWorkerResultsByJobParams{
		JobID: r1ID, ChangeState: "landed", OperationID: "land-r1", ChangedAt: db.NullString(now),
	})
	testutil.FailErr(t, "dispose r1 landed", err)
	testutil.FailErr(t, "mark r1 merged", svc.Promotions.SetMergeStatus(t.Context(), r1ID, api.WorkerMergeStatusMerged))

	var eventState string
	err = database.QueryRowContext(t.Context(), `SELECT json_extract(data_json,'$.dependencies[0].state') FROM event_outbox WHERE topic='worker' AND facet=? ORDER BY id DESC LIMIT 1`, depID).Scan(&eventState)
	testutil.FailErr(t, "read dependent event", err)
	if eventState != "ready" {
		t.Fatalf("dependent outbox event state = %q, want ready", eventState)
	}

	assertDependentState(t, q, queries, records, depID, true, "ready", false)
	claimed, err := q.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim released dependent", err)
	if claimed.ID != depID {
		t.Fatalf("claimed %s, want dependent %s", claimed.ID, depID)
	}
}

// Round 1 rejected followed by round 2 complete with no
// changes must hold the dependent as blocked/rejected, not release it. A later
// round whose changes land releases it.
func TestRejectedEarlierRoundDoesNotReleaseDependentAfterNoChangeFinalRound(t *testing.T) {
	database := testdbfixture.Open(t, "workers.db")
	testdbseed.InsertSession(t, database, "coord", testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, database, "child-p", "coord")
	svc := NewSQLServices(database, 2)
	q := svc.Queue
	records := workerrecords.New(database)
	queries := db.New(database)
	now := timelayout.Format(time.Now().UTC())

	rootDir := t.TempDir()
	writeScope := &api.TaskScope{Mode: api.TaskScopeModeWrite}
	r1ID, err := q.Enqueue(t.Context(), api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child-p",
		WorkspacePath: rootDir, AgentType: "implementer", Scope: writeScope,
		Prompt: "round 1", Brief: "round 1",
	})
	testutil.FailErr(t, "enqueue r1", err)
	workerID := seedProducerWorker(t, database, "coord", "child-p", "producer", "write", now)
	seedRoundRow(t, database, workerID, 1, r1ID, now, true, "cp-1")
	setJobState(t, database, r1ID, api.WorkerStatusComplete, "complete", api.WorkerMergeStatusRejected, now)
	seedResultRow(t, database, "res-r1", r1ID, "complete", now)
	_, err = queries.SetWorkerResultChangeState(t.Context(), db.SetWorkerResultChangeStateParams{
		ResultID: "res-r1", WorkerID: workerID, ChangeState: "rejected",
		OperationID: "rej-r1", ChangedAt: db.NullString(now),
	})
	testutil.FailErr(t, "reject r1", err)

	r2ID, err := q.Enqueue(t.Context(), api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child-p",
		WorkspacePath: rootDir, AgentType: "implementer", Scope: writeScope,
		Prompt: "round 2", Brief: "round 2",
	})
	testutil.FailErr(t, "enqueue r2", err)
	seedRoundRow(t, database, workerID, 2, r2ID, now, true, "")
	setJobState(t, database, r2ID, api.WorkerStatusComplete, "complete", api.WorkerMergeStatusAborted, now)
	seedResultRow(t, database, "res-r2", r2ID, "complete", now)

	depID, err := q.Enqueue(t.Context(), api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord",
		WorkspacePath: rootDir, AgentType: "repo-researcher",
		Scope:  &api.TaskScope{Mode: api.TaskScopeModeRead},
		Prompt: "consume", Brief: "consume", AfterWorkers: []string{r1ID},
	})
	testutil.FailErr(t, "enqueue dependent", err)

	assertDependentState(t, q, queries, records, depID, false, "blocked", true)
	blocked, err := queries.ListBlockedWorkerPrerequisites(t.Context())
	testutil.FailErr(t, "ListBlockedWorkerPrerequisites", err)
	gotReason := ""
	for _, b := range blocked {
		if b.ConsumerID == depID {
			gotReason = b.Reason
		}
	}
	if gotReason != "rejected" {
		t.Fatalf("blocked reason = %q, want rejected", gotReason)
	}

	// Round 3 produces new changes that land, followed by Round 4 with no changes.
	r3ID, err := q.Enqueue(t.Context(), api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child-p",
		WorkspacePath: rootDir, AgentType: "implementer", Scope: writeScope,
		Prompt: "round 3", Brief: "round 3",
	})
	testutil.FailErr(t, "enqueue r3", err)
	seedRoundRow(t, database, workerID, 3, r3ID, now, true, "cp-3")
	setJobState(t, database, r3ID, api.WorkerStatusComplete, "complete", api.WorkerMergeStatusMerged, now)
	seedResultRow(t, database, "res-r3", r3ID, "complete", now)
	_, err = queries.SetWorkerResultChangeState(t.Context(), db.SetWorkerResultChangeStateParams{
		ResultID: "res-r3", WorkerID: workerID, ChangeState: "landed",
		OperationID: "land-r3", ChangedAt: db.NullString(now),
	})
	testutil.FailErr(t, "land r3", err)

	r4ID, err := q.Enqueue(t.Context(), api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child-p",
		WorkspacePath: rootDir, AgentType: "implementer", Scope: writeScope,
		Prompt: "round 4", Brief: "round 4",
	})
	testutil.FailErr(t, "enqueue r4", err)
	seedRoundRow(t, database, workerID, 4, r4ID, now, true, "")
	setJobState(t, database, r4ID, api.WorkerStatusComplete, "complete", api.WorkerMergeStatusAborted, now)
	seedResultRow(t, database, "res-r4", r4ID, "complete", now)

	assertDependentState(t, q, queries, records, depID, true, "ready", false)
}

// A shelved result raises a one-time "shelved" notice
// instead of holding dependents silently, and landing the shelved result
// releases the dependent.
func TestShelvedResultNotifiesOnceAndLandingReleasesDependent(t *testing.T) {
	database := testdbfixture.Open(t, "workers.db")
	testdbseed.InsertSession(t, database, "coord", testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, database, "child-p", "coord")
	svc := NewSQLServices(database, 2)
	q := svc.Queue
	queries := db.New(database)
	now := timelayout.Format(time.Now().UTC())

	rootDir := t.TempDir()
	writeScope := &api.TaskScope{Mode: api.TaskScopeModeWrite}
	r1ID, err := q.Enqueue(t.Context(), api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child-p",
		WorkspacePath: rootDir, AgentType: "implementer", Scope: writeScope,
		Prompt: "round 1", Brief: "round 1",
	})
	testutil.FailErr(t, "enqueue r1", err)
	workerID := seedProducerWorker(t, database, "coord", "child-p", "producer", "write", now)
	seedRoundRow(t, database, workerID, 1, r1ID, now, true, "cp-1")
	setJobState(t, database, r1ID, api.WorkerStatusComplete, "complete", api.WorkerMergeStatusPending, now)
	seedResultRow(t, database, "res-r1", r1ID, "complete", now)
	_, err = queries.SetWorkerResultChangeState(t.Context(), db.SetWorkerResultChangeStateParams{
		ResultID: "res-r1", WorkerID: workerID, ChangeState: "shelved",
		OperationID: "shelve-r1", ShelveReason: "hold for review", ChangedAt: db.NullString(now),
	})
	testutil.FailErr(t, "shelve r1", err)

	depID, err := q.Enqueue(t.Context(), api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord",
		WorkspacePath: rootDir, AgentType: "repo-researcher",
		Scope:  &api.TaskScope{Mode: api.TaskScopeModeRead},
		Prompt: "consume", Brief: "consume", AfterWorkers: []string{r1ID},
	})
	testutil.FailErr(t, "enqueue dependent", err)

	var notices []string
	bp := &BlockedPrerequisites{
		List: func(ctx context.Context) ([]BlockedPrerequisite, error) {
			rows, err := queries.ListBlockedWorkerPrerequisites(ctx)
			out := make([]BlockedPrerequisite, 0, len(rows))
			for _, r := range rows {
				out = append(out, BlockedPrerequisite{ConsumerJobID: r.ConsumerID, ProducerJobID: r.ProducerJobID, Reason: r.Reason})
			}
			return out, err
		},
		Jobs: svc.Tasks,
		Notify: func(_ context.Context, _, consumer, _, reason string) {
			notices = append(notices, consumer+":"+reason)
		},
	}
	bp.Check(t.Context())
	bp.Check(t.Context())
	if len(notices) != 1 || notices[0] != depID+":shelved" {
		t.Fatalf("notices = %v, want [%s:shelved]", notices, depID)
	}

	// Landing the shelved result clears the block and releases the dependent.
	_, err = queries.DisposeWorkerResultsByJob(t.Context(), db.DisposeWorkerResultsByJobParams{
		JobID: r1ID, ChangeState: "landed", OperationID: "land-r1", ChangedAt: db.NullString(now),
	})
	testutil.FailErr(t, "land r1", err)
	testutil.FailErr(t, "mark r1 merged", svc.Promotions.SetMergeStatus(t.Context(), r1ID, api.WorkerMergeStatusMerged))

	bp.Check(t.Context())
	claimed, err := q.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim released dependent", err)
	if claimed.ID != depID {
		t.Fatalf("claimed %s, want dependent %s", claimed.ID, depID)
	}
}

type assignmentRoundSpec struct {
	mode       api.TaskScopeMode
	status     api.WorkerStatus
	resStatus  string
	merge      api.WorkerMergeStatus
	settled    bool
	checkpoint string
	changeDisp string // "", "shelved", "landed", "rejected"
}

type readinessParityScenario struct {
	name      string
	jobOnly   bool
	closed    bool
	rounds    []assignmentRoundSpec
	wantBlock string // "", "failed", "rejected", "closed"
}

func buildReadinessParityScenarios() []readinessParityScenario {
	var scenarios []readinessParityScenario

	// 1. Job-only producers across modes, statuses, result statuses, and merge statuses.
	for _, mode := range []api.TaskScopeMode{api.TaskScopeModeRead, api.TaskScopeModeWrite} {
		for _, status := range []api.WorkerStatus{api.WorkerStatusPending, api.WorkerStatusRunning, api.WorkerStatusComplete, api.WorkerStatusFailed, api.WorkerStatusCanceled} {
			for _, resStatus := range []string{"complete", "open", "partial"} {
				merges := []api.WorkerMergeStatus{""}
				if mode == api.TaskScopeModeWrite {
					merges = []api.WorkerMergeStatus{
						api.WorkerMergeStatusPending, api.WorkerMergeStatusMerged,
						api.WorkerMergeStatusAborted, api.WorkerMergeStatusRejected, api.WorkerMergeStatusOrphaned,
					}
				}
				for _, merge := range merges {
					wantBlock := ""
					switch status {
					case api.WorkerStatusFailed, api.WorkerStatusCanceled:
						wantBlock = "failed"
					case api.WorkerStatusComplete:
						if resStatus != "complete" && resStatus != "open" {
							wantBlock = "failed"
						} else if mode == api.TaskScopeModeWrite && (merge == api.WorkerMergeStatusRejected || merge == api.WorkerMergeStatusOrphaned) {
							wantBlock = "rejected"
						}
					case api.WorkerStatusPending, api.WorkerStatusRunning, api.WorkerStatusWaiting, api.WorkerStatusHeld:
					}
					scenarios = append(scenarios, readinessParityScenario{
						name:    fmt.Sprintf("job-only/%s/%s/%s/%s", mode, status, resStatus, merge),
						jobOnly: true,
						rounds: []assignmentRoundSpec{{
							mode: mode, status: status, resStatus: resStatus, merge: merge, settled: true,
						}},
						wantBlock: wantBlock,
					})
				}
			}
		}
	}

	// 2. Multi-round long-lived producers: earlier round states x final round states x open/closed.
	earlierOptions := []struct {
		label      string
		resStatus  string
		merge      api.WorkerMergeStatus
		checkpoint string
		disp       string
	}{
		{"r1-open", "partial", api.WorkerMergeStatusPending, "cp-1", ""},
		{"r1-shelved", "partial", api.WorkerMergeStatusPending, "cp-1", "shelved"},
		{"r1-landed", "partial", api.WorkerMergeStatusMerged, "cp-1", "landed"},
		{"r1-rejected", "complete", api.WorkerMergeStatusRejected, "cp-1", "rejected"},
		{"r1-nochange", "partial", api.WorkerMergeStatusAborted, "", ""},
	}
	finalOptions := []struct {
		label      string
		status     api.WorkerStatus
		resStatus  string
		merge      api.WorkerMergeStatus
		settled    bool
		checkpoint string
		disp       string
	}{
		{"r2-unsettled-pending", api.WorkerStatusPending, "", "", false, "", ""},
		{"r2-unsettled-running", api.WorkerStatusRunning, "", "", false, "", ""},
		{"r2-complete-aborted", api.WorkerStatusComplete, "complete", api.WorkerMergeStatusAborted, true, "", ""},
		{"r2-open-aborted", api.WorkerStatusComplete, "open", api.WorkerMergeStatusAborted, true, "", ""},
		{"r2-complete-merged", api.WorkerStatusComplete, "complete", api.WorkerMergeStatusMerged, true, "cp-2", "landed"},
		{"r2-complete-pending", api.WorkerStatusComplete, "complete", api.WorkerMergeStatusPending, true, "cp-2", ""},
		{"r2-complete-shelved", api.WorkerStatusComplete, "complete", api.WorkerMergeStatusPending, true, "cp-2", "shelved"},
		{"r2-complete-rejected", api.WorkerStatusComplete, "complete", api.WorkerMergeStatusRejected, true, "cp-2", "rejected"},
		{"r2-complete-orphaned", api.WorkerStatusComplete, "complete", api.WorkerMergeStatusOrphaned, true, "cp-2", "rejected"},
		{"r2-partial-merged", api.WorkerStatusComplete, "partial", api.WorkerMergeStatusMerged, true, "cp-2", "landed"},
		{"r2-partial-aborted", api.WorkerStatusComplete, "partial", api.WorkerMergeStatusAborted, true, "", ""},
		{"r2-failed-aborted", api.WorkerStatusFailed, "failed", api.WorkerMergeStatusAborted, true, "", ""},
	}
	for _, e := range earlierOptions {
		for _, f := range finalOptions {
			for _, closed := range []bool{false, true} {
				rounds := []assignmentRoundSpec{
					{mode: api.TaskScopeModeWrite, status: api.WorkerStatusComplete, resStatus: e.resStatus, merge: e.merge, settled: true, checkpoint: e.checkpoint, changeDisp: e.disp},
					{mode: api.TaskScopeModeWrite, status: f.status, resStatus: f.resStatus, merge: f.merge, settled: f.settled, checkpoint: f.checkpoint, changeDisp: f.disp},
				}
				facts := expectedFacts(rounds)
				wantReady := api.WorkerAssignmentReady(facts)
				wantBlock := ""
				if closed && !wantReady {
					wantBlock = "closed"
				} else if f.settled && facts.LatestChangedState == "rejected" {
					wantBlock = "rejected"
				} else if f.settled && f.status == api.WorkerStatusComplete && (f.resStatus == "complete" || f.resStatus == "open") && facts.LatestChangedState == "shelved" {
					wantBlock = "shelved"
				}
				scenarios = append(scenarios, readinessParityScenario{
					name:      fmt.Sprintf("multi/%s/%s/closed=%v", e.label, f.label, closed),
					rounds:    rounds,
					closed:    closed,
					wantBlock: wantBlock,
				})
			}
		}
	}

	// 3. Long-lived read producer: round 1 complete, round 2 unsettled vs complete.
	for _, r2Settled := range []bool{false, true} {
		r2Status := api.WorkerStatusPending
		r2Res := ""
		if r2Settled {
			r2Status = api.WorkerStatusComplete
			r2Res = "complete"
		}
		scenarios = append(scenarios, readinessParityScenario{
			name: fmt.Sprintf("read-multi/r2-settled=%v", r2Settled),
			rounds: []assignmentRoundSpec{
				{mode: api.TaskScopeModeRead, status: api.WorkerStatusComplete, resStatus: "complete", settled: true},
				{mode: api.TaskScopeModeRead, status: r2Status, resStatus: r2Res, settled: r2Settled},
			},
		})
	}

	return scenarios
}

func assertReadinessParityScenario(t *testing.T, sc readinessParityScenario) {
	t.Helper()
	database := testdbfixture.Open(t, "workers.db")
	testdbseed.InsertSession(t, database, "coord", testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, database, "child-p", "coord")
	svc := NewSQLServices(database, 4)
	q := svc.Queue
	queries := db.New(database)
	records := workerrecords.New(database)
	now := timelayout.Format(time.Now().UTC())

	var workerID string
	if !sc.jobOnly {
		workerID = seedProducerWorker(t, database, "coord", "child-p", "producer", string(sc.rounds[0].mode), now)
	}
	var firstJobID string
	for idx, r := range sc.rounds {
		jobID := fmt.Sprintf("p-job-%d", idx+1)
		if idx == 0 {
			firstJobID = jobID
		}
		testutil.FailErr(t, "insert producer job", q.store.InsertTask(t.Context(), api.WorkerTask{
			ID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child-p",
			WorkspacePath: t.TempDir(), AgentType: "implementer", Scope: &api.TaskScope{Mode: r.mode},
			Status: r.status, ExecutionTarget: api.ExecutionTargetLocal, Prompt: "work", Brief: "work",
		}))
		setJobState(t, database, jobID, r.status, r.resStatus, r.merge, now)
		if !sc.jobOnly {
			seedRoundRow(t, database, workerID, idx+1, jobID, now, r.settled, r.checkpoint)
			if r.settled {
				resID := fmt.Sprintf("res-%d", idx+1)
				seedResultRow(t, database, resID, jobID, string(r.status), now)
				if r.changeDisp != "" {
					shelveReason := ""
					if r.changeDisp == "shelved" {
						shelveReason = "deferred"
					}
					_, err := queries.SetWorkerResultChangeState(t.Context(), db.SetWorkerResultChangeStateParams{
						ResultID: resID, WorkerID: workerID, ChangeState: r.changeDisp,
						OperationID: "op-" + resID, ShelveReason: shelveReason, ChangedAt: db.NullString(now),
					})
					testutil.FailErr(t, "set disposition", err)
				}
			}
		}
	}
	if !sc.jobOnly && sc.closed {
		_, err := queries.CloseWorker(t.Context(), db.CloseWorkerParams{
			ID: workerID, ClosedAt: db.NullString(now), ClosedReason: "done",
		})
		testutil.FailErr(t, "close producer", err)
	}

	depID := "dep-job"
	testutil.FailErr(t, "insert dependent", q.store.InsertTask(t.Context(), api.WorkerTask{
		ID: depID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord",
		WorkspacePath: t.TempDir(), AgentType: "repo-researcher",
		Scope:  &api.TaskScope{Mode: api.TaskScopeModeRead},
		Status: api.WorkerStatusPending, ExecutionTarget: api.ExecutionTargetLocal,
		Prompt: "consume", Brief: "consume", AfterWorkers: []string{firstJobID},
	}))

	facts := expectedFacts(sc.rounds)
	wantReady := api.WorkerAssignmentReady(facts)
	wantState := api.WorkerAssignmentState(facts)

	// 1. NextPendingWorkerJob
	nextRow, nextErr := queries.NextPendingWorkerJob(t.Context(), db.NextPendingWorkerJobParams{ExecutionTarget: "local", ProjectID: ""})
	gotNextDep := nextErr == nil && nextRow.ID == depID
	if gotNextDep != wantReady {
		t.Fatalf("NextPendingWorkerJob selected dep=%v (id=%q err=%v), want ready=%v", gotNextDep, nextRow.ID, nextErr, wantReady)
	}

	// 2. PrerequisitePending
	pending, err := workerops.PrerequisitePending(t.Context(), records.ProducerStateForJob, q.reads.ReadTask, api.WorkerTask{AfterWorkers: []string{firstJobID}})
	testutil.FailErr(t, "PrerequisitePending", err)
	if pending != !wantReady {
		t.Fatalf("PrerequisitePending = %v, want %v", pending, !wantReady)
	}

	// 3. WorkerPrerequisiteStates via Queue.reads.Get (jobstate.Reader.FromRow)
	depTask, ok := q.reads.Get(depID)
	if !ok || len(depTask.Dependencies) != 1 {
		t.Fatalf("dependent task = %+v, ok=%v", depTask, ok)
	}
	if depTask.Dependencies[0].State != wantState {
		t.Fatalf("Dependencies[0].State = %q, want %q", depTask.Dependencies[0].State, wantState)
	}

	// 4. ListBlockedWorkerPrerequisites
	blockedRows, err := queries.ListBlockedWorkerPrerequisites(t.Context())
	testutil.FailErr(t, "ListBlockedWorkerPrerequisites", err)
	gotBlock := ""
	for _, row := range blockedRows {
		if row.ConsumerID == depID {
			gotBlock = row.Reason
		}
	}
	if gotBlock != sc.wantBlock {
		t.Fatalf("ListBlockedWorkerPrerequisites reason = %q, want %q", gotBlock, sc.wantBlock)
	}
	if wantReady && gotBlock != "" {
		t.Fatalf("ready producer reported as blocked (%q)", gotBlock)
	}

	// 5. ClaimWorkerJob (UPDATE ... RETURNING runs on a write transaction)
	tx, txErr := database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin claim tx", txErr)
	defer func() { _ = tx.Rollback() }()
	_, claimErr := db.New(tx).ClaimWorkerJob(t.Context(), db.ClaimWorkerJobParams{
		ID: depID, StartedAt: db.NullString(now), ClaimedBy: db.NullString("test"),
		ClaimToken: db.NullString("tok-1"), HeartbeatAt: db.NullString(now),
		LeaseExpiresAt: db.NullString(now), EligibleMs: time.Now().UnixMilli(), MaxRunning: 4,
	})
	gotClaimed := claimErr == nil
	if gotClaimed != wantReady {
		t.Fatalf("ClaimWorkerJob claimed=%v (err=%v), want ready=%v", gotClaimed, claimErr, wantReady)
	}
	_ = tx.Rollback()

	// Property: whenever a producer raises a "shelved" notice, landing that
	// shelved result (with any earlier unlanded results in its lineage) must
	// make the dependent ready.
	if gotBlock == "shelved" && !sc.jobOnly {
		for idx, r := range sc.rounds {
			if r.settled && r.checkpoint != "" && (r.changeDisp == "shelved" || r.changeDisp == "") {
				jobID := fmt.Sprintf("p-job-%d", idx+1)
				_, err := queries.DisposeWorkerResultsByJob(t.Context(), db.DisposeWorkerResultsByJobParams{
					JobID: jobID, ChangeState: "landed", OperationID: "land-" + jobID, ChangedAt: db.NullString(now),
				})
				testutil.FailErr(t, "land shelved lineage "+jobID, err)
				testutil.FailErr(t, "mark merged "+jobID, svc.Promotions.SetMergeStatus(t.Context(), jobID, api.WorkerMergeStatusMerged))
			}
		}
		afterNext, afterErr := queries.NextPendingWorkerJob(t.Context(), db.NextPendingWorkerJobParams{ExecutionTarget: "local", ProjectID: ""})
		if afterErr != nil || afterNext.ID != depID {
			t.Fatalf("after landing shelved result, NextPendingWorkerJob = (%q, %v), want ready dependent %q", afterNext.ID, afterErr, depID)
		}
	}
}

// Invariant I11: across generated producer histories, every reader
// (NextPendingWorkerJob, ClaimWorkerJob, PrerequisitePending,
// WorkerPrerequisiteStates, and ListBlockedWorkerPrerequisites) agrees with
// api.WorkerAssignmentReady and api.WorkerAssignmentState.
func TestAllReadinessReadersAgreeWithCanonicalRuleAcrossHistories(t *testing.T) {
	for _, sc := range buildReadinessParityScenarios() {
		t.Run(sc.name, func(t *testing.T) {
			assertReadinessParityScenario(t, sc)
		})
	}
}

// Invariant I28 (stacking): a stacked dependent mounts the exact result its
// scope.base_overlay_id named, whatever its producer delivered in later rounds.
func TestStackedDependentStaysPinnedToNamedRoundAfterProducerLaterRounds(t *testing.T) {
	fixture := newLayeredWorkerFixture(t, nil)
	round1 := fixture.claim(t)
	completed1 := fixture.completeWithChange(t, round1, func() {
		testutil.FailErr(t, "write round 1", os.WriteFile(filepath.Join(round1.WorkspaceRoot, "main.go"), []byte("package round1\n"), 0o644))
	})

	// Producer runs a later round that overwrites main.go with round 2 content.
	round2ID, err := fixture.queue.Enqueue(t.Context(), api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, WorkspacePath: fixture.source, WorkspaceRootID: "root-id",
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"main.go"}},
		AgentType: "implementer", Prompt: "round 2", Brief: "round 2",
	})
	testutil.FailErr(t, "enqueue round 2", err)
	claimed2, err := fixture.queue.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim round 2", err)
	if claimed2.ID != round2ID {
		t.Fatalf("claimed %s, want %s", claimed2.ID, round2ID)
	}
	branch2, err := fixture.queue.Branches.ClaimWorkerBranch(t.Context(), round2ID)
	testutil.FailErr(t, "claim round 2 branch", err)
	branch2.ClaimToken = claimed2.ClaimToken
	fixture.completeWithChange(t, branch2, func() {
		testutil.FailErr(t, "write round 2", os.WriteFile(filepath.Join(branch2.WorkspaceRoot, "main.go"), []byte("package round2\n"), 0o644))
	})

	// Stacked dependent names round 1's job and must mount round 1's checkpoint.
	child := fixture.claimChild(t, completed1.ID)
	assertFileHolds(t, filepath.Join(child.WorkspaceRoot, "main.go"), "package round1\n")
}

func expectedFacts(rounds []assignmentRoundSpec) api.WorkerAssignmentFacts {
	last := rounds[len(rounds)-1]
	var res *api.WorkerResult
	if last.resStatus != "" {
		res = &api.WorkerResult{Status: last.resStatus}
	}
	hasUnlanded := false
	latestChangedState := ""
	for _, r := range rounds {
		if !r.settled {
			continue
		}
		if r.checkpoint != "" && (r.changeDisp == "" || r.changeDisp == "shelved") {
			hasUnlanded = true
		}
		if r.checkpoint == "" && r.mode == api.TaskScopeModeWrite &&
			(r.merge == api.WorkerMergeStatusPending || r.merge == api.WorkerMergeStatusApplying || r.merge == api.WorkerMergeStatusRebasing) {
			hasUnlanded = true
		}
		if r.checkpoint != "" {
			switch {
			case r.changeDisp == "landed":
				latestChangedState = "landed"
			case r.changeDisp == "shelved":
				latestChangedState = "shelved"
			case r.changeDisp == "rejected" || r.merge == api.WorkerMergeStatusRejected || r.merge == api.WorkerMergeStatusOrphaned:
				latestChangedState = "rejected"
			default:
				latestChangedState = "open"
			}
		} else if r.mode == api.TaskScopeModeWrite && r.merge != "" && r.merge != api.WorkerMergeStatusAborted {
			switch r.merge {
			case api.WorkerMergeStatusMerged:
				latestChangedState = "landed"
			case api.WorkerMergeStatusRejected, api.WorkerMergeStatusOrphaned:
				latestChangedState = "rejected"
			default:
				latestChangedState = "open"
			}
		}
	}
	return api.WorkerAssignmentFacts{
		LatestJob: &api.WorkerTask{
			Status:      last.status,
			Scope:       &api.TaskScope{Mode: last.mode},
			Result:      res,
			MergeStatus: last.merge,
		},
		LatestRoundUnsettled: !last.settled,
		HasUnlandedChanges:   hasUnlanded,
		LatestChangedState:   latestChangedState,
	}
}

func seedProducerWorker(t *testing.T, database *db.Store, sessionID, childSessionID, name, scopeMode, now string) string {
	t.Helper()
	id := "worker-" + name
	_, err := database.ExecContext(t.Context(), `
		INSERT INTO workers (
			id, project_id, session_id, name, agent_type, scope_mode, charter_json,
			child_session_id, operation_id, created_at, updated_at
		) VALUES (?, ?, ?, ?, 'implementer', ?, '{}', ?, ?, ?, ?)`,
		id, testdbseed.DefaultProjectID, sessionID, name, scopeMode, childSessionID, "op-"+id, now, now)
	testutil.FailErr(t, "insert worker", err)
	return id
}

func seedRoundRow(t *testing.T, database *db.Store, workerID string, ordinal int, jobID, now string, settled bool, checkpointID string) {
	t.Helper()
	var settledAt any
	if settled {
		settledAt = now
	}
	_, err := database.ExecContext(t.Context(), `
		INSERT INTO worker_rounds (
			worker_id, ordinal, job_id, execution_target, operation_id, created_at, settled_at, checkpoint_id
		) VALUES (?, ?, ?, 'local', ?, ?, ?, ?)`,
		workerID, ordinal, jobID, fmt.Sprintf("op-r-%d", ordinal), now, settledAt, checkpointID)
	testutil.FailErr(t, "insert worker round", err)
}

func seedResultRow(t *testing.T, database *db.Store, resultID, jobID, status, now string) {
	t.Helper()
	_, err := database.ExecContext(t.Context(), `
		INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, ?, ?)`,
		resultID, jobID, status, now)
	testutil.FailErr(t, "insert worker result", err)
}

func setJobState(t *testing.T, database *db.Store, jobID string, status api.WorkerStatus, resStatus string, merge api.WorkerMergeStatus, now string) {
	t.Helper()
	var resJSON any
	if resStatus != "" {
		raw, err := json.Marshal(api.WorkerResult{Status: resStatus})
		testutil.FailErr(t, "marshal result", err)
		resJSON = string(raw)
	}
	var mergeVal any
	if merge != "" {
		mergeVal = string(merge)
	}
	var completedAt any
	if status.IsTerminal() {
		completedAt = now
	}
	_, err := database.ExecContext(t.Context(), `
		UPDATE worker_jobs SET status = ?, result_json = ?, merge_status = ?, completed_at = ? WHERE id = ?`,
		string(status), resJSON, mergeVal, completedAt, jobID)
	testutil.FailErr(t, "update job state", err)
}

func assertDependentState(t *testing.T, q *SQLQueue, queries *db.Queries, records *workerrecords.Store, depID string, wantReady bool, wantDepState api.WorkerDependencyState, wantBlocked bool) {
	t.Helper()
	row, err := queries.NextPendingWorkerJob(t.Context(), db.NextPendingWorkerJobParams{ExecutionTarget: "local", ProjectID: ""})
	gotReady := err == nil && row.ID == depID
	if gotReady != wantReady {
		t.Fatalf("NextPendingWorkerJob ready=%v (id=%q err=%v), want %v", gotReady, row.ID, err, wantReady)
	}
	dep, ok := q.reads.Get(depID)
	if !ok || len(dep.Dependencies) != 1 {
		t.Fatalf("dep = %+v, ok=%v", dep, ok)
	}
	if dep.Dependencies[0].State != wantDepState {
		t.Fatalf("dep.Dependencies[0].State = %q, want %q", dep.Dependencies[0].State, wantDepState)
	}
	pending, err := workerops.PrerequisitePending(t.Context(), records.ProducerStateForJob, q.reads.ReadTask, *dep)
	testutil.FailErr(t, "PrerequisitePending", err)
	if pending != !wantReady {
		t.Fatalf("PrerequisitePending = %v, want %v", pending, !wantReady)
	}
	_, branchErr := q.Branches.ClaimWorkerBranch(t.Context(), depID)
	if wantReady && branchErr != nil {
		t.Fatalf("ClaimWorkerBranch when ready: %v", branchErr)
	}
	if !wantReady && !errors.Is(branchErr, ErrWorkerPrerequisitesPending) {
		t.Fatalf("ClaimWorkerBranch when held: err=%v, want ErrWorkerPrerequisitesPending", branchErr)
	}
	blocked, err := queries.ListBlockedWorkerPrerequisites(t.Context())
	testutil.FailErr(t, "ListBlockedWorkerPrerequisites", err)
	gotBlocked := false
	for _, b := range blocked {
		if b.ConsumerID == depID {
			gotBlocked = true
		}
	}
	if gotBlocked != wantBlocked {
		t.Fatalf("blocked = %v, want %v (%+v)", gotBlocked, wantBlocked, blocked)
	}
}

func TestStoredPrerequisiteProof(t *testing.T) {
	for _, tc := range []struct {
		name   string
		scope  any
		result string
		ready  bool
	}{
		{"duplicate mode", `{"mode":"write","mode":"read"}`, `{"status":"complete"}`, false},
		{"aliased mode", `{"mode":"write","MODE":"read"}`, `{"status":"complete"}`, false},
		{"noncanonical mode", `{"Mode":"read"}`, `{"status":"complete"}`, false},
		{"escaped duplicate mode", `{"m\u006fde":"read","mode":"write"}`, `{"status":"complete"}`, false},
		{"duplicate status", `{"mode":"read"}`, `{"status":"failed","status":"complete"}`, false},
		{"aliased status", `{"mode":"read"}`, `{"status":"failed","Status":"complete"}`, false},
		{"noncanonical status", `{"mode":"read"}`, `{"STATUS":"complete"}`, false},
		{"escaped duplicate status", `{"mode":"read"}`, `{"status":"complete","\u0073tatus":"failed"}`, false},
		{"escaped names", `{"m\u006fde":"read"}`, `{"\u0073tatus":"complete"}`, true},
		{"null mode", `{"mode":null}`, `{"status":"complete"}`, false},
		{"blank mode", `{"mode":""}`, `{"status":"complete"}`, false},
		{"null result", `{"mode":"read"}`, "null", false},
		{"absent mode", `{}`, `{"status":"complete"}`, true},
		{"absent scope", nil, `{"status":"complete"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			q := newTestQueue(t, 4, testdbseed.DefaultProjectID, "parent", "other")
			producer := enqueueCancellationWorker(t, q)
			_, err := q.Complete(ctx, claimCancellationWorker(t, q), api.WorkerResult{Status: "complete"})
			testutil.FailErr(t, "complete", err)
			job := api.WorkerTask{ID: "consumer", ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID,
				AgentType: "implementer", Status: api.WorkerStatusPending, Prompt: "work", Brief: "work",
				ExecutionTarget: api.ExecutionTargetLocal, AfterWorkers: []string{producer}}
			testutil.FailErr(t, "insert consumer", q.store.InsertTask(ctx, job))
			_, err = q.db.ExecContext(ctx, `UPDATE worker_jobs SET scope_json=?, result_json=?, merge_status='pending' WHERE id=?`, tc.scope, tc.result, producer)
			testutil.FailErr(t, "set producer", err)
			q.SetEventOutbox(eventoutbox.New(q.db, nil))
			testutil.FailErr(t, "publish observation", q.store.SetMergeStatus(ctx, job.ID, ""))
			var eventState string
			testutil.FailErr(t, "read published dependency", q.db.QueryRowContext(ctx, `SELECT json_extract(data_json,'$.dependencies[0].state') FROM event_outbox WHERE topic='worker' AND facet=?`, job.ID).Scan(&eventState))
			want := api.WorkerDependencyStateUnreadable
			if tc.ready {
				want = api.WorkerDependencyStateReady
			}
			list, err := q.ListBySession(ctx, job.ProjectID, job.ParentSessionID, api.WorkerStatusPending)
			if err != nil || len(list) != 1 || len(list[0].Dependencies) != 1 || list[0].Dependencies[0].State != want || api.PrerequisitesReady(&list[0]) != tc.ready || eventState != string(want) {
				t.Errorf("list=%+v, event=%s, error=%v", list, eventState, err)
			}
			check := &BlockedPrerequisites{
				List: db.New(q.db).WorkerPrerequisiteStates,
				Notify: func(_ context.Context, _, _, _, reason string) {
					t.Errorf("unexpected notice %s", reason)
				},
			}
			check.Check(ctx)
			_, err = q.Branches.ClaimWorkerBranch(ctx, job.ID)
			if (tc.ready && err != nil) || (!tc.ready && !errors.Is(err, ErrWorkerPrerequisitesPending)) {
				t.Errorf("branch claim = %v", err)
			}
			if !tc.ready {
				if _, err := q.ClaimNext(ctx, ClaimRequest{}); !errors.Is(err, ErrNoPendingJobs) {
					t.Fatalf("claim before repair = %v", err)
				}
				job.ID, job.ParentSessionID, job.AfterWorkers = "other-job", "other", nil
				testutil.FailErr(t, "insert unrelated job", q.store.InsertTask(ctx, job))
				if got := claimCancellationWorker(t, q); got.ID != job.ID {
					t.Fatalf("claimed %s before repair", got.ID)
				}
				_, err = q.db.ExecContext(ctx, `UPDATE worker_jobs SET scope_json='{"mode":"write"}',result_json='{"status":"complete"}' WHERE id=?`, producer)
				testutil.FailErr(t, "repair producer", err)
				if _, err := q.ClaimNext(ctx, ClaimRequest{}); !errors.Is(err, ErrNoPendingJobs) {
					t.Fatalf("claim before landing = %v", err)
				}
				if _, err := q.Branches.ClaimWorkerBranch(ctx, "consumer"); !errors.Is(err, ErrWorkerPrerequisitesPending) {
					t.Fatalf("branch claim before landing = %v", err)
				}
				testutil.FailErr(t, "land producer", q.store.SetMergeStatus(ctx, producer, api.WorkerMergeStatusMerged))
				_, err = q.Branches.ClaimWorkerBranch(ctx, "consumer")
				testutil.FailErr(t, "branch claim after landing", err)
			}
			if got := claimCancellationWorker(t, q); got.ID != "consumer" {
				t.Fatalf("claimed %s", got.ID)
			}
		})
	}
}

func TestLaterRoundPublishesDeclaredDependency(t *testing.T) {
	f := newWorkerToolsFixture(t)
	ctx := t.Context()
	f.deliver(t, "original")
	insert := func(id string, after ...string) {
		testutil.FailErr(t, "insert job", f.queue.store.InsertTask(ctx, api.WorkerTask{
			ID: id, ParentSessionID: "coord", ProjectID: testdbseed.DefaultProjectID, Status: api.WorkerStatusPending,
			AgentType: "implementer", Prompt: "work", Brief: "work", ExecutionTarget: api.ExecutionTargetLocal, AfterWorkers: after,
		}))
	}
	insert("second")
	insert("consumer", "original", "second")
	insert("unrelated", "second")
	f.deliverWith(t, "later", "checkpoint")
	_, err := f.db.ExecContext(ctx, `UPDATE worker_jobs SET scope_json='{"mode":"write"}' WHERE id='later'`)
	testutil.FailErr(t, "mark write", err)
	f.queue.SetEventOutbox(eventoutbox.New(f.db, nil))
	testutil.FailErr(t, "reject later round", f.queue.store.SetMergeStatus(ctx, "later", api.WorkerMergeStatusRejected))
	var facet, firstID, first, second string
	var count int
	testutil.FailErr(t, "read changed dependents", f.db.QueryRowContext(ctx, `SELECT count(*),facet,json_extract(data_json,'$.dependencies[0].worker_id'),json_extract(data_json,'$.dependencies[0].state'),json_extract(data_json,'$.dependencies[1].state') FROM event_outbox WHERE topic='worker' AND facet!='later'`).Scan(&count, &facet, &firstID, &first, &second))
	if count != 1 || facet != "consumer" || firstID != "original" || first != "blocked" || second != "waiting" {
		t.Fatalf("events=%d dependent=%s producer=%s states=%s,%s", count, facet, firstID, first, second)
	}
}
