package worker

import (
	"context"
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
			task, ok := q.Get(blocked)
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
	q.Branches.SetWorkerWorkspaceManager(workspace.NewManager(filepath.Join(db.DataDir(q.db), "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{}))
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
	_, err = q.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status='complete', result_json='{"status":"complete"}', merge_status='merged' WHERE id=?`, id)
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
	testutil.FailErr(t, "promote producer", queueServices.Promotions.SetMergeStatus(t.Context(), id, api.WorkerMergeStatusMerged))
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

	if err := prom.SetMergeStatus(ctx, producerID, api.WorkerMergeStatus("bogus_status")); err == nil {
		t.Fatal("SetMergeStatus accepted unknown status; expected error")
	}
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
		testutil.FailErr(t, "set valid merge status", prom.SetMergeStatus(ctx, producerID, valid))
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
	dependent, err := (jobstate.Reader{}).FromRow(ctx, database, consumerRow)
	testutil.FailErr(t, "read dependent of damaged producer", err)
	if len(dependent.Dependencies) != 1 || dependent.Dependencies[0].WorkerID != producerID ||
		dependent.Dependencies[0].State != api.WorkerDependencyStateUnreadable {
		t.Fatalf("dependencies after merge status damage = %+v", dependent.Dependencies)
	}
}

type distinctAdmissions map[string]bool

func (a distinctAdmissions) WithTaskAdmission(_ context.Context, task api.WorkerTask, claim func() error) error {
	if a[task.ParentSessionID] {
		return errors.New("reselected a dependent before considering the other session")
	}
	a[task.ParentSessionID] = true
	return claim()
}

func TestUnreadableDependencyDoesNotBlockAnotherSession(t *testing.T) {
	for name, damage := range map[string]string{
		"scope":  `scope_json = '{"mode":"read","paths":42}'`,
		"result": `result_json = '{"status":"complete","summary":42}'`,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			q := newTestQueue(t, 4, testdbseed.DefaultProjectID, "parent", "other")
			id := enqueueCancellationWorker(t, q)
			won, err := q.Complete(ctx, claimCancellationWorker(t, q), api.WorkerResult{Status: "complete"})
			if !won || err != nil {
				t.Fatalf("complete producer = %v, %v", won, err)
			}
			for _, task := range []api.WorkerTask{
				{ID: "dependent", ParentSessionID: "parent", AfterWorkers: []string{id}},
				{ID: "independent", ParentSessionID: "other"},
			} {
				task.ProjectID, task.AgentType, task.Status = testdbseed.DefaultProjectID, "implementer", api.WorkerStatusPending
				task.Prompt, task.Brief, task.ExecutionTarget = "work", "work", api.ExecutionTargetLocal
				testutil.FailErr(t, "insert pending job", q.store.InsertTask(ctx, task))
			}
			_, err = q.db.ExecContext(ctx, "UPDATE worker_jobs SET "+damage+" WHERE id = ?", id)
			testutil.FailErr(t, "damage producer", err)
			q.SetEventOutbox(eventoutbox.New(q.db, nil))
			admissions := distinctAdmissions{}
			task, err := q.store.ClaimNext(ctx, ClaimRequest{ClaimedBy: "fixture"}, 4, admissions)
			testutil.FailErr(t, "claim in another session", err)
			if task.ID != "independent" || !admissions["parent"] {
				t.Fatalf("claimed %s before repair, admissions %v", task.ID, admissions)
			}
			var facet string
			testutil.FailErr(t, "inspect claim event", q.db.QueryRowContext(ctx, `SELECT group_concat(facet) FROM event_outbox WHERE topic='worker'`).Scan(&facet))
			if facet != task.ID {
				t.Fatalf("claim events for %q, want only %s", facet, task.ID)
			}
			var attempts int
			testutil.FailErr(t, "count attempts", q.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM worker_attempts WHERE worker_job_id = 'dependent'`).Scan(&attempts))
			if attempts != 0 {
				t.Fatalf("recorded %d attempts before repair", attempts)
			}
			_, err = q.db.ExecContext(ctx, `UPDATE worker_jobs SET scope_json = '{"mode":"read"}', result_json = '{"status":"complete"}' WHERE id = ?`, id)
			testutil.FailErr(t, "repair producer", err)
			if got := claimCancellationWorker(t, q); got.ID != "dependent" || got.Attempt != 1 {
				t.Fatalf("after repair claimed %+v", got)
			}
		})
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
