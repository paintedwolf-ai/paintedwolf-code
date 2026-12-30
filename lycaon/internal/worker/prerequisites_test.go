package worker

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/project"

	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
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
