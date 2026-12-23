package app

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// seedRound gives the coordinator a worker round with its own session, claimed
// when it is running.
func seedRound(t *testing.T, store *db.Store, jobID, status string) {
	t.Helper()
	child, now := "child-"+jobID, time.Now().UTC().Format(time.RFC3339Nano)
	testdbseed.InsertChildSession(t, store, child, "coord-1")
	_, err := store.ExecContext(t.Context(), `
		INSERT INTO worker_jobs (
			id, project_id, parent_session_id, child_session_id, agent_type,
			status, prompt, brief, claim_token, leg_id, workspace_key, created_at
		) VALUES (?1, ?2, 'coord-1', ?3, 'implementer', ?4, 'work', 'work', 'token-' || ?1, 'leg-' || ?1, 'ws-1', ?5)`,
		jobID, testdbseed.DefaultProjectID, child, status, now)
	testutil.FailErr(t, "seed job "+jobID, err)
	if status == "running" {
		_, err = store.ExecContext(t.Context(), `
			INSERT INTO worker_attempts (id, worker_job_id, attempt, claim_token, status, started_at)
			VALUES ('attempt-' || ?1, ?1, 1, 'token-' || ?1, 'running', ?2)`, jobID, now)
		testutil.FailErr(t, "seed attempt "+jobID, err)
	}
	testdbseed.InsertWorkerRound(t, store, jobID)
}

func recordingWorkers(store *db.Store) *coordinatorcontrol.Workers {
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{})
	rt.CoordinatorLoop().SetDeps(loopwake.LoopDeps{
		GetSession:  func(_ context.Context, id string) (*api.Session, error) { return &api.Session{ID: id}, nil },
		Limits:      func(context.Context, *api.Session) settings.SessionLimits { return settings.SessionLimits{} },
		QueueInform: func(context.Context, string, anchor.ID, anchor.Envelope) {},
	})
	return &coordinatorcontrol.Workers{Runtime: rt, EventsDB: store}
}

func coordinatorReaders(store *db.Store) *recordrelations.Readers {
	return newHostRecordReadersFactory(store, &stubScaffoldVars{})(recordrelations.Reach{
		Topology: recordrelations.Topology{SessionID: "coord-1"},
		Kinds:    map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true, recordrelations.SessionKind: true},
	})
}

// An agent may wait on any kind the catalog offers, so each one is written by
// the transition it names.
func TestEveryOfferedEventKindIsWrittenByItsTransition(t *testing.T) {
	ctx := t.Context()
	store := openHostRecordsTestDB(t)
	jobs := worker.NewSQLStore(store)
	queries := db.New(store)

	// A coordinator instructs a running round, which then finishes with changes.
	seedRound(t, store, "job-ready", "running")
	_, err := workerrecords.New(store).AppendMessage(ctx,
		workerrecords.Actor{SessionID: "coord-1", Role: workerrecords.RoleCoordinator, PrincipalID: "coord-1"},
		workerrecords.Op{ID: "instruct"}, "worker-job-ready", workerrecords.MessageSpec{Body: "Cover the empty input too"})
	testutil.FailErr(t, "instruct the round", err)
	const overlay = "00000000-0000-4000-8000-000000000001"
	_, err = store.ExecContext(ctx, `INSERT INTO worker_baselines (id, job_id, created_at) VALUES (?, 'job-ready', ?)`,
		overlay, time.Now().UTC().Format(time.RFC3339Nano))
	testutil.FailErr(t, "seed overlay", err)
	done, err := jobs.CompleteJob(ctx, "job-ready", api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)},
		"token-job-ready", api.WorkerMergeStatusPending, false, overlay+".db", "", "")
	testutil.FailErr(t, "complete job", err)
	if !done.Committed || done.Suspended {
		t.Fatalf("completion = %+v, want committed", done)
	}

	// Another round asks its coordinator to decide.
	seedRound(t, store, "job-asks", "running")
	_, err = sessiondecisions.NewSQL(store).Put(ctx, api.WorkerDecisionRequest{
		ChildSessionID: "child-job-asks", WorkerID: "job-asks", Question: "Which format?", Options: []string{"json", "yaml"},
	})
	testutil.FailErr(t, "ask for a decision", err)

	// A round waits on work that failed, and another goes quiet.
	workers := recordingWorkers(store)
	seedRound(t, store, "job-waits", "pending")
	testdbseed.InsertWorkerJob(t, store, "job-failed", "child-job-failed")
	_, err = store.ExecContext(ctx, `UPDATE worker_jobs SET status = 'failed' WHERE id = 'job-failed'`)
	testutil.FailErr(t, "fail prerequisite", err)
	_, err = store.ExecContext(ctx, `INSERT INTO worker_prerequisites (worker_job_id, prerequisite_id) VALUES ('job-waits', 'job-failed')`)
	testutil.FailErr(t, "seed prerequisite", err)
	blocked := &worker.BlockedPrerequisites{
		List: func(ctx context.Context) ([]worker.BlockedPrerequisite, error) {
			rows, err := queries.ListBlockedWorkerPrerequisites(ctx)
			var out []worker.BlockedPrerequisite
			for _, r := range rows {
				out = append(out, worker.BlockedPrerequisite{ConsumerJobID: r.ConsumerID, ProducerJobID: r.ProducerJobID, Reason: r.Reason})
			}
			return out, err
		},
		Jobs:   testTasks{"job-waits": {ID: "job-waits", ParentSessionID: "coord-1", Status: api.WorkerStatusPending}},
		Notify: workers.PrerequisiteBlocked,
	}
	blocked.Check(ctx)
	now := time.Now().UTC()
	quiet := &worker.QuietRounds{
		Jobs: func(context.Context) ([]api.WorkerTask, error) {
			return []api.WorkerTask{{ID: "job-asks", ParentSessionID: "coord-1", Status: api.WorkerStatusRunning, CreatedAt: now}}, nil
		},
		Notify: workers.RoundNotice,
		After:  time.Minute,
		Now:    func() time.Time { return now },
	}
	quiet.Check(ctx)
	now = now.Add(time.Minute)
	quiet.Check(ctx)

	// A scan the session asked for ends.
	scans := scan.NewSQLStore(store).Runs
	testutil.FailErr(t, "request scan", scans.Insert(ctx, api.CodeScan{
		ID: "scan-1", SessionID: "coord-1", CanonicalPath: t.TempDir(),
		Categories: []api.ScanCategory{api.ScanCategorySecurity}, Status: api.CodeScanStatusPending,
	}, nil, ""))
	ended, err := scans.FinalizePendingFailure(ctx, "scan-1", "SOURCE_UNAVAILABLE", "source unavailable")
	testutil.FailErr(t, "end scan", err)
	if !ended {
		t.Fatal("scan did not end")
	}

	events, err := coordinatorReaders(store).Events(ctx, recordrelations.Request{})
	testutil.FailErr(t, "read events", err)
	written := map[string]bool{}
	for _, ev := range events {
		written[ev.Kind] = true
	}
	offered := slices.Sorted(maps.Keys(questionledgers.EventKindSpecs()))
	if got := slices.Sorted(maps.Keys(written)); !slices.Equal(got, offered) {
		t.Fatalf("kinds written = %v, want every kind offered: %v", got, offered)
	}
}

// A round stopped with changes kept opens a promotion, and the requirement its
// event names can be read.
func TestStoppedRoundsWithKeptChangesOpenAReadablePromotion(t *testing.T) {
	ctx := t.Context()
	store := openHostRecordsTestDB(t)
	jobs := worker.NewSQLStore(store)
	seedRound(t, store, "job-failed", "running")
	failed, err := jobs.FailJob(ctx, &api.WorkerTask{ID: "job-failed", ClaimToken: "token-job-failed"}, "boom", nil, "kept-failed", "")
	testutil.FailErr(t, "fail job", err)
	seedRound(t, store, "job-canceled", "pending")
	canceled, err := jobs.CancelJob(ctx, "job-canceled", nil, "kept-canceled")
	testutil.FailErr(t, "cancel job", err)
	if !failed || !canceled {
		t.Fatalf("failed = %v, canceled = %v, want both committed", failed, canceled)
	}

	readers := coordinatorReaders(store)
	events, err := readers.Events(ctx, recordrelations.Request{Equal: map[string]any{"kind": "promotion_opened"}})
	testutil.FailErr(t, "read promotions opened", err)
	if len(events) != 2 {
		t.Fatalf("promotions opened = %+v, want one for each stopped round", events)
	}
	for _, ev := range events {
		reqs, err := readers.Requirements(ctx, recordrelations.Request{Equal: map[string]any{"id": *ev.RequirementId}})
		testutil.FailErr(t, "read requirement "+*ev.RequirementId, err)
		if len(reqs) != 1 || reqs[0].State != string(questionledgers.ReqOpen) {
			t.Fatalf("requirement %s = %+v, want open", *ev.RequirementId, reqs)
		}
	}
}

// A notice's event is its only record, so a coordinator is not told of one
// that was not recorded.
func TestUnrecordedNoticeIsNotTold(t *testing.T) {
	store := openHostRecordsTestDB(t)
	workers := recordingWorkers(store)
	told := 0
	workers.Runtime.CoordinatorLoop().SetDeps(loopwake.LoopDeps{
		GetSession:  func(_ context.Context, id string) (*api.Session, error) { return &api.Session{ID: id}, nil },
		Limits:      func(context.Context, *api.Session) settings.SessionLimits { return settings.SessionLimits{} },
		QueueInform: func(context.Context, string, anchor.ID, anchor.Envelope) { told++ },
	})
	// The job is unknown to the store, so neither event has an audience.
	if err := workers.RoundNotice(t.Context(), "coord-1", kick.WorkerRoundNoticeFacts{JobID: "job-unknown", Kind: kick.RoundNoticeQuiet}); err == nil {
		t.Error("an unrecorded round notice reported success")
	}
	if err := workers.PrerequisiteBlocked(t.Context(), "coord-1", "job-unknown", "job-other", "failed"); err == nil {
		t.Error("an unrecorded blocked prerequisite reported success")
	}
	if told != 0 {
		t.Fatalf("coordinator was told %d unrecorded notices", told)
	}
}

// A session that asked for a scan is told how that scan ended, and can still
// read it, after another scan replaced it.
func TestReplacedScanEndsForTheSessionThatAskedForIt(t *testing.T) {
	ctx := t.Context()
	store := openHostRecordsTestDB(t)
	scans := scan.NewSQLStore(store)
	asked := api.CodeScan{
		ID: "scan-asked", SessionID: "coord-1", CanonicalPath: t.TempDir(), ScannerID: "lycaon-sast",
		Categories: []api.ScanCategory{api.ScanCategorySecurity}, Status: api.CodeScanStatusPending,
		SourceSnapshotID: api.SourceSnapshotWarming,
	}
	testutil.FailErr(t, "request scan", scans.Runs.Insert(ctx, asked, nil, ""))
	stored, err := scans.Reads.Get(ctx, asked.ID)
	testutil.FailErr(t, "read requested scan", err)
	replacement := *stored
	replacement.ID, replacement.SessionID, replacement.AssessmentID = "scan-replacement", "", ""
	replacement.SourceSnapshotID = "published-snapshot"
	testutil.FailErr(t, "insert replacement", scans.Runs.Insert(ctx, replacement, replacement.TargetPaths, ""))
	won, err := scans.Runs.MarkPendingSuperseded(ctx, asked.ID, replacement.ID)
	testutil.FailErr(t, "replace scan", err)
	if !won {
		t.Fatal("scan was not replaced")
	}
	ended, err := scans.Runs.FinalizePendingFailure(ctx, replacement.ID, "SOURCE_UNAVAILABLE", "source unavailable")
	testutil.FailErr(t, "end replacement", err)
	if !ended {
		t.Fatal("replacement did not end")
	}

	readers := coordinatorReaders(store)
	for id, outcome := range map[string]questionledgers.TaskOutcome{
		asked.ID: questionledgers.OutcomeSuperseded, replacement.ID: questionledgers.OutcomeFailed,
	} {
		assertScanFinishedWithinItsBounds(t, readers, id, outcome)
	}
}

// A session that joins a scan already finished sees the completion inside the
// scan's own bounds, whatever the session saw before joining.
func TestLateJoinedScanCompletionFallsInsideItsBounds(t *testing.T) {
	ctx := t.Context()
	store := openHostRecordsTestDB(t)
	testdbseed.InsertSession(t, store, "other", testdbseed.DefaultProjectID)
	scans := scan.NewSQLStore(store)
	for _, id := range []string{"scan-earlier", "scan-joined"} {
		session := "coord-1"
		if id == "scan-joined" {
			session = "other"
		}
		testutil.FailErr(t, "request "+id, scans.Runs.Insert(ctx, api.CodeScan{
			ID: id, SessionID: session, CanonicalPath: t.TempDir(),
			Categories: []api.ScanCategory{api.ScanCategorySecurity}, Status: api.CodeScanStatusPending,
		}, nil, ""))
		_, err := scans.Runs.FinalizePendingFailure(ctx, id, "SOURCE_UNAVAILABLE", "source unavailable")
		testutil.FailErr(t, "end "+id, err)
	}
	_, err := scans.Runs.BindContexts(ctx, "scan-joined", "", "", "coord-1")
	testutil.FailErr(t, "join finished scan", err)
	assertScanFinishedWithinItsBounds(t, coordinatorReaders(store), "scan-joined", questionledgers.OutcomeFailed)
}

func assertScanFinishedWithinItsBounds(t *testing.T, readers *recordrelations.Readers, id string, outcome questionledgers.TaskOutcome) {
	t.Helper()
	tasks, err := readers.Tasks(t.Context(), recordrelations.Request{Equal: map[string]any{"id": id}})
	testutil.FailErr(t, "read task "+id, err)
	if len(tasks) != 1 || tasks[0].Outcome == nil || *tasks[0].Outcome != string(outcome) || tasks[0].SettledSeq == nil {
		t.Fatalf("task %s = %+v, want settled %s", id, tasks, outcome)
	}
	events, err := readers.Events(t.Context(), recordrelations.Request{Equal: map[string]any{"task_id": id}})
	testutil.FailErr(t, "read events of "+id, err)
	if len(events) != 1 || events[0].Seq <= tasks[0].StartedSeq || events[0].Seq > *tasks[0].SettledSeq {
		t.Fatalf("events of %s = %+v, want one within (%d, %d]", id, events, tasks[0].StartedSeq, *tasks[0].SettledSeq)
	}
}
