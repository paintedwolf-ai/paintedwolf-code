package app

import (
	"context"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/scan"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerprogress"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

var coordinatorActor = workerrecords.Actor{SessionID: "coord-1", Role: workerrecords.RoleCoordinator, PrincipalID: "coord-1"}

// startRound admits a pending round of a new worker, as a dispatch does.
func startRound(t *testing.T, store *db.Store, task api.WorkerTask, reviews json.RawMessage) (workerID string) {
	t.Helper()
	task.ProjectID, task.ParentSessionID, task.ChildSessionID = testdbseed.DefaultProjectID, "coord-1", "child-"+task.ID
	task.AgentType, task.LegID = "implementer", "leg-"+task.ID
	task.Prompt, task.Brief = "Finish "+task.ID, "Finish "+task.ID
	task.ExecutionTarget = api.ExecutionTargetLocal
	testdbseed.InsertChildSession(t, store, task.ChildSessionID, "coord-1")
	testutil.FailErr(t, "insert "+task.ID, worker.NewSQLStore(store).InsertTask(t.Context(), task))
	records := workerrecords.New(store)
	created, err := records.CreateWorker(t.Context(), coordinatorActor, workerrecords.Op{ID: "create-" + task.ID}, workerrecords.WorkerSpec{
		AgentType: task.AgentType, ScopeMode: workerrecords.ScopeWrite, ChildSessionID: task.ChildSessionID,
		Charter: api.WorkerTaskCharter{Goal: "Finish " + task.ID},
	})
	testutil.FailErr(t, "create the worker of "+task.ID, err)
	_, err = records.AdmitRound(t.Context(), coordinatorActor, workerrecords.Op{ID: "admit-" + task.ID}, created.WorkerID,
		workerrecords.RoundSpec{JobID: task.ID, ExecutionTarget: "local", ReviewSubject: reviews})
	testutil.FailErr(t, "admit "+task.ID, err)
	return created.WorkerID
}

func claimRound(t *testing.T, jobs *worker.SQLStore) *api.WorkerTask {
	t.Helper()
	task, err := jobs.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "host"}, 0, nil)
	testutil.FailErr(t, "claim round", err)
	return task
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
	return questionReaders(store, recordrelations.Reach{
		Topology: recordrelations.Topology{SessionID: "coord-1"},
		Kinds:    map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true, recordrelations.SessionKind: true},
	})
}

type roundTasks map[string]*api.WorkerTask

func (tasks roundTasks) Get(id string) (*api.WorkerTask, bool) {
	task, ok := tasks[id]
	return task, ok
}

func (tasks roundTasks) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, ok := tasks.Get(id)
	return task, ok, nil
}

// runEveryTransition drives the host's own writers through each transition the
// question relations report.
func runEveryTransition(t *testing.T, store *db.Store) {
	t.Helper()
	ctx := t.Context()
	jobs, records := worker.NewSQLStore(store), workerrecords.New(store)
	root := testdbseed.InsertProjectRoot(t, store, testdbseed.DefaultProjectID, t.TempDir())
	testdbseed.InsertSessionWorkflowRun(t, store, "run-1", "coord-1", "running")

	// A coordinator instructs a round, which finishes with changes it shelves.
	ready := startRound(t, store, api.WorkerTask{ID: "job-ready"}, nil)
	claimed := claimRound(t, jobs)
	_, err := records.AppendMessage(ctx, coordinatorActor, workerrecords.Op{ID: "instruct"}, ready, workerrecords.MessageSpec{Body: "Cover the empty input too"})
	testutil.FailErr(t, "instruct the round", err)
	const overlay = "00000000-0000-4000-8000-000000000001"
	_, err = store.ExecContext(ctx, `INSERT INTO worker_baselines (id, job_id, created_at) VALUES (?, 'job-ready', ?)`,
		overlay, time.Now().UTC().Format(time.RFC3339Nano))
	testutil.FailErr(t, "seed overlay", err)
	done, err := jobs.CompleteJob(ctx, claimed.ID, api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)},
		claimed.ClaimToken, api.WorkerMergeStatusPending, false, overlay+".db", "checkpoint-1", "")
	testutil.FailErr(t, "complete job", err)
	if !done.Committed || done.Suspended {
		t.Fatalf("completion = %+v, want committed", done)
	}
	round, _, ok, err := records.LatestSettledResult(ctx, coordinatorActor, ready)
	testutil.FailErr(t, "read settled result", err)
	if !ok {
		t.Fatal("completed round has no settled result")
	}
	var result string
	testutil.FailErr(t, "read result id", store.QueryRowContext(ctx, `SELECT id FROM worker_results WHERE worker_job_id = ?`, round.JobID).Scan(&result))
	_, err = records.SetChange(ctx, coordinatorActor, workerrecords.Op{ID: "shelve"}, result,
		workerrecords.Change{State: workerrecords.ChangeShelved, ShelveReason: "Superseded by a smaller change"})
	testutil.FailErr(t, "shelve changes", err)

	// Rounds end in each other way a round can.
	startRound(t, store, api.WorkerTask{ID: "job-partial"}, nil)
	claimed = claimRound(t, jobs)
	_, err = jobs.CompleteJob(ctx, claimed.ID, api.WorkerResult{Status: string(api.WorkerSummaryStatusPartial)}, claimed.ClaimToken, "", false, "", "", "")
	testutil.FailErr(t, "complete part of a job", err)
	failed := startRound(t, store, api.WorkerTask{ID: "job-failed"}, nil)
	_, err = jobs.FailJob(ctx, claimRound(t, jobs), "boom", nil, nil, "", "")
	testutil.FailErr(t, "fail job", err)
	startRound(t, store, api.WorkerTask{ID: "job-canceled"}, nil)
	_, err = jobs.CancelJob(ctx, "job-canceled", nil, "", nil)
	testutil.FailErr(t, "cancel job", err)

	// A workflow's reviewer works on that result and asks its coordinator to
	// decide, then asks something else.
	reviews, err := json.Marshal(workerrecords.ReviewSubject{ResultID: result, WorkerID: ready, JobID: "job-ready", CheckpointID: "checkpoint-1"})
	testutil.FailErr(t, "encode review subject", err)
	startRound(t, store, api.WorkerTask{
		ID: "job-reviews", WorkspaceRootID: root, SpawnReason: api.SpawnReasonInitial,
		WorkflowRunID: "run-1", WorkflowPhase: "review", WorkflowWorkID: "work-1",
	}, reviews)
	claimRound(t, jobs)
	testutil.FailErr(t, "report progress", jobs.SetProgress(ctx, "job-reviews", workerprogress.Snapshot{ToolLoopsUsed: 2, ToolCallsUsed: 5}))
	decisions := sessiondecisions.NewSQL(store)
	for _, question := range []string{"Which format?", "Which version?"} {
		_, err = decisions.Put(ctx, api.WorkerDecisionRequest{
			ChildSessionID: "child-job-reviews", WorkerID: "job-reviews", Question: question, Options: []string{"first", "second"},
			BlockerClass: api.WorkerBlockerDecision, ArtifactIDs: []string{"artifact-1", "artifact-2"},
		})
		testutil.FailErr(t, "ask for a decision", err)
	}

	// A round waits on a worker that was closed, and another goes quiet.
	_, err = records.Close(ctx, coordinatorActor, workerrecords.Op{ID: "close"}, failed, "No longer needed")
	testutil.FailErr(t, "close the failed worker", err)
	startRound(t, store, api.WorkerTask{ID: "job-waits", AfterWorkers: []string{"job-failed"}}, nil)
	workers, queries := recordingWorkers(store), db.New(store)
	blocked := &worker.BlockedPrerequisites{
		List: func(ctx context.Context) ([]worker.BlockedPrerequisite, error) {
			rows, err := queries.ListBlockedWorkerPrerequisites(ctx)
			var out []worker.BlockedPrerequisite
			for _, r := range rows {
				out = append(out, worker.BlockedPrerequisite{ConsumerJobID: r.ConsumerID, ProducerJobID: r.ProducerJobID, Reason: r.Reason})
			}
			return out, err
		},
		Jobs:   roundTasks{"job-waits": {ID: "job-waits", ParentSessionID: "coord-1", Status: api.WorkerStatusPending}},
		Notify: workers.PrerequisiteBlocked,
	}
	blocked.Check(ctx)
	started := time.Now().UTC()
	now := started
	quiet := &worker.QuietRounds{
		Jobs: func(context.Context) ([]api.WorkerTask, error) {
			return []api.WorkerTask{{ID: "job-reviews", ParentSessionID: "coord-1", Status: api.WorkerStatusRunning, CreatedAt: started}}, nil
		},
		Notify: workers.RoundNotice,
		After:  time.Minute,
		Now:    func() time.Time { return now },
	}
	quiet.Check(ctx)
	now = now.Add(time.Minute)
	quiet.Check(ctx)

	// One scan finds something, and another is replaced before it runs.
	scans := scan.NewSQLStore(store)
	testutil.FailErr(t, "request scan", scans.Runs.Insert(ctx, api.CodeScan{
		ID: "scan-1", SessionID: "coord-1", CanonicalPath: t.TempDir(), ScannerID: "lycaon-sast", SourceSnapshotID: "snapshot-1",
		Categories: []api.ScanCategory{api.ScanCategorySecurity}, Status: api.CodeScanStatusPending,
	}, nil, ""))
	running, err := scans.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "claim scan", err)
	won, err := scans.Runs.MarkComplete(ctx, running, &scanoutput.Result{FindingsCount: 1, Findings: []api.SecurityFinding{{
		RuleID: "rule-1", Level: api.FindingLevelHigh, Message: "Unchecked input",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "finding-1"},
	}}})
	testutil.FailErr(t, "complete scan", err)
	if !won {
		t.Fatal("scan did not complete")
	}
	replaceScan(t, scans)

	// A plan's check is declared and passes.
	plans := progress.NewSQLStore(store)
	declared, err := plans.Apply(ctx, "coord-1", progress.Mutation{Replace: []progress.RowSpec{{Label: "work", Objective: &progress.ObjectiveSpec{
		Artifact:  progress.VerificationArtifact{Kind: progress.VerificationArtifactSourceTree, Identity: "root", Version: "v1"},
		Predicate: progress.VerificationPredicate{Kind: progress.VerificationPredicateExitStatus, Selector: "unit", Expected: "0"},
	}}}}, progress.ApplyOptions{TurnID: "turn-1"})
	testutil.FailErr(t, "declare a check", err)
	check := declared.Snapshot.Rows[0].Verification
	run := invocation.ProgramObjectiveBinding{
		ProgramID: "program-1", SessionID: "coord-1", RootSessionID: "coord-1", ToolCallID: "call-1", ToolName: "command",
		RunDisposition: api.VerificationRunDispositionExact, CheckID: check.CheckID, Objective: check.Objective, AdmittedAt: time.Now().UTC(),
	}
	testutil.FailErr(t, "start a run", invocation.NewSQLRecorder(store).VerificationBindings().RecordProgramObjective(ctx, run))
	_, err = plans.Apply(ctx, "coord-1", progress.Mutation{}, progress.ApplyOptions{
		CurrentArtifact: check.Objective.Artifact,
		Observation: &progress.VerificationObservation{
			CheckID: check.CheckID, ReceiptID: "receipt-1", Objective: check.Objective, Method: progress.VerificationMethodChildExit,
			Selector: "unit", Observed: "0", Executed: true,
		},
		Run: &progress.RunEnd{Start: run.RunStart(), ExecutionState: api.VerificationExecutionStateExecuted, ExitCode: new(0)},
	})
	testutil.FailErr(t, "record a passed check", err)
}

// replaceScan asks for a scan and replaces it before it runs.
func replaceScan(t *testing.T, scans *scan.SQLStore) (asked, replacement api.CodeScan) {
	t.Helper()
	ctx := t.Context()
	asked = api.CodeScan{
		ID: "scan-asked", SessionID: "coord-1", CanonicalPath: t.TempDir(), ScannerID: "lycaon-sast",
		Categories: []api.ScanCategory{api.ScanCategorySecurity}, Status: api.CodeScanStatusPending,
		SourceSnapshotID: api.SourceSnapshotWarming,
	}
	testutil.FailErr(t, "request scan", scans.Runs.Insert(ctx, asked, nil, ""))
	stored, err := scans.Reads.Get(ctx, asked.ID)
	testutil.FailErr(t, "read requested scan", err)
	replacement = *stored
	replacement.ID, replacement.SessionID, replacement.AssessmentID = "scan-replacement", "", ""
	replacement.SourceSnapshotID = "published-snapshot"
	testutil.FailErr(t, "insert replacement", scans.Runs.Insert(ctx, replacement, replacement.TargetPaths, ""))
	won, err := scans.Runs.MarkPendingSuperseded(ctx, asked.ID, replacement.ID)
	testutil.FailErr(t, "replace scan", err)
	if !won {
		t.Fatal("scan was not replaced")
	}
	return asked, replacement
}

// An agent may wait on any kind the catalog offers, so each one is written by
// the transition it names.
func TestEveryOfferedEventKindIsWrittenByItsTransition(t *testing.T) {
	store := openHostRecordsTestDB(t)
	runEveryTransition(t, store)
	events, _, err := coordinatorReaders(store).Events(t.Context(), recordrelations.Request{})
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

// alwaysNull says why a column no transition fills is offered at all.
var alwaysNull = map[string]string{
	"tasks.parent_id":                   "worker and scan tasks have no parent task",
	"tasks.current_attempt":             "only a task that can restart as a new attempt has one",
	"requirements.target":               "no offered kind asks for a separate object",
	"requirements.same_content":         "no folder is open here to compare a check with",
	"verification_details.same_content": "no folder is open here to compare a check with",
	"verification_details.reason":       "a run that decides its check needs no reason",
	"verification_details.count":        "an exit status counts nothing",
	"verification_details.refusal_code": "the run was not refused",
	"verification_details.note":         "nobody inspected the result by hand",
}

// A column that is never filled reads as "none", so each one is either filled
// by a real transition or is declared empty with a reason.
func TestEveryOfferedColumnIsFilledOrDeclaredEmpty(t *testing.T) {
	store := openHostRecordsTestDB(t)
	runEveryTransition(t, store)
	for column, filled := range questionColumns(t, coordinatorReaders(store)) {
		if _, declared := alwaysNull[column]; declared == filled {
			t.Errorf("%s: filled = %v, declared empty = %v", column, filled, declared)
		}
	}
}

// A scan that recorded no findings differs from one that found none.
func TestScanDetailsCountOnlyRecordedFindings(t *testing.T) {
	store := openHostRecordsTestDB(t)
	runEveryTransition(t, store)
	for id, want := range map[string]*int64{"scan-1": new(int64(1)), "scan-asked": nil} {
		rows, _, err := coordinatorReaders(store).ScanDetails(t.Context(), recordrelations.Request{Equal: map[string]any{"id": id}})
		testutil.FailErr(t, "read details of "+id, err)
		if len(rows) != 1 || !reflect.DeepEqual(rows[0].FindingCount, want) {
			t.Errorf("details of %s = %+v, want finding count %v", id, rows, want)
		}
	}
}

// reservedValues says what a vocabulary value that no transition reaches is for.
var reservedValues = map[string]string{
	string(questionledgers.OutcomeLost):   "a process whose exit was never observed",
	string(questionledgers.OutcomeNotRun): "a stage or check that was skipped",
}

func TestEveryOutcomeAndRequirementStateIsReachedOrReserved(t *testing.T) {
	store := openHostRecordsTestDB(t)
	runEveryTransition(t, store)
	readers := coordinatorReaders(store)
	reached := map[string]bool{}
	tasks, _, err := readers.Tasks(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read tasks", err)
	for _, task := range tasks {
		if task.Outcome != nil {
			reached[*task.Outcome] = true
		}
	}
	requirements, _, err := readers.Requirements(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read requirements", err)
	for _, req := range requirements {
		reached[req.State] = true
	}
	events, _, err := readers.Events(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read events", err)
	for _, ev := range events {
		if ev.RequirementState != nil {
			reached[*ev.RequirementState] = true
		}
	}
	var values []string
	for _, outcome := range questionledgers.TaskOutcomes() {
		values = append(values, string(outcome))
	}
	for _, state := range questionledgers.RequirementStates() {
		values = append(values, string(state))
	}
	for _, value := range values {
		if _, reserved := reservedValues[value]; reserved == reached[value] {
			t.Errorf("%s: reached = %v, reserved = %v", value, reached[value], reserved)
		}
	}
}

// questionColumns reports, for each nullable column of the question and detail
// relations, whether any row fills it.
func questionColumns(t *testing.T, readers *recordrelations.Readers) map[string]bool {
	t.Helper()
	filled := map[string]bool{}
	bound := reflect.ValueOf(readers).Elem()
	for _, rel := range recordrelations.All() {
		if !slices.Contains([]recordrelations.Name{
			recordrelations.Tasks, recordrelations.Events, recordrelations.Requirements,
			recordrelations.WorkerDetails, recordrelations.ScanDetails, recordrelations.DecisionDetails,
			recordrelations.VerificationDetails,
		}, rel.Name) {
			continue
		}
		read := bound.FieldByNameFunc(func(field string) bool {
			return strings.EqualFold(field, strings.ReplaceAll(string(rel.Name), "_", ""))
		})
		out := read.Call([]reflect.Value{reflect.ValueOf(t.Context()), reflect.ValueOf(recordrelations.Request{})})
		if err, _ := out[1].Interface().(error); err != nil {
			testutil.FailErr(t, "read "+string(rel.Name), err)
		}
		for i, column := range rel.Columns {
			if out[0].Type().Elem().Field(i).Type.Kind() != reflect.Pointer {
				continue
			}
			name := string(rel.Name) + "." + column
			filled[name] = false
			for row := range out[0].Len() {
				filled[name] = filled[name] || !out[0].Index(row).Field(i).IsNil()
			}
		}
	}
	return filled
}

// A round stopped with changes kept opens a promotion, and the requirement its
// event names can be read.
func TestStoppedRoundsWithKeptChangesOpenAReadablePromotion(t *testing.T) {
	ctx := t.Context()
	store := openHostRecordsTestDB(t)
	jobs := worker.NewSQLStore(store)
	startRound(t, store, api.WorkerTask{ID: "job-failed"}, nil)
	failed, err := jobs.FailJob(ctx, claimRound(t, jobs), "boom", nil, nil, "kept-failed", "")
	testutil.FailErr(t, "fail job", err)
	startRound(t, store, api.WorkerTask{ID: "job-canceled"}, nil)
	canceled, err := jobs.CancelJob(ctx, "job-canceled", nil, "kept-canceled", nil)
	testutil.FailErr(t, "cancel job", err)
	if !failed || !canceled {
		t.Fatalf("failed = %v, canceled = %v, want both committed", failed, canceled)
	}

	readers := coordinatorReaders(store)
	events, _, err := readers.Events(ctx, recordrelations.Request{Equal: map[string]any{"kind": "promotion_opened"}})
	testutil.FailErr(t, "read promotions opened", err)
	if len(events) != 2 {
		t.Fatalf("promotions opened = %+v, want one for each stopped round", events)
	}
	for _, ev := range events {
		reqs, _, err := readers.Requirements(ctx, recordrelations.Request{Equal: map[string]any{"id": *ev.RequirementId}})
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
	asked, replacement := replaceScan(t, scans)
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
	tasks, _, err := readers.Tasks(t.Context(), recordrelations.Request{Equal: map[string]any{"id": id}})
	testutil.FailErr(t, "read task "+id, err)
	if len(tasks) != 1 || tasks[0].Outcome == nil || *tasks[0].Outcome != string(outcome) || tasks[0].SettledSeq == nil {
		t.Fatalf("task %s = %+v, want settled %s", id, tasks, outcome)
	}
	events, _, err := readers.Events(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read events of "+id, err)
	events = slices.DeleteFunc(events, func(ev recordrelations.EventsRow) bool { return ev.TaskId == nil || *ev.TaskId != id })
	if len(events) != 1 || tasks[0].StartedSeq == nil || events[0].Seq <= *tasks[0].StartedSeq || events[0].Seq > *tasks[0].SettledSeq {
		t.Fatalf("events of %s = %+v, want one after %v and no later than %d", id, events, tasks[0].StartedSeq, *tasks[0].SettledSeq)
	}
}
