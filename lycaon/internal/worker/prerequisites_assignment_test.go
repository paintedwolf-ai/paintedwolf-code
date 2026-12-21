package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// Invariant I28 (reproducing queue-level test): a producer whose earlier
// results landed and whose final complete round changed nothing (aborted)
// releases its dependents. While an earlier result still has open or shelved
// changes, the dependent stays held as waiting, and landing that earlier result
// publishes the dependent's ready event and releases it.
func TestDependentReleasesWhenFinalCompleteRoundChangedNothing(t *testing.T) {
	database := testdbfixture.Open(t, "events.db")
	testdbseed.InsertSession(t, database, "coord", testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, database, "child-p", testdbseed.DefaultProjectID)
	_, err := database.ExecContext(t.Context(), `UPDATE sessions SET parent_session_id = 'coord' WHERE id = 'child-p'`)
	testutil.FailErr(t, "bind child session", err)
	svc := NewSQLServices(database, 2)
	q := svc.Queue
	q.SetEventOutbox(eventoutbox.New(database, nil))
	records := workerrecords.New(database)
	queries := db.New(database)
	now := timelayout.Format(time.Now().UTC())

	// Seed a long-lived write producer worker with Round 1 (changed files, open)
	// and Round 2 (complete, changed nothing -> aborted).
	writeScope := &api.TaskScope{Mode: api.TaskScopeModeWrite}
	r1ID, err := q.Enqueue(t.Context(), api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child-p",
		WorkspacePath: t.TempDir(), AgentType: "implementer", Scope: writeScope,
		Prompt: "round 1", Brief: "round 1",
	})
	testutil.FailErr(t, "enqueue r1", err)
	workerID := seedProducerWorker(t, database, "coord", "child-p", "producer", "write", now)
	seedRoundRow(t, database, workerID, 1, r1ID, now, true, "cp-1")
	setJobState(t, database, r1ID, api.WorkerStatusComplete, "complete", api.WorkerMergeStatusPending, now)
	seedResultRow(t, database, "res-r1", r1ID, "complete", now)

	r2ID, err := q.Enqueue(t.Context(), api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child-p",
		WorkspacePath: t.TempDir(), AgentType: "implementer", Scope: writeScope,
		Prompt: "round 2", Brief: "round 2",
	})
	testutil.FailErr(t, "enqueue r2", err)
	seedRoundRow(t, database, workerID, 2, r2ID, now, true, "")
	setJobState(t, database, r2ID, api.WorkerStatusComplete, "complete", api.WorkerMergeStatusAborted, now)
	seedResultRow(t, database, "res-r2", r2ID, "complete", now)

	depID, err := q.Enqueue(t.Context(), api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord",
		WorkspacePath: t.TempDir(), AgentType: "repo-researcher",
		Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
		Prompt: "consume", Brief: "consume", AfterWorkers: []string{r1ID},
	})
	testutil.FailErr(t, "enqueue dependent", err)

	// Round 1 still has open changes: dependent must stay held (waiting), never blocked.
	assertDependentState(t, q, queries, records, depID, false, "waiting", false)

	// Shelving Round 1 still holds the dependent (shelved changes have not landed).
	_, err = queries.SetWorkerResultChangeState(t.Context(), db.SetWorkerResultChangeStateParams{
		ResultID: "res-r1", WorkerID: workerID, ChangeState: "shelved",
		OperationID: "shelve-r1", ShelveReason: "hold for review", ChangedAt: db.NullString(now),
	})
	testutil.FailErr(t, "shelve r1", err)
	assertDependentState(t, q, queries, records, depID, false, "waiting", false)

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

type assignmentRoundSpec struct {
	mode       api.TaskScopeMode
	status     api.WorkerStatus
	resStatus  string
	merge      api.WorkerMergeStatus
	settled    bool
	checkpoint string
	changeDisp string // "", "shelved", "landed", "rejected"
}

// Invariant I11: across generated producer histories, every reader
// (NextPendingWorkerJob, ClaimWorkerJob, PrerequisitePending,
// WorkerPrerequisiteStates, and ListBlockedWorkerPrerequisites) agrees with
// api.WorkerAssignmentReady and api.WorkerAssignmentState.
func TestAllReadinessReadersAgreeWithCanonicalRuleAcrossHistories(t *testing.T) {
	type scenario struct {
		name      string
		jobOnly   bool
		closed    bool
		rounds    []assignmentRoundSpec
		wantBlock string // "", "failed", "rejected", "closed"
	}

	var scenarios []scenario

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
					if status == api.WorkerStatusFailed || status == api.WorkerStatusCanceled {
						wantBlock = "failed"
					} else if status == api.WorkerStatusComplete {
						if resStatus != "complete" && resStatus != "open" {
							wantBlock = "rejected"
						} else if mode == api.TaskScopeModeWrite && (merge == api.WorkerMergeStatusRejected || merge == api.WorkerMergeStatusOrphaned) {
							wantBlock = "rejected"
						}
					}
					scenarios = append(scenarios, scenario{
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
				} else if f.settled && (f.merge == api.WorkerMergeStatusRejected || f.merge == api.WorkerMergeStatusOrphaned) {
					wantBlock = "rejected"
				}
				scenarios = append(scenarios, scenario{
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
		scenarios = append(scenarios, scenario{
			name: fmt.Sprintf("read-multi/r2-settled=%v", r2Settled),
			rounds: []assignmentRoundSpec{
				{mode: api.TaskScopeModeRead, status: api.WorkerStatusComplete, resStatus: "complete", settled: true},
				{mode: api.TaskScopeModeRead, status: r2Status, resStatus: r2Res, settled: r2Settled},
			},
		})
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			database := testdbfixture.Open(t, "workers.db")
			testdbseed.InsertSession(t, database, "coord", testdbseed.DefaultProjectID)
			testdbseed.InsertSession(t, database, "child-p", testdbseed.DefaultProjectID)
			_, err := database.ExecContext(t.Context(), `UPDATE sessions SET parent_session_id = 'coord' WHERE id = 'child-p'`)
			testutil.FailErr(t, "bind child session", err)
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
				Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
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
			pending, err := workerops.PrerequisitePending(t.Context(), records.ProducerStateForJob, q.Get, api.WorkerTask{AfterWorkers: []string{firstJobID}})
			testutil.FailErr(t, "PrerequisitePending", err)
			if pending != !wantReady {
				t.Fatalf("PrerequisitePending = %v, want %v", pending, !wantReady)
			}

			// 3. WorkerPrerequisiteStates via Queue.Get (jobstate.Reader.FromRow)
			depTask, ok := q.Get(depID)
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

			// 5. ClaimWorkerJob
			_, claimErr := queries.ClaimWorkerJob(t.Context(), db.ClaimWorkerJobParams{
				ID: depID, StartedAt: db.NullString(now), ClaimedBy: db.NullString("test"),
				ClaimToken: db.NullString("tok-1"), HeartbeatAt: db.NullString(now),
				LeaseExpiresAt: db.NullString(now), EligibleMs: time.Now().UnixMilli(), MaxRunning: 4,
			})
			gotClaimed := claimErr == nil
			if gotClaimed != wantReady {
				t.Fatalf("ClaimWorkerJob claimed=%v (err=%v), want ready=%v", gotClaimed, claimErr, wantReady)
			}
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

func assertDependentState(t *testing.T, q *SQLQueue, queries *db.Queries, records *workerrecords.Store, depID string, wantReady bool, wantDepState string, wantBlocked bool) {
	t.Helper()
	row, err := queries.NextPendingWorkerJob(t.Context(), db.NextPendingWorkerJobParams{ExecutionTarget: "local", ProjectID: ""})
	gotReady := err == nil && row.ID == depID
	if gotReady != wantReady {
		t.Fatalf("NextPendingWorkerJob ready=%v (id=%q err=%v), want %v", gotReady, row.ID, err, wantReady)
	}
	dep, ok := q.Get(depID)
	if !ok || len(dep.Dependencies) != 1 {
		t.Fatalf("dep = %+v, ok=%v", dep, ok)
	}
	if dep.Dependencies[0].State != wantDepState {
		t.Fatalf("dep.Dependencies[0].State = %q, want %q", dep.Dependencies[0].State, wantDepState)
	}
	pending, err := workerops.PrerequisitePending(t.Context(), records.ProducerStateForJob, q.Get, *dep)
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
