package progressclosure_test

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/progressclosure"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type trackedJob struct {
	jobID     string
	workerID  string
	handle    string
	status    string // complete|open|partial|failed|canceled
	damaged   bool
	presented bool // tracked by the oracle from what was actually shown in a settled reply
	accounted bool
	noticeID  string
	summaryID string
}

func (j *trackedJob) isSucceededOrDamaged() bool {
	return j.damaged || j.status == "complete" || j.status == "open"
}

func (j *trackedJob) isOwed() bool {
	return j.isSucceededOrDamaged() && j.presented && !j.accounted
}

// TestStoredProgressClosureStatefulProperty drives random sequences of worker
// finishes, notice and history-summary presentations, mid-reply arrivals,
// transcript shortening/compaction, damaged result_json rows, pre- and
// post-presentation accounting, checklist open/closed toggles, restarts, and
// read failures over real SQLite, checking every step against an independent
// oracle of what was shown.
func TestStoredProgressClosureStatefulProperty(t *testing.T) {
	pipeline := oartest.NewCoordinatorGuardPipeline(t)
	if pipeline == nil {
		t.Fatal("stock coordinator guard pipeline failed to load")
	}

	const seeds = 8
	const stepsPerSeed = 60
	for seed := uint64(1); seed <= seeds; seed++ {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			runProgressClosureProperty(t, pipeline, seed, stepsPerSeed)
		})
	}
}

func runProgressClosureProperty(t *testing.T, pipeline *oar.GuardPipeline, seed uint64, steps int) {
	t.Helper()
	ctx := t.Context()
	rng := rand.New(rand.NewPCG(seed, seed*31+7))

	sqlDB := testdbfixture.Open(t, fmt.Sprintf("prop-%d.db", seed))
	const sessID = "coord-session"
	testdbseed.InsertSession(t, sqlDB, sessID, testdbseed.DefaultProjectID)
	testdbseed.InsertWorkflowRun(t, sqlDB, "run-1", sessID, testdbseed.DefaultProjectID)

	repos := sessionstore.NewSQL(sqlDB)
	records := workerrecords.New(sqlDB)
	progStore := progress.NewSQLStore(sqlDB, repos)
	closure := progressclosure.New(records)
	actor := workerrecords.Actor{SessionID: sessID, Role: workerrecords.RoleCoordinator, PrincipalID: sessID}

	// Open a turn attempt so SettleModelOutput can commit real model_outputs + presentations.
	turnExec, err := repos.Turns.BeginTurn(ctx, sessionstore.TurnStart{
		SessionID: sessID,
		ProjectID: testdbseed.DefaultProjectID,
		Origin:    sessionstore.TurnOriginUser,
		InputJSON: "{}",
	})
	testutil.FailErr(t, "begin turn", err)

	var (
		jobs       []*trackedJob
		openSteps  int
		iter       int
		jobCounter int
		rowID      string
	)

	setPlanOpen := func(wantOpen bool) {
		t.Helper()
		if wantOpen && openSteps == 0 {
			if rowID == "" {
				res, err := progStore.Apply(ctx, sessID, progress.Mutation{
					Replace: []progress.RowSpec{{Label: "Deliver work"}},
				}, progress.ApplyOptions{})
				testutil.FailErr(t, "seed open plan", err)
				rowID = res.Snapshot.Rows[0].ID
			} else {
				pending := progress.ProgressStatePending
				_, err := progStore.Apply(ctx, sessID, progress.Mutation{
					Update: []progress.UpdateRowSpec{{ID: rowID, State: &pending}},
				}, progress.ApplyOptions{})
				testutil.FailErr(t, "reopen plan", err)
			}
			openSteps = 1
		} else if !wantOpen && openSteps > 0 {
			done := progress.ProgressStateDone
			_, err := progStore.Apply(ctx, sessID, progress.Mutation{
				Update: []progress.UpdateRowSpec{{ID: rowID, State: &done}},
			}, progress.ApplyOptions{})
			testutil.FailErr(t, "close plan", err)
			openSteps = 0
		}
	}

	finishWorker := func(status string, damaged bool, viaSummary bool) *trackedJob {
		t.Helper()
		jobCounter++
		jobID := fmt.Sprintf("job-%d", jobCounter)
		childID := fmt.Sprintf("child-%d", jobCounter)
		name := fmt.Sprintf("worker-%d", jobCounter)
		now := timelayout.Format(time.Now().UTC().Add(time.Duration(jobCounter) * time.Second))

		_, err := sqlDB.ExecContext(ctx, `INSERT INTO sessions (
			id, project_id, owner_person_id, posture, status, parent_session_id, created_at, activity_at, updated_at, root_session_id
		) VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', ?, ?, ?, ?, ?)`,
			childID, testdbseed.DefaultProjectID, sessID, now, now, now, sessID)
		testutil.FailErr(t, "insert child", err)

		w, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create-" + jobID}, workerrecords.WorkerSpec{
			Name: name, AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: childID,
		})
		testutil.FailErr(t, "create worker", err)

		jobRowStatus := "complete"
		resRowStatus := "complete"
		attemptStatus := "succeeded"
		switch status {
		case "failed":
			jobRowStatus, resRowStatus, attemptStatus = "failed", "failed", "terminal_failed"
		case "canceled":
			jobRowStatus, resRowStatus, attemptStatus = "canceled", "canceled", "canceled"
		}

		_, err = sqlDB.ExecContext(ctx, `INSERT INTO worker_jobs (
			id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at
		) VALUES (?, ?, ?, ?, 'implementer', ?, 'prompt', 'brief', ?)`,
			jobID, testdbseed.DefaultProjectID, sessID, childID, jobRowStatus, now)
		testutil.FailErr(t, "insert job", err)

		attemptID := uuid.NewString()
		_, err = sqlDB.ExecContext(ctx, `INSERT INTO worker_attempts (id, worker_job_id, attempt, claim_token, status, started_at)
		VALUES (?, ?, 1, ?, ?, ?)`, attemptID, jobID, uuid.NewString(), attemptStatus, now)
		testutil.FailErr(t, "insert attempt", err)

		round, err := records.AdmitRound(ctx, actor, workerrecords.Op{ID: "admit-" + jobID}, w.WorkerID, workerrecords.RoundSpec{
			JobID: jobID, ExecutionTarget: "local",
		})
		testutil.FailErr(t, "admit round", err)

		handle := fmt.Sprintf("%s#%d", name, round.Ordinal)
		resultJSON := fmt.Sprintf(`{"status":%q,"summary":"finished %s"}`, status, name)
		if damaged {
			resultJSON = `{"status":123}`
		}
		_, err = sqlDB.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, worker_attempt_id, status, result_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`, handle, jobID, attemptID, resRowStatus, resultJSON, now)
		testutil.FailErr(t, "insert result", err)

		_, err = db.New(sqlDB).SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
			SettledAt: db.NullString(now), CheckpointID: "", JobID: jobID,
		})
		testutil.FailErr(t, "settle round", err)

		tj := &trackedJob{
			jobID:    jobID,
			workerID: w.WorkerID,
			handle:   handle,
			status:   status,
			damaged:  damaged,
		}
		if viaSummary {
			sumID := uuid.NewString()
			wsStatus := api.WorkerSummaryStatus(status)
			if damaged {
				wsStatus = api.WorkerSummaryStatusComplete
			}
			err := repos.Transcript.AppendMessages(ctx, sessID, api.Message{
				ID:      sumID,
				Role:    api.MessageRoleTool,
				Content: "summary",
				WorkerSummary: &api.WorkerSummaryMeta{
					WorkerID:     jobID,
					ResultHandle: handle,
					Status:       wsStatus,
					AgentType:    "implementer",
				},
			})
			testutil.FailErr(t, "append summary", err)
			tj.summaryID = sumID
		} else {
			noticeID := uuid.NewString()
			_, err := repos.Transcript.AppendWorkerNotice(ctx, sessID, api.Message{
				ID:      noticeID,
				Role:    api.MessageRoleUser,
				Origin:  api.MessageOriginHost,
				Kind:    api.MessageKindHostKick,
				Content: "notice",
				ContentParts: []api.MessageContentPart{{
					Origin:    api.MessageOriginHost,
					Source:    api.ContentSourceWorkerResultData,
					Authority: api.ContentAuthorityNone,
					Content:   "notice",
				}},
			}, api.WorkerResultRef{JobID: jobID, ResultID: handle, Attempt: 1})
			testutil.FailErr(t, "append worker notice", err)
			tj.noticeID = noticeID
		}
		jobs = append(jobs, tj)
		return tj
	}

	presentReply := func(shown []*trackedJob) {
		t.Helper()
		iter++
		var notices, summaries []string
		for _, j := range shown {
			if j.noticeID != "" {
				notices = append(notices, j.noticeID)
			}
			if j.summaryID != "" {
				summaries = append(summaries, j.summaryID)
			}
		}
		msgID := uuid.NewString()
		_, err := repos.Turns.SettleModelOutput(ctx, sessionstore.ModelOutput{
			ID:              uuid.NewString(),
			TurnAttemptID:   turnExec.Attempt.ID,
			SessionID:       sessID,
			Iteration:       iter,
			MessageID:       msgID,
			Content:         "reply",
			WorkerNotices:   notices,
			WorkerSummaries: summaries,
		})
		testutil.FailErr(t, "settle model output", err)
		for _, j := range shown {
			j.presented = true
		}
	}

	checkOracle := func(tool string) {
		t.Helper()
		rec, err := closure.Reconciliation(ctx, sessID)
		testutil.FailErr(t, "reconciliation", err)

		var wantJobs []string
		for _, j := range jobs {
			if j.isOwed() {
				wantJobs = append(wantJobs, j.jobID)
			}
		}
		slices.Sort(wantJobs)

		var gotJobs []string
		if rec != nil {
			gotJobs = append([]string(nil), rec.Jobs...)
			slices.Sort(gotJobs)
		}
		if !slices.Equal(gotJobs, wantJobs) {
			t.Fatalf("owed jobs = %v, oracle wants %v", gotJobs, wantJobs)
		}
		if rec != nil {
			for _, u := range rec.Unaccounted {
				for _, j := range jobs {
					if j.handle == u.Handle && j.damaged && u.Summary != "its report couldn't be read" {
						t.Fatalf("damaged handle %s summary = %q", u.Handle, u.Summary)
					}
				}
			}
		}

		// Check refusal gate against oracle.
		activeRec := rec
		if openSteps == 0 {
			activeRec = nil
		}
		gc := oar.NewGuardContext()
		guard.ObserveProgressReconciliationBeforeDispatch(&api.Session{ID: sessID}, openSteps, tool, activeRec, gc)
		res, err := pipeline.EvaluateBlock(ctx, oar.AnchorCoordinatorPreInvoke, gc)
		testutil.FailErr(t, "evaluate coordinator pre-invoke", err)
		refused := res != nil && res.Decision != nil && res.Decision.Code == policycode.ProgressReconciliationRequired
		wantRefused := progress.IsProgressGatedTool(tool) && openSteps > 0 && len(wantJobs) > 0
		if refused != wantRefused {
			t.Fatalf("tool=%s openSteps=%d owed=%v: refused=%v, oracle wants %v", tool, openSteps, wantJobs, refused, wantRefused)
		}
	}

	// Deterministic scenario 1 (N42 / 175 C): a result finishes and is delivered
	// between two starts of ONE reply — the second start MUST go through because
	// the new result was not presented with the current reply.
	setPlanOpen(true)
	presentReply(nil)
	checkOracle("task")
	lateArrival := finishWorker("complete", false, true)
	checkOracle("task") // second start in the same reply MUST go through!
	// Now a reply settles with that summary standing in history (user writes next):
	history, err := repos.Transcript.GetMessages(ctx, sessID)
	testutil.FailErr(t, "read history", err)
	if !slices.Contains(workercompletion.CurrentWorkerSummaries(history), lateArrival.summaryID) {
		t.Fatalf("CurrentWorkerSummaries missed standing summary %q", lateArrival.summaryID)
	}
	presentReply([]*trackedJob{lateArrival})
	checkOracle("task") // now owed and refused!

	// Deterministic scenario 2: chat shortening/compaction removes the summary
	// message from `messages` between showing and answering — debt MUST stay owed!
	_, err = sqlDB.ExecContext(ctx, `DELETE FROM messages WHERE id = ?`, lateArrival.summaryID)
	testutil.FailErr(t, "compact summary message", err)
	checkOracle("task")

	// Deterministic scenario 3: damaged result_json beside healthy one.
	damagedJob := finishWorker("complete", true, false)
	presentReply([]*trackedJob{damagedJob})
	checkOracle("task")

	// Account for both to return to clean state before random walk.
	_, err = progStore.Apply(ctx, sessID, progress.Mutation{
		AcknowledgeResults: []string{lateArrival.handle, damagedJob.handle},
	}, progress.ApplyOptions{PrincipalID: sessID, Reconciler: closure})
	testutil.FailErr(t, "ack initial jobs", err)
	lateArrival.accounted = true
	damagedJob.accounted = true
	checkOracle("task")

	statuses := []string{"complete", "open", "partial", "failed", "canceled"}
	tools := []string{"task", "write", "read"}

	for step := range steps {
		switch rng.IntN(9) {
		case 0, 1: // finish worker (healthy or damaged, notice or summary)
			st := statuses[rng.IntN(len(statuses))]
			damaged := st == "complete" && rng.IntN(5) == 0
			viaSummary := rng.IntN(2) == 0
			finishWorker(st, damaged, viaSummary)

		case 2: // present subset of unpresented jobs whose message is still in history
			var unpresented []*trackedJob
			for _, j := range jobs {
				if !j.presented && (j.noticeID != "" || j.summaryID != "") {
					unpresented = append(unpresented, j)
				}
			}
			if len(unpresented) > 0 {
				n := 1 + rng.IntN(len(unpresented))
				presentReply(unpresented[:n])
			}

		case 3: // account for a random unaccounted job (including BEFORE presentation!)
			var unacc []*trackedJob
			for _, j := range jobs {
				if !j.accounted {
					unacc = append(unacc, j)
				}
			}
			if len(unacc) > 0 {
				pick := unacc[rng.IntN(len(unacc))]
				_, err := progStore.Apply(ctx, sessID, progress.Mutation{
					AcknowledgeResults: []string{pick.handle},
				}, progress.ApplyOptions{PrincipalID: sessID, Reconciler: closure})
				testutil.FailErr(t, fmt.Sprintf("step %d ack %s", step, pick.handle), err)
				pick.accounted = true
			}

		case 4: // toggle plan open/closed
			setPlanOpen(openSteps == 0)

		case 5: // shorten/compact chat messages after presentation
			_, err := sqlDB.ExecContext(ctx, `DELETE FROM messages WHERE session_id = ?`, sessID)
			testutil.FailErr(t, "compact transcript", err)
			// Only already-presented jobs stay presented; unpresented ones lost their messages.
			for _, j := range jobs {
				if !j.presented {
					j.noticeID = ""
					j.summaryID = ""
				}
			}

		case 6: // restart: brand-new in-memory services over the same SQLite DB
			repos = sessionstore.NewSQL(sqlDB)
			records = workerrecords.New(sqlDB)
			progStore = progress.NewSQLStore(sqlDB, repos)
			closure = progressclosure.New(records)

		case 7: // failed DB read: must return an error, never nil/empty
			fault := progressclosure.New(&failingAccounts{inner: records, listErr: errors.New("io error")})
			if _, err := fault.Reconciliation(ctx, sessID); err == nil {
				t.Fatalf("step %d: failed read returned nil error", step)
			}

		case 8: // check a tool start
			checkOracle(tools[rng.IntN(len(tools))])
		}

		// Check oracle after every mutation step.
		checkOracle(tools[rng.IntN(len(tools))])
	}
}
