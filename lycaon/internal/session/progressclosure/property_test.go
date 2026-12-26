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
	jobID          string
	workerID       string
	handle         string
	status         string
	damaged        bool
	presentedByMsg string // message ID of the first remaining reply that showed it, or ""
	accounted      bool
	noticeID       string
	summaryID      string
	msgOrd         int64
}

func (j *trackedJob) isSucceededOrDamaged() bool {
	return j.damaged || j.status == "complete" || j.status == "open"
}

func (j *trackedJob) isOwed() bool {
	return j.isSucceededOrDamaged() && !j.accounted
}

func (j *trackedJob) isPresentedOwed() bool {
	return j.isOwed() && j.presentedByMsg != ""
}

type trackedReply struct {
	msgID string
	ord   int64
}

type closurePropDriver struct {
	t          *testing.T
	pipeline   *oar.GuardPipeline
	rng        *rand.Rand
	sqlDB      *db.Store
	sessID     string
	repos      *sessionstore.Repositories
	records    *workerrecords.Store
	progStore  *progress.SQLStore
	closure    *progressclosure.Service
	actor      workerrecords.Actor
	jobs       []*trackedJob
	replies    []trackedReply
	openSteps  int
	jobCounter int
	rowID      string
}

func newClosurePropDriver(t *testing.T, pipeline *oar.GuardPipeline, seed uint64) *closurePropDriver {
	t.Helper()
	sqlDB := testdbfixture.Open(t, fmt.Sprintf("prop-%d.db", seed))
	const sessID = "coord-session"
	testdbseed.InsertSession(t, sqlDB, sessID, testdbseed.DefaultProjectID)
	testdbseed.InsertWorkflowRun(t, sqlDB, "run-1", sessID, testdbseed.DefaultProjectID)

	repos := sessionstore.NewSQL(sqlDB)
	records := workerrecords.New(sqlDB)
	return &closurePropDriver{
		t:         t,
		pipeline:  pipeline,
		rng:       rand.New(rand.NewPCG(seed, seed*31+7)),
		sqlDB:     sqlDB,
		sessID:    sessID,
		repos:     repos,
		records:   records,
		progStore: progress.NewSQLStore(sqlDB, repos),
		closure:   progressclosure.New(records),
		actor:     workerrecords.Actor{SessionID: sessID, Role: workerrecords.RoleCoordinator, PrincipalID: sessID},
	}
}

func (d *closurePropDriver) setPlanOpen(wantOpen bool) {
	d.t.Helper()
	ctx := d.t.Context()
	if wantOpen && d.openSteps == 0 {
		if d.rowID == "" {
			res, err := d.progStore.Apply(ctx, d.sessID, progress.Mutation{
				Replace: []progress.RowSpec{{Label: "Deliver work"}},
			}, progress.ApplyOptions{})
			testutil.FailErr(d.t, "seed open plan", err)
			d.rowID = res.Snapshot.Rows[0].ID
		} else {
			pending := progress.ProgressStatePending
			_, err := d.progStore.Apply(ctx, d.sessID, progress.Mutation{
				Update: []progress.UpdateRowSpec{{ID: d.rowID, State: &pending}},
			}, progress.ApplyOptions{})
			testutil.FailErr(d.t, "reopen plan", err)
		}
		d.openSteps = 1
	} else if !wantOpen && d.openSteps > 0 {
		done := progress.ProgressStateDone
		_, err := d.progStore.Apply(ctx, d.sessID, progress.Mutation{
			Update: []progress.UpdateRowSpec{{ID: d.rowID, State: &done}},
		}, progress.ApplyOptions{})
		testutil.FailErr(d.t, "close plan", err)
		d.openSteps = 0
	}
}

func (d *closurePropDriver) finishWorker(status string, damaged, viaSummary bool) *trackedJob {
	d.t.Helper()
	ctx := d.t.Context()
	d.jobCounter++
	jobID := fmt.Sprintf("job-%d", d.jobCounter)
	childID := fmt.Sprintf("child-%d", d.jobCounter)
	name := fmt.Sprintf("worker-%d", d.jobCounter)
	now := timelayout.Format(time.Now().UTC().Add(time.Duration(d.jobCounter) * time.Second))

	_, err := d.sqlDB.ExecContext(ctx, `INSERT INTO sessions (
		id, project_id, owner_person_id, posture, status, parent_session_id, created_at, activity_at, updated_at, root_session_id
	) VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', ?, ?, ?, ?, ?)`,
		childID, testdbseed.DefaultProjectID, d.sessID, now, now, now, d.sessID)
	testutil.FailErr(d.t, "insert child", err)

	w, err := d.records.CreateWorker(ctx, d.actor, workerrecords.Op{ID: "create-" + jobID}, workerrecords.WorkerSpec{
		Name: name, AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: childID,
	})
	testutil.FailErr(d.t, "create worker", err)

	jobRowStatus, resRowStatus, attemptStatus := "complete", "complete", "succeeded"
	switch status {
	case "failed":
		jobRowStatus, resRowStatus, attemptStatus = "failed", "failed", "terminal_failed"
	case "canceled":
		jobRowStatus, resRowStatus, attemptStatus = "canceled", "canceled", "canceled"
	}

	_, err = d.sqlDB.ExecContext(ctx, `INSERT INTO worker_jobs (
		id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at
	) VALUES (?, ?, ?, ?, 'implementer', ?, 'prompt', 'brief', ?)`,
		jobID, testdbseed.DefaultProjectID, d.sessID, childID, jobRowStatus, now)
	testutil.FailErr(d.t, "insert job", err)

	attemptID := uuid.NewString()
	_, err = d.sqlDB.ExecContext(ctx, `INSERT INTO worker_attempts (id, worker_job_id, attempt, claim_token, status, started_at)
	VALUES (?, ?, 1, ?, ?, ?)`, attemptID, jobID, uuid.NewString(), attemptStatus, now)
	testutil.FailErr(d.t, "insert attempt", err)

	round, err := d.records.AdmitRound(ctx, d.actor, workerrecords.Op{ID: "admit-" + jobID}, w.WorkerID, workerrecords.RoundSpec{
		JobID: jobID, ExecutionTarget: "local",
	})
	testutil.FailErr(d.t, "admit round", err)

	handle := fmt.Sprintf("%s#%d", name, round.Ordinal)
	resultJSON := fmt.Sprintf(`{"status":%q,"summary":"finished %s"}`, status, name)
	if damaged {
		resultJSON = `{"status":123}`
	}
	_, err = d.sqlDB.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, worker_attempt_id, status, result_json, created_at)
	VALUES (?, ?, ?, ?, ?, ?)`, handle, jobID, attemptID, resRowStatus, resultJSON, now)
	testutil.FailErr(d.t, "insert result", err)

	_, err = db.New(d.sqlDB).SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
		SettledAt: db.NullString(now), CheckpointID: "", JobID: jobID,
	})
	testutil.FailErr(d.t, "settle round", err)

	tj := &trackedJob{jobID: jobID, workerID: w.WorkerID, handle: handle, status: status, damaged: damaged}
	d.deliverMessage(tj, viaSummary)
	d.jobs = append(d.jobs, tj)
	return tj
}

func (d *closurePropDriver) deliverMessage(tj *trackedJob, viaSummary bool) {
	d.t.Helper()
	ctx := d.t.Context()
	if viaSummary {
		sumID := uuid.NewString()
		wsStatus := api.WorkerSummaryStatus(tj.status)
		if tj.damaged {
			wsStatus = api.WorkerSummaryStatusComplete
		}
		err := d.repos.Transcript.AppendMessages(ctx, d.sessID, api.Message{
			ID: sumID, Role: api.MessageRoleTool, Content: "summary",
			WorkerSummary: &api.WorkerSummaryMeta{
				WorkerID: tj.jobID, ResultHandle: tj.handle, Status: wsStatus, AgentType: "implementer",
			},
		})
		testutil.FailErr(d.t, "append summary", err)
		persisted, err := d.repos.Transcript.GetMessage(ctx, d.sessID, sumID)
		testutil.FailErr(d.t, "read summary ord", err)
		tj.summaryID = sumID
		tj.msgOrd = persisted.Ord
		return
	}
	noticeID := uuid.NewString()
	saved, err := d.repos.Transcript.AppendWorkerNotice(ctx, d.sessID, api.Message{
		ID: noticeID, Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Kind: api.MessageKindHostKick, Content: "notice",
		ContentParts: []api.MessageContentPart{{
			Origin: api.MessageOriginHost, Source: api.ContentSourceWorkerResultData, Authority: api.ContentAuthorityNone, Content: "notice",
		}},
	}, api.WorkerResultRef{JobID: tj.jobID, ResultID: tj.handle, Attempt: 1})
	testutil.FailErr(d.t, "append worker notice", err)
	tj.noticeID = noticeID
	tj.msgOrd = saved.Ord
}

func (d *closurePropDriver) presentReply(shown []*trackedJob) trackedReply {
	d.t.Helper()
	ctx := d.t.Context()
	turnExec, err := d.repos.Turns.BeginTurn(ctx, sessionstore.TurnStart{
		SessionID: d.sessID, ProjectID: testdbseed.DefaultProjectID, Origin: sessionstore.TurnOriginUser, InputJSON: "{}",
	})
	testutil.FailErr(d.t, "begin turn", err)

	var notices, summaries []string
	for _, j := range shown {
		if j.noticeID != "" {
			notices = append(notices, j.noticeID)
		}
		if j.summaryID != "" {
			summaries = append(summaries, j.summaryID)
		}
	}
	outputID := uuid.NewString()
	replyMsgID := uuid.NewString()
	_, err = d.repos.Turns.SettleModelOutput(ctx, sessionstore.ModelOutput{
		ID: outputID, TurnAttemptID: turnExec.Attempt.ID, SessionID: d.sessID,
		Iteration: 1, MessageID: replyMsgID, Content: "reply",
		WorkerNotices: notices, WorkerSummaries: summaries,
	})
	testutil.FailErr(d.t, "settle model output", err)
	err = d.repos.Transcript.AppendMessages(ctx, d.sessID, api.Message{
		ID: replyMsgID, Role: api.MessageRoleAssistant, Content: "reply",
	})
	testutil.FailErr(d.t, "project reply message", err)
	_, err = d.repos.Turns.FinishTurn(ctx, turnExec.Turn.ID, turnExec.Attempt.ID, sessionstore.TurnStatusComplete, outputID, "{}", "")
	testutil.FailErr(d.t, "finish turn", err)

	saved, err := d.repos.Transcript.GetMessage(ctx, d.sessID, replyMsgID)
	testutil.FailErr(d.t, "read reply ord", err)
	for _, j := range shown {
		if j.presentedByMsg == "" {
			j.presentedByMsg = replyMsgID
		}
	}
	rep := trackedReply{msgID: replyMsgID, ord: saved.Ord}
	d.replies = append(d.replies, rep)
	return rep
}

func (d *closurePropDriver) rewindTo(anchor trackedReply) {
	d.t.Helper()
	ctx := d.t.Context()
	opID := uuid.NewString()
	testutil.FailErr(d.t, "prepare rewind", d.repos.Rewind.PrepareRewind(ctx, sessionstore.RewindOperation{
		ID: opID, SessionID: d.sessID, AnchorMessageID: anchor.msgID, InputDigest: "prop",
	}))
	testutil.FailErr(d.t, "phase applying", d.repos.Rewind.SetRewindPhase(ctx, opID, sessionstore.RewindApplying, ""))
	testutil.FailErr(d.t, "phase files_applied", d.repos.Rewind.SetRewindPhase(ctx, opID, sessionstore.RewindFilesApplied, ""))
	_, err := d.repos.Rewind.CommitRewind(ctx, opID, d.sessID, anchor.msgID, api.RewindSessionResponse{})
	testutil.FailErr(d.t, "commit rewind", err)

	// Rewind clears progress rows; update our oracle model of remaining replies and messages.
	d.openSteps = 0
	d.rowID = ""
	removedReplies := map[string]bool{}
	kept := d.replies[:0]
	for _, r := range d.replies {
		if r.ord >= anchor.ord {
			removedReplies[r.msgID] = true
			continue
		}
		kept = append(kept, r)
	}
	d.replies = kept
	for _, j := range d.jobs {
		if removedReplies[j.presentedByMsg] {
			j.presentedByMsg = ""
		}
		if j.msgOrd >= anchor.ord {
			j.noticeID = ""
			j.summaryID = ""
			j.msgOrd = 0
		}
	}
}

func (d *closurePropDriver) checkOracle(tool string) {
	d.t.Helper()
	ctx := d.t.Context()

	presentedRec, err := d.closure.PresentedReconciliation(ctx, d.sessID)
	testutil.FailErr(d.t, "presented reconciliation", err)
	allRec, err := d.closure.Reconciliation(ctx, d.sessID)
	testutil.FailErr(d.t, "full reconciliation", err)

	var wantPresented, wantAll []string
	for _, j := range d.jobs {
		if j.isOwed() {
			wantAll = append(wantAll, j.jobID)
		}
		if j.isPresentedOwed() {
			wantPresented = append(wantPresented, j.jobID)
		}
	}
	slices.Sort(wantPresented)
	slices.Sort(wantAll)

	var gotPresented, gotAll []string
	if presentedRec != nil {
		gotPresented = append([]string(nil), presentedRec.Jobs...)
		slices.Sort(gotPresented)
	}
	if allRec != nil {
		gotAll = append([]string(nil), allRec.Jobs...)
		slices.Sort(gotAll)
	}
	if !slices.Equal(gotPresented, wantPresented) {
		d.t.Fatalf("presented owed jobs = %v, oracle wants %v", gotPresented, wantPresented)
	}
	if !slices.Equal(gotAll, wantAll) {
		d.t.Fatalf("all owed jobs = %v, oracle wants %v", gotAll, wantAll)
	}
	if allRec != nil {
		for _, u := range allRec.Unaccounted {
			for _, j := range d.jobs {
				if j.handle == u.Handle && j.damaged && u.Summary != "its report couldn't be read" {
					d.t.Fatalf("damaged handle %s summary = %q", u.Handle, u.Summary)
				}
			}
		}
	}

	activeRec := presentedRec
	if d.openSteps == 0 {
		activeRec = nil
	}
	gc := oar.NewGuardContext()
	guard.ObserveProgressReconciliationBeforeDispatch(&api.Session{ID: d.sessID}, d.openSteps, tool, activeRec, gc)
	res, err := d.pipeline.EvaluateBlock(ctx, oar.AnchorCoordinatorPreInvoke, gc)
	testutil.FailErr(d.t, "evaluate coordinator pre-invoke", err)
	refused := res != nil && res.Decision != nil && res.Decision.Code == policycode.ProgressReconciliationRequired
	wantRefused := progress.IsProgressGatedTool(tool) && d.openSteps > 0 && len(wantPresented) > 0
	if refused != wantRefused {
		d.t.Fatalf("tool=%s openSteps=%d presented=%v: refused=%v, oracle wants %v", tool, d.openSteps, wantPresented, refused, wantRefused)
	}
}

func (d *closurePropDriver) runDeterministicScenarios() {
	d.t.Helper()
	ctx := d.t.Context()

	// 1. Mid-reply arrival: second start in one reply goes through before a new reply shows it.
	d.setPlanOpen(true)
	d.presentReply(nil)
	d.checkOracle("task")
	lateArrival := d.finishWorker("complete", false, true)
	d.checkOracle("task")

	// 2. Standing summary in history becomes presented when the next reply settles.
	history, err := d.repos.Transcript.GetMessages(ctx, d.sessID)
	testutil.FailErr(d.t, "read history", err)
	if !slices.Contains(workercompletion.CurrentWorkerSummaries(history), lateArrival.summaryID) {
		d.t.Fatalf("CurrentWorkerSummaries missed standing summary %q", lateArrival.summaryID)
	}
	d.presentReply([]*trackedJob{lateArrival})
	d.checkOracle("task")

	// 3. Rewind: notice stands BEFORE the rewind anchor while its reply is REMOVED.
	// Earlier reply's showing stays; removed reply's showing clears until the next reply shows the standing notice again.
	preRewindNotice := d.finishWorker("complete", false, false)
	rewindAnchor := d.presentReply([]*trackedJob{preRewindNotice})
	d.checkOracle("task")
	d.rewindTo(rewindAnchor)
	d.setPlanOpen(true)
	d.checkOracle("task") // lateArrival stays presented; preRewindNotice is NOT presented yet
	d.presentReply([]*trackedJob{preRewindNotice})
	d.checkOracle("task") // preRewindNotice counts as presented again with the new reply!

	// 4. Shortening the chat (compaction) between showing and answering keeps the debt owed.
	_, err = d.sqlDB.ExecContext(ctx, `DELETE FROM messages WHERE id = ?`, lateArrival.summaryID)
	testutil.FailErr(d.t, "compact summary message", err)
	d.checkOracle("task")

	// 5. Damaged result_json row beside healthy ones stays owed under its handle.
	damagedJob := d.finishWorker("complete", true, false)
	d.presentReply([]*trackedJob{damagedJob})
	d.checkOracle("task")

	_, err = d.progStore.Apply(ctx, d.sessID, progress.Mutation{
		AcknowledgeResults: []string{lateArrival.handle, preRewindNotice.handle, damagedJob.handle},
	}, progress.ApplyOptions{PrincipalID: d.sessID, Reconciler: d.closure})
	testutil.FailErr(d.t, "ack initial jobs", err)
	lateArrival.accounted = true
	preRewindNotice.accounted = true
	damagedJob.accounted = true
	d.checkOracle("task")
}

func (d *closurePropDriver) runRandomSteps(steps int) {
	d.t.Helper()
	ctx := d.t.Context()
	statuses := []string{"complete", "open", "partial", "failed", "canceled"}
	tools := []string{"task", "write", "read"}

	for step := range steps {
		switch d.rng.IntN(10) {
		case 0, 1:
			st := statuses[d.rng.IntN(len(statuses))]
			d.finishWorker(st, st == "complete" && d.rng.IntN(5) == 0, d.rng.IntN(2) == 0)
		case 2:
			var unpresented []*trackedJob
			for _, j := range d.jobs {
				if j.presentedByMsg == "" && (j.noticeID != "" || j.summaryID != "") {
					unpresented = append(unpresented, j)
				}
			}
			if len(unpresented) > 0 {
				d.presentReply(unpresented[:1+d.rng.IntN(len(unpresented))])
			}
		case 3:
			var unacc []*trackedJob
			for _, j := range d.jobs {
				if !j.accounted {
					unacc = append(unacc, j)
				}
			}
			if len(unacc) > 0 {
				pick := unacc[d.rng.IntN(len(unacc))]
				_, err := d.progStore.Apply(ctx, d.sessID, progress.Mutation{
					AcknowledgeResults: []string{pick.handle},
				}, progress.ApplyOptions{PrincipalID: d.sessID, Reconciler: d.closure})
				testutil.FailErr(d.t, fmt.Sprintf("step %d ack %s", step, pick.handle), err)
				pick.accounted = true
			}
		case 4:
			d.setPlanOpen(d.openSteps == 0)
		case 5:
			// Compaction removes messages without rewinding turns; keep reply rows for rewind anchors.
			_, err := d.sqlDB.ExecContext(ctx, `DELETE FROM messages WHERE session_id = ? AND role != 'assistant'`, d.sessID)
			testutil.FailErr(d.t, "compact non-assistant messages", err)
			for _, j := range d.jobs {
				if j.presentedByMsg == "" {
					j.noticeID, j.summaryID, j.msgOrd = "", "", 0
				}
			}
		case 6:
			if len(d.replies) > 0 {
				d.rewindTo(d.replies[d.rng.IntN(len(d.replies))])
			}
		case 7:
			d.repos = sessionstore.NewSQL(d.sqlDB)
			d.records = workerrecords.New(d.sqlDB)
			d.progStore = progress.NewSQLStore(d.sqlDB, d.repos)
			d.closure = progressclosure.New(d.records)
		case 8:
			fault := progressclosure.New(&failingAccounts{inner: d.records, listErr: errors.New("io error")})
			if _, err := fault.PresentedReconciliation(ctx, d.sessID); err == nil {
				d.t.Fatalf("step %d: failed read returned nil error", step)
			}
		case 9:
			d.checkOracle(tools[d.rng.IntN(len(tools))])
		}
		d.checkOracle(tools[d.rng.IntN(len(tools))])
	}
}

// TestStoredProgressClosureStatefulProperty drives random sequences of worker
// finishes, notice and history-summary presentations, mid-reply arrivals,
// chat rewind, transcript shortening, damaged result_json rows, pre- and
// post-presentation accounting, checklist open/closed toggles, restarts, and
// read failures over real SQLite, checking every step against an independent
// oracle of what was shown.
func TestStoredProgressClosureStatefulProperty(t *testing.T) {
	pipeline := oartest.NewCoordinatorGuardPipeline(t)
	if pipeline == nil {
		t.Fatal("stock coordinator guard pipeline failed to load")
	}
	for seed := uint64(1); seed <= 8; seed++ {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			d := newClosurePropDriver(t, pipeline, seed)
			d.runDeterministicScenarios()
			d.runRandomSteps(60)
		})
	}
}
