package workerops_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func seedChildSession(t *testing.T, f *fixture, id string) {
	t.Helper()
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'repo-researcher', ?, ?, ?, 'coord', NULL)`, id, testdbseed.DefaultProjectID, now(), now(), now())
	testutil.FailErr(t, "insert child session "+id, err)
}

func seedChildJob(t *testing.T, f *fixture, jobID, childSessionID string, status api.WorkerStatus) {
	t.Helper()
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES (?, ?, 'coord', ?, 'repo-researcher', ?, 'p', 'b', ?)`, jobID, testdbseed.DefaultProjectID, childSessionID, string(status), now())
	testutil.FailErr(t, "insert job "+jobID, err)
	f.jobs[jobID] = &api.WorkerTask{ID: jobID, Status: status}
}

func TestInstructEnforcesAffirmativeEligibilityAfterReplayAndBeforeMutation(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	seedChildSession(t, f, "child-inh")
	w, err := f.records.CreateWorker(ctx, f.coord, workerrecords.Op{ID: "w-inh"}, workerrecords.WorkerSpec{
		Name:           "w-inherited",
		ChildSessionID: "child-inh",
		AgentType:      "ok-worker",
		ScopeMode:      "read",
	})
	testutil.FailErr(t, "create worker", err)
	seedChildJob(t, f, "job-inh", "child-inh", api.WorkerStatusRunning)
	_, err = f.records.StartRound(ctx, f.coord, workerrecords.Op{ID: "r-inh"}, w.WorkerID, workerrecords.RoundStart{
		JobID: "job-inh", ExecutionTarget: "local", Instruction: "start",
	})
	testutil.FailErr(t, "start round", err)

	denied := false
	profiles := map[string]bool{"coordinator": true, "ok_profile": true, "missing_coord": false}
	agentProfiles := map[string]string{"ok-worker": "ok_profile", "bad-worker": "missing_coord"}

	var observedDenials int
	f.svc.CoordinationGate = &workeradmission.CoordinationRecordsGate{
		ProfileAllowsCoordination: func(_ context.Context, _, profileID string) (bool, bool) {
			allowed, ok := profiles[profileID]
			return allowed, ok
		},
		ResolveAgentProfile: func(agentType string) (string, bool) {
			p, ok := agentProfiles[agentType]
			return p, ok
		},
		CheckRuleDenial: func(context.Context, string, string, string, string) (*workeradmission.CoordinationRuleDenial, error) {
			if !denied {
				return nil, nil
			}
			return &workeradmission.CoordinationRuleDenial{
				Category: "records",
				Pattern:  "coordination",
				UnitID:   "approvals/rules/no-coord",
				Scope:    "project",
			}, nil
		},
		OnRuleDenied: func(string, workeradmission.CoordinationRuleDenial) {
			observedDenials++
		},
	}

	var enqueues int
	enqueue := func(context.Context, workerops.RoundJob) (string, string, error) {
		enqueues++
		return "job-new", "local", nil
	}

	// 1. Direct call bypassing tool wrappers succeeds when eligible.
	first, err := f.svc.Instruct(ctx, f.coord, workerrecords.Op{ID: "op-ok"}, workerops.Instruction{
		Worker: "w-inherited", Instructions: "First note", CallerProfile: "coordinator",
	}, enqueue)
	testutil.FailErr(t, "eligible instruct", err)

	// 2. Default instruction (no AgentType override) checks inherited worker profile.
	profiles["ok_profile"] = false
	_, err = f.svc.Instruct(ctx, f.coord, workerrecords.Op{ID: "op-inherited-omitted"}, workerops.Instruction{
		Worker: "w-inherited", Instructions: "Should refuse", CallerProfile: "coordinator",
	}, enqueue)
	var rej *toolrejection.ToolReject
	if !errors.As(err, &rej) || rej.Code != workeradmission.CodeCoordinationRecordsProfileRequired || rej.Data["records_profile"] != "ok_profile" {
		t.Fatalf("default instruct with inherited profile missing coordination = %v, want %s", err, workeradmission.CodeCoordinationRecordsProfileRequired)
	}
	profiles["ok_profile"] = true

	// 3. Agent override checks override profile before any mutation.
	_, err = f.svc.Instruct(ctx, f.coord, workerrecords.Op{ID: "op-override-omitted"}, workerops.Instruction{
		Worker: "w-inherited", Instructions: "Switch agent", AgentType: "bad-worker", CallerProfile: "coordinator",
	}, enqueue)
	if !errors.As(err, &rej) || rej.Code != workeradmission.CodeCoordinationRecordsProfileRequired || rej.Data["records_profile"] != "missing_coord" {
		t.Fatalf("override instruct missing coordination = %v, want %s", err, workeradmission.CodeCoordinationRecordsProfileRequired)
	}

	// 4. Empty caller profile fails closed with typed unavailability.
	_, err = f.svc.Instruct(ctx, f.coord, workerrecords.Op{ID: "op-empty-caller"}, workerops.Instruction{
		Worker: "w-inherited", Instructions: "Missing caller profile", CallerProfile: "",
	}, enqueue)
	if !errors.Is(err, workeradmission.ErrCoordinationAuthorityUnavailable) {
		t.Fatalf("empty caller profile = %v, want ErrCoordinationAuthorityUnavailable", err)
	}

	// 5. Deny rule refuses new instruction, records transition, leaves messages and queue untouched,
	//    while replaying op-ok STILL returns its original receipt.
	denied = true
	_, err = f.svc.Instruct(ctx, f.coord, workerrecords.Op{ID: "op-denied"}, workerops.Instruction{
		Worker: "w-inherited", Instructions: "Blocked", Goal: "Must not mutate charter", CallerProfile: "coordinator",
	}, enqueue)
	if !errors.As(err, &rej) || rej.Code != workeradmission.CodeCoordinationRecordsDenied || observedDenials != 1 {
		t.Fatalf("denied instruct = %v observed=%d, want %s", err, observedDenials, workeradmission.CodeCoordinationRecordsDenied)
	}
	replayed, err := f.svc.Instruct(ctx, f.coord, workerrecords.Op{ID: "op-ok"}, workerops.Instruction{
		Worker: "w-inherited", Instructions: "First note", CallerProfile: "coordinator",
	}, enqueue)
	testutil.FailErr(t, "replay after deny rule", err)
	if replayed.InstructionSeq != first.InstructionSeq {
		t.Fatalf("replay seq = %d, want %d", replayed.InstructionSeq, first.InstructionSeq)
	}
	if enqueues != 0 {
		t.Fatalf("refused instructions triggered %d enqueues, want 0", enqueues)
	}
	msgs, err := f.records.History(ctx, f.coord, w.WorkerID, 0, 100)
	testutil.FailErr(t, "list messages", err)
	if len(msgs) != 2 {
		t.Fatalf("messages count = %d, want 2 (refusals must leave messages unchanged)", len(msgs))
	}
	gotW, err := f.records.Worker(ctx, f.coord, w.WorkerID)
	testutil.FailErr(t, "worker after refusal", err)
	if gotW.Charter.Goal == "Must not mutate charter" {
		t.Fatal("refused instruction mutated worker charter")
	}
}

func TestCoordinationDeniedTrackerTransitionsWithTwoWorkers(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	// Close the fixture's default worker so this test controls every open worker explicitly.
	_, err := f.records.Close(ctx, f.coord, workerrecords.Op{ID: "close-default"}, f.workerID, "fixture setup")
	testutil.FailErr(t, "close default fixture worker", err)

	seedChildSession(t, f, "child-1")
	seedChildSession(t, f, "child-2")
	seedChildSession(t, f, "child-3")
	seedChildSession(t, f, "child-4")
	seedChildSession(t, f, "child-5")

	startWorker := func(op, name, child, jobID string, status api.WorkerStatus) string {
		w, err := f.records.CreateWorker(ctx, f.coord, workerrecords.Op{ID: op + ":w"}, workerrecords.WorkerSpec{
			Name: name, ChildSessionID: child, AgentType: "implementer", ScopeMode: "read",
		})
		testutil.FailErr(t, "create "+name, err)
		seedChildJob(t, f, jobID, child, status)
		_, err = f.records.StartRound(ctx, f.coord, workerrecords.Op{ID: op + ":r"}, w.WorkerID, workerrecords.RoundStart{
			JobID: jobID, ExecutionTarget: "local", Instruction: "work",
		})
		testutil.FailErr(t, "start "+name, err)
		return w.WorkerID
	}

	w1 := startWorker("w1", "worker-one", "child-1", "job-w1", api.WorkerStatusRunning)
	w2 := startWorker("w2", "worker-two", "child-2", "job-w2", api.WorkerStatusRunning)
	// Waiting (parked), pending (queued), and held jobs must NOT inflate RunningWorkers.
	w3 := startWorker("w3", "worker-waiting", "child-3", "job-w3", api.WorkerStatusWaiting)
	w4 := startWorker("w4", "worker-pending", "child-4", "job-w4", api.WorkerStatusPending)
	w5 := startWorker("w5", "worker-held", "child-5", "job-w5", api.WorkerStatusHeld)

	denied := true
	newTracker := func() *workerops.CoordinationDeniedTracker {
		return &workerops.CoordinationDeniedTracker{
			DB:     f.db,
			Reader: workerops.Reader{Records: f.records, Jobs: f.jobs, Decisions: f.dec},
			CheckRuleDenial: func(context.Context, string, string, string, string) (*workeradmission.CoordinationRuleDenial, error) {
				if !denied {
					return nil, nil
				}
				return &workeradmission.CoordinationRuleDenial{
					Category: "records",
					Pattern:  "coordination",
					UnitID:   "approvals/rules/deny-coordination",
					Scope:    "project",
				}, nil
			},
		}
	}
	tracker := newTracker()

	sess := &api.Session{ID: f.coord.SessionID, ProjectID: testdbseed.DefaultProjectID}

	// 1. Authoritative running count is 2 (excludes waiting, pending, held); open is 5.
	notice, key, ok, err := tracker.PrepareCoordinationDenied(ctx, sess)
	testutil.FailErr(t, "prepare 1", err)
	if !ok || notice.RunningWorkers != 2 || notice.OpenWorkers != 5 || notice.RuleName != "approvals/rules/deny-coordination" {
		t.Fatalf("prepare 1 = (%+v, %q, %t), want running=2 open=5", notice, key, ok)
	}

	// 2. Without CommitCoordinationDenied (failed turn), next prepare replays it.
	_, key2, ok2, err := tracker.PrepareCoordinationDenied(ctx, sess)
	testutil.FailErr(t, "prepare replay", err)
	if !ok2 || key2 != key {
		t.Fatalf("uncommitted prepare = (%q, %t), want replay of %q", key2, ok2, key)
	}

	// 3. After CommitCoordinationDenied (successful turn), notice is NOT repeated while open,
	//    even across a tracker restart.
	testutil.FailErr(t, "commit 1", tracker.CommitCoordinationDenied(ctx, sess.ID, key))
	restarted := newTracker()
	_, _, ok3, err := restarted.PrepareCoordinationDenied(ctx, sess)
	testutil.FailErr(t, "prepare after commit+restart", err)
	if ok3 {
		t.Fatal("notice repeated on subsequent turn after successful commit and restart")
	}

	// 4. Lift rule, clear delivered state, then observe denial while workers are open,
	//    finish and close ALL workers, and restart tracker before the coordinator's next turn ->
	//    persisted denial transition STILL delivers once and does not duplicate.
	denied = false
	_, _, okLift, err := restarted.PrepareCoordinationDenied(ctx, sess)
	testutil.FailErr(t, "prepare after lift", err)
	if okLift {
		t.Fatal("unexpected notice when rule lifted")
	}

	denied = true
	testutil.FailErr(t, "observe denial while open", restarted.ObserveDenial(ctx, sess.ProjectID, sess.ID))

	// All workers finish, settle their rounds, and close before the next coordinator turn.
	for _, id := range []string{"job-w1", "job-w2", "job-w3", "job-w4", "job-w5"} {
		f.jobs[id] = &api.WorkerTask{ID: id, Status: api.WorkerStatusComplete}
		_, err = db.New(f.db).SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
			SettledAt: db.NullString(now()),
			JobID:     id,
		})
		testutil.FailErr(t, "settle round "+id, err)
	}
	for i, wid := range []string{w1, w2, w3, w4, w5} {
		_, err = f.records.Close(ctx, f.coord, workerrecords.Op{ID: "close-" + string(rune('a'+i))}, wid, "done")
		testutil.FailErr(t, "close worker", err)
	}

	// Construct a fresh tracker instance to verify persisted transition survives restart.
	afterRestart := newTracker()
	noticeAfterClose, keyAfterClose, okAfterClose, err := afterRestart.PrepareCoordinationDenied(ctx, sess)
	testutil.FailErr(t, "prepare after all closed and restart", err)
	if !okAfterClose || noticeAfterClose.RunningWorkers != 0 || noticeAfterClose.OpenWorkers != 0 {
		t.Fatalf("prepare after close = (%+v, %t), want delivered once with 0 running/0 open", noticeAfterClose, okAfterClose)
	}
	testutil.FailErr(t, "commit after close", afterRestart.CommitCoordinationDenied(ctx, sess.ID, keyAfterClose))
	_, _, okRepeat, err := afterRestart.PrepareCoordinationDenied(ctx, sess)
	testutil.FailErr(t, "prepare after close commit", err)
	if okRepeat {
		t.Fatal("notice repeated after close commit")
	}

	// 5. Observed denial recorded directly while rule is later lifted still delivers once,
	//    and an in-memory tracker (DB == nil) tracks transitions cleanly.
	memTracker := &workerops.CoordinationDeniedTracker{
		Reader: workerops.Reader{Records: f.records, Jobs: f.jobs, Decisions: f.dec},
		CheckRuleDenial: func(context.Context, string, string, string, string) (*workeradmission.CoordinationRuleDenial, error) {
			return nil, nil
		},
	}
	memTracker.RecordObservedDenial(sess.ID, workeradmission.CoordinationRuleDenial{
		Category: "records",
		Pattern:  "coordination",
		UnitID:   "approvals/rules/deny-once",
		Scope:    "project",
	})
	memNotice, memKey, memOK, err := memTracker.PrepareCoordinationDenied(ctx, sess)
	testutil.FailErr(t, "prepare lifted observed denial", err)
	if !memOK || memNotice.RuleName != "approvals/rules/deny-once" {
		t.Fatalf("lifted observed denial = (%+v, %q, %t), want delivered once", memNotice, memKey, memOK)
	}
	testutil.FailErr(t, "commit lifted observed denial", memTracker.CommitCoordinationDenied(ctx, sess.ID, memKey))
	if _, _, again, err := memTracker.PrepareCoordinationDenied(ctx, sess); err != nil || again {
		t.Fatalf("repeat after lifted commit = (%t, %v), want (false, nil)", again, err)
	}
}
