package workerops_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/store"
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

	// 4. Empty caller profile and nil CoordinationGate both fail closed with typed unavailability.
	_, err = f.svc.Instruct(ctx, f.coord, workerrecords.Op{ID: "op-empty-caller"}, workerops.Instruction{
		Worker: "w-inherited", Instructions: "Missing caller profile", CallerProfile: "",
	}, enqueue)
	if !errors.Is(err, workeradmission.ErrCoordinationAuthorityUnavailable) {
		t.Fatalf("empty caller profile = %v, want ErrCoordinationAuthorityUnavailable", err)
	}
	savedGate := f.svc.CoordinationGate
	f.svc.CoordinationGate = nil
	_, err = f.svc.Instruct(ctx, f.coord, workerrecords.Op{ID: "op-nil-gate"}, workerops.Instruction{
		Worker: "w-inherited", Instructions: "Nil gate", CallerProfile: "coordinator",
	}, enqueue)
	if !errors.Is(err, workeradmission.ErrCoordinationAuthorityUnavailable) {
		t.Fatalf("nil gate instruct = %v, want ErrCoordinationAuthorityUnavailable", err)
	}
	f.svc.CoordinationGate = savedGate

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

	spoolDir := t.TempDir()
	denied := true
	newTracker := func() *workerops.CoordinationDeniedTracker {
		return &workerops.CoordinationDeniedTracker{
			DB:       f.db,
			SpoolDir: spoolDir,
			Reader:   workerops.Reader{Records: f.records, Jobs: f.jobs, Decisions: f.dec},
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
	notice, occ1, ok, err := tracker.PrepareCoordinationDenied(ctx, sess)
	testutil.FailErr(t, "prepare 1", err)
	if !ok || notice.RunningWorkers != 2 || notice.OpenWorkers != 5 || notice.RuleName != "approvals/rules/deny-coordination" {
		t.Fatalf("prepare 1 = (%+v, %q, %t), want running=2 open=5", notice, occ1, ok)
	}

	// 2. Without Bind+Commit (failed turn), next prepare replays the same occurrence.
	_, occ1Replay, ok2, err := tracker.PrepareCoordinationDenied(ctx, sess)
	testutil.FailErr(t, "prepare replay", err)
	if !ok2 || occ1Replay != occ1 {
		t.Fatalf("uncommitted prepare = (%q, %t), want replay of %q", occ1Replay, ok2, occ1)
	}

	// 3. Stale request ID, uncommitted response ID, and valid bound request paired with
	//    an UNRELATED committed assistant reply in the same session are all refused without consuming occ1.
	testutil.FailErr(t, "bind req-1", tracker.BindCoordinationDeniedRequest(ctx, sess.ID, occ1, "req-1"))
	seedCommittedAssistantMessage(t, f.db, sess.ID, "resp-unrelated", 1)
	testutil.FailErr(t, "record unrelated request provenance", tracker.RecordCoordinationDeniedResponse(ctx, sess.ID, "req-other", "resp-unrelated"))
	if err := tracker.CommitCoordinationDenied(ctx, sess.ID, occ1, "req-1", "resp-unrelated"); !errors.Is(err, workerops.ErrCoordinationResponseNotCommitted) {
		t.Fatalf("valid binding + unrelated committed response = %v, want ErrCoordinationResponseNotCommitted", err)
	}
	seedCommittedAssistantMessage(t, f.db, sess.ID, "resp-1", 2)
	testutil.FailErr(t, "record req-1 provenance", tracker.RecordCoordinationDeniedResponse(ctx, sess.ID, "req-1", "resp-1"))
	if err := tracker.CommitCoordinationDenied(ctx, sess.ID, occ1, "req-stale", "resp-1"); !errors.Is(err, workerops.ErrCoordinationRequestMismatch) {
		t.Fatalf("stale request commit = %v, want ErrCoordinationRequestMismatch", err)
	}
	if err := tracker.CommitCoordinationDenied(ctx, sess.ID, occ1, "req-1", "resp-unrelated"); !errors.Is(err, workerops.ErrCoordinationResponseMismatch) {
		t.Fatalf("mismatched response commit = %v, want ErrCoordinationResponseMismatch", err)
	}

	// 4. Matching bound request + committed provenance consumes occ1 (and is idempotent).
	testutil.FailErr(t, "commit 1", tracker.CommitCoordinationDenied(ctx, sess.ID, occ1, "req-1", "resp-1"))
	testutil.FailErr(t, "commit 1 idempotent", tracker.CommitCoordinationDenied(ctx, sess.ID, occ1, "req-1", "resp-1"))
	restarted := newTracker()
	_, _, ok3, err := restarted.PrepareCoordinationDenied(ctx, sess)
	testutil.FailErr(t, "prepare after commit+restart", err)
	if ok3 {
		t.Fatal("notice repeated on subsequent turn after successful commit and restart")
	}

	// 5. Lift rule (intervening allow), clear active episode, then re-deny under the SAME rule
	//    while workers are open, finish/settle/close ALL workers, and restart tracker ->
	//    persisted denial transition mints a NEW durable occurrence ID, delivers once, and does not duplicate.
	denied = false
	_, _, okLift, err := restarted.PrepareCoordinationDenied(ctx, sess)
	testutil.FailErr(t, "prepare after lift", err)
	if okLift {
		t.Fatal("unexpected notice when rule lifted")
	}

	denied = true
	testutil.FailErr(t, "observe second denial under same rule", restarted.ObserveDenial(ctx, sess.ProjectID, sess.ID))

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
	noticeAfterClose, occ2, okAfterClose, err := afterRestart.PrepareCoordinationDenied(ctx, sess)
	testutil.FailErr(t, "prepare after all closed and restart", err)
	if !okAfterClose || noticeAfterClose.RunningWorkers != 0 || noticeAfterClose.OpenWorkers != 0 {
		t.Fatalf("prepare after close = (%+v, %t), want delivered once with 0 running/0 open", noticeAfterClose, okAfterClose)
	}
	if occ2 == occ1 {
		t.Fatalf("second denial under same rule reused occurrence ID %q, want distinct durable occurrence ID", occ2)
	}
	testutil.FailErr(t, "bind req-2", afterRestart.BindCoordinationDeniedRequest(ctx, sess.ID, occ2, "req-2"))
	seedCommittedAssistantMessage(t, f.db, sess.ID, "resp-2", 3)
	testutil.FailErr(t, "record req-2 provenance", afterRestart.RecordCoordinationDeniedResponse(ctx, sess.ID, "req-2", "resp-2"))
	testutil.FailErr(t, "commit after close", afterRestart.CommitCoordinationDenied(ctx, sess.ID, occ2, "req-2", "resp-2"))
	_, _, okRepeat, err := afterRestart.PrepareCoordinationDenied(ctx, sess)
	testutil.FailErr(t, "prepare after close commit", err)
	if okRepeat {
		t.Fatal("notice repeated after close commit")
	}

	// 6. Session cleanup removes persisted store_meta row and in-memory state.
	testutil.FailErr(t, "forget session", afterRestart.ForgetSession(ctx, sess.ID))
	var remaining int
	testutil.FailErr(t, "check store_meta after forget", f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM store_meta WHERE key = ?`, "coordination_denied_notice:"+sess.ID).Scan(&remaining))
	if remaining != 0 {
		t.Fatalf("store_meta rows after ForgetSession = %d, want 0", remaining)
	}
}

func TestCoordinationDeniedInMemoryProvenanceImmutability(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	sess := &api.Session{ID: f.coord.SessionID, ProjectID: testdbseed.DefaultProjectID}

	memTracker := &workerops.CoordinationDeniedTracker{
		Reader: workerops.Reader{Records: f.records, Jobs: f.jobs, Decisions: f.dec},
		CheckRuleDenial: func(context.Context, string, string, string, string) (*workeradmission.CoordinationRuleDenial, error) {
			return nil, nil
		},
	}
	memTracker.RecordObservedDenial(sess.ID, workeradmission.CoordinationRuleDenial{
		Category: "records", Pattern: "coordination", UnitID: "approvals/rules/deny-once", Scope: "project",
	})
	memNotice, memOcc, memOK, err := memTracker.PrepareCoordinationDenied(ctx, sess)
	testutil.FailErr(t, "prepare lifted observed denial", err)
	if !memOK || memNotice.RuleName != "approvals/rules/deny-once" {
		t.Fatalf("lifted observed denial = (%+v, %q, %t), want delivered once", memNotice, memOcc, memOK)
	}
	testutil.FailErr(t, "bind mem", memTracker.BindCoordinationDeniedRequest(ctx, sess.ID, memOcc, "req-mem"))
	testutil.FailErr(t, "record mem provenance", memTracker.RecordCoordinationDeniedResponse(ctx, sess.ID, "req-mem", "resp-mem"))
	testutil.FailErr(t, "replay mem provenance", memTracker.RecordCoordinationDeniedResponse(ctx, sess.ID, "req-mem", "resp-mem"))
	if err := memTracker.RecordCoordinationDeniedResponse(ctx, sess.ID, "req-mem", "resp-other"); !errors.Is(err, store.ErrResponseProvenanceConflict) {
		t.Fatalf("in-memory conflicting req->resp = %v, want ErrResponseProvenanceConflict", err)
	}
	if err := memTracker.RecordCoordinationDeniedResponse(ctx, sess.ID, "req-other", "resp-mem"); !errors.Is(err, store.ErrResponseProvenanceConflict) {
		t.Fatalf("in-memory conflicting resp->req = %v, want ErrResponseProvenanceConflict", err)
	}
	testutil.FailErr(t, "commit lifted observed denial", memTracker.CommitCoordinationDenied(ctx, sess.ID, memOcc, "req-mem", "resp-mem"))
	if _, _, again, err := memTracker.PrepareCoordinationDenied(ctx, sess); err != nil || again {
		t.Fatalf("repeat after lifted commit = (%t, %v), want (false, nil)", again, err)
	}
}

func seedCommittedAssistantMessage(t *testing.T, sqlDB *db.Store, sessionID, msgID string, ord int64) {
	t.Helper()
	entryID := "entry-" + msgID
	testdbseed.InsertSessionEntry(t, sqlDB, entryID, sessionID, ord)
	_, err := sqlDB.ExecContext(t.Context(), `
		INSERT INTO messages (id, entry_id, session_id, role, content, origin, authority, trust_tier, ts)
		VALUES (?, ?, ?, 'assistant', 'ok', 'model', 'none', 'trusted', ?)`,
		msgID, entryID, sessionID, now())
	testutil.FailErr(t, "insert committed assistant message "+msgID, err)
}

func TestCoordinationDeniedFailedObservationRetryAndFailedAckReconciliation(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	sess := &api.Session{ID: f.coord.SessionID, ProjectID: testdbseed.DefaultProjectID}
	spoolDir := t.TempDir()

	seedChildSession(t, f, "child-r")
	w, err := f.records.CreateWorker(ctx, f.coord, workerrecords.Op{ID: "wr:w"}, workerrecords.WorkerSpec{
		Name: "w-retry", ChildSessionID: "child-r", AgentType: "implementer", ScopeMode: "read",
	})
	testutil.FailErr(t, "create w-retry", err)
	seedChildJob(t, f, "job-r", "child-r", api.WorkerStatusRunning)
	_, err = f.records.StartRound(ctx, f.coord, workerrecords.Op{ID: "wr:r"}, w.WorkerID, workerrecords.RoundStart{
		JobID: "job-r", ExecutionTarget: "local", Instruction: "work",
	})
	testutil.FailErr(t, "start w-retry", err)

	denied := true
	newTracker := func() *workerops.CoordinationDeniedTracker {
		return &workerops.CoordinationDeniedTracker{
			DB:       f.db,
			SpoolDir: spoolDir,
			Reader:   workerops.Reader{Records: f.records, Jobs: f.jobs, Decisions: f.dec},
			CheckRuleDenial: func(context.Context, string, string, string, string) (*workeradmission.CoordinationRuleDenial, error) {
				if !denied {
					return nil, nil
				}
				return &workeradmission.CoordinationRuleDenial{
					Category: "records",
					Pattern:  "coordination",
					UnitID:   "approvals/rules/deny-coord",
					Scope:    "project",
				}, nil
			},
		}
	}
	blockWrites := func() {
		_, err := f.db.ExecContext(ctx, `CREATE TRIGGER fail_store_meta_ins BEFORE INSERT ON store_meta BEGIN SELECT RAISE(ABORT, 'simulated disk busy'); END;`)
		testutil.FailErr(t, "install insert failure trigger", err)
		_, err = f.db.ExecContext(ctx, `CREATE TRIGGER fail_store_meta_upd BEFORE UPDATE ON store_meta BEGIN SELECT RAISE(ABORT, 'simulated disk busy'); END;`)
		testutil.FailErr(t, "install update failure trigger", err)
	}
	unblockWrites := func() {
		_, err := f.db.ExecContext(ctx, `DROP TRIGGER IF EXISTS fail_store_meta_ins`)
		testutil.FailErr(t, "drop insert trigger", err)
		_, err = f.db.ExecContext(ctx, `DROP TRIGGER IF EXISTS fail_store_meta_upd`)
		testutil.FailErr(t, "drop update trigger", err)
	}

	// 1. Observation persistence fails while worker is open; transition is durably spooled.
	tracker := newTracker()
	blockWrites()
	obsErr := tracker.ObserveDenial(ctx, sess.ProjectID, sess.ID)
	if obsErr == nil {
		t.Fatal("ObserveDenial unexpectedly succeeded while store_meta writes were blocked")
	}

	// Worker finishes/closes AND rule disappears BEFORE persistence recovers, AND process restarts!
	f.jobs["job-r"] = &api.WorkerTask{ID: "job-r", Status: api.WorkerStatusComplete}
	_, err = db.New(f.db).SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{SettledAt: db.NullString(now()), JobID: "job-r"})
	testutil.FailErr(t, "settle job-r", err)
	_, err = f.records.Close(ctx, f.coord, workerrecords.Op{ID: "close-r"}, w.WorkerID, "done")
	testutil.FailErr(t, "close w-retry", err)
	denied = false

	// 2. Fresh tracker after restart recovers the spooled observation via FlushPending
	//    independently of presentation, and delivers it once.
	unblockWrites()
	afterObsRestart := newTracker()
	testutil.FailErr(t, "FlushPending after restart", afterObsRestart.FlushPending(ctx))

	notice, occID, ok, err := afterObsRestart.PrepareCoordinationDenied(ctx, sess)
	testutil.FailErr(t, "prepare after restarted spool recovery", err)
	if !ok || occID == "" || notice.RuleName != "approvals/rules/deny-coord" {
		t.Fatalf("prepare after restarted spool recovery = (%+v, %q, %t), want delivered once", notice, occID, ok)
	}

	// 3. Unrelated committed response without request binding does NOT consume occID.
	seedCommittedAssistantMessage(t, f.db, sess.ID, "resp-unrelated", 1)
	if _, occStill, okStill, err := afterObsRestart.PrepareCoordinationDenied(ctx, sess); err != nil || !okStill || occStill != occID {
		t.Fatalf("unrelated response consumed pending: (%q, %t, %v), want %q", occStill, okStill, err, occID)
	}

	// 4. Bind request, commit matching response with durable provenance, then simulate:
	//    (a) response lookup failure + unwritable spool during CommitCoordinationDenied (both errors surfaced),
	//    (b) restart immediately after commit -> durable provenance STILL reconciles without duplicate!
	testutil.FailErr(t, "bind req-match", afterObsRestart.BindCoordinationDeniedRequest(ctx, sess.ID, occID, "req-match"))
	seedCommittedAssistantMessage(t, f.db, sess.ID, "resp-match", 2)
	testutil.FailErr(t, "record req-match provenance", afterObsRestart.RecordCoordinationDeniedResponse(ctx, sess.ID, "req-match", "resp-match"))

	readOnlySpool := filepath.Join(t.TempDir(), "ro-spool")
	testutil.FailErr(t, "create read-only spool dir", os.MkdirAll(readOnlySpool, 0o500))
	t.Cleanup(func() { _ = os.Chmod(readOnlySpool, 0o700) })
	failingTracker := newTracker()
	failingTracker.SpoolDir = readOnlySpool
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	lookupAndSpoolErr := failingTracker.CommitCoordinationDenied(canceledCtx, sess.ID, occID, "req-match", "resp-match")
	if lookupAndSpoolErr == nil || !errors.Is(lookupAndSpoolErr, context.Canceled) || !errors.Is(lookupAndSpoolErr, os.ErrPermission) {
		t.Fatalf("lookup+spool failure = %v, want both context.Canceled and permission error surfaced", lookupAndSpoolErr)
	}

	afterAckRestart := newTracker()
	testutil.FailErr(t, "FlushPending reconciles committed provenance", afterAckRestart.FlushPending(ctx))
	if _, _, dup, err := afterAckRestart.PrepareCoordinationDenied(ctx, sess); err != nil || dup {
		t.Fatalf("prepare after lookup failure + restart = (%t, %v), want (false, nil)", dup, err)
	}
	snap, err := afterAckRestart.Snapshot(ctx, sess.ID)
	testutil.FailErr(t, "snapshot after ack recovery", err)
	if len(snap.Pending) != 0 || len(snap.Delivered) != 1 || snap.Delivered[0].OccurrenceID != occID || snap.Delivered[0].RequestID != "req-match" || snap.Delivered[0].ResponseID != "resp-match" {
		t.Fatalf("unexpected delivery snapshot after restart: %+v", snap)
	}
}

func TestCoordinationDeniedRestartImmediatelyAfterCommitAndFIFOOnFailedReplay(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	sess := &api.Session{ID: f.coord.SessionID, ProjectID: testdbseed.DefaultProjectID}
	spoolDir := t.TempDir()

	seedChildSession(t, f, "child-fifo")
	w, err := f.records.CreateWorker(ctx, f.coord, workerrecords.Op{ID: "wf:w"}, workerrecords.WorkerSpec{
		Name: "w-fifo", ChildSessionID: "child-fifo", AgentType: "implementer", ScopeMode: "read",
	})
	testutil.FailErr(t, "create w-fifo", err)
	seedChildJob(t, f, "job-fifo", "child-fifo", api.WorkerStatusRunning)
	_, err = f.records.StartRound(ctx, f.coord, workerrecords.Op{ID: "wf:r"}, w.WorkerID, workerrecords.RoundStart{
		JobID: "job-fifo", ExecutionTarget: "local", Instruction: "work",
	})
	testutil.FailErr(t, "start w-fifo", err)

	denied := true
	ruleName := "approvals/rules/deny-first"
	newTracker := func() *workerops.CoordinationDeniedTracker {
		return &workerops.CoordinationDeniedTracker{
			DB:       f.db,
			SpoolDir: spoolDir,
			Reader:   workerops.Reader{Records: f.records, Jobs: f.jobs, Decisions: f.dec},
			CheckRuleDenial: func(context.Context, string, string, string, string) (*workeradmission.CoordinationRuleDenial, error) {
				if !denied {
					return nil, nil
				}
				return &workeradmission.CoordinationRuleDenial{
					Category: "records", Pattern: "coordination",
					UnitID: ruleName, Scope: "project",
				}, nil
			},
		}
	}
	blockWrites := func() {
		_, err := f.db.ExecContext(ctx, `CREATE TRIGGER fail_meta_fifo_ins BEFORE INSERT ON store_meta BEGIN SELECT RAISE(ABORT, 'disk busy'); END;`)
		testutil.FailErr(t, "install insert trigger", err)
		_, err = f.db.ExecContext(ctx, `CREATE TRIGGER fail_meta_fifo_upd BEFORE UPDATE ON store_meta BEGIN SELECT RAISE(ABORT, 'disk busy'); END;`)
		testutil.FailErr(t, "install update trigger", err)
	}
	unblockWrites := func() {
		_, err := f.db.ExecContext(ctx, `DROP TRIGGER IF EXISTS fail_meta_fifo_ins`)
		testutil.FailErr(t, "drop insert trigger", err)
		_, err = f.db.ExecContext(ctx, `DROP TRIGGER IF EXISTS fail_meta_fifo_upd`)
		testutil.FailErr(t, "drop update trigger", err)
	}

	// 1. Failed replay followed by newer transitions preserves strict FIFO order and surfaces errors.
	tr := newTracker()
	blockWrites()
	if err := tr.ObserveDenial(ctx, sess.ProjectID, sess.ID); err == nil {
		t.Fatal("first ObserveDenial succeeded while writes blocked")
	}
	denied = false
	if err := tr.ObserveDenial(ctx, sess.ProjectID, sess.ID); err == nil {
		t.Fatal("allow ObserveDenial during failed replay must surface persistence error")
	}
	denied = true
	ruleName = "approvals/rules/deny-second"
	if err := tr.ObserveDenial(ctx, sess.ProjectID, sess.ID); err == nil {
		t.Fatal("second ObserveDenial during failed replay must surface persistence error")
	}
	unblockWrites()

	restarted := newTracker()
	testutil.FailErr(t, "FlushPending after failed replay", restarted.FlushPending(ctx))
	snapFIFO, err := restarted.Snapshot(ctx, sess.ID)
	testutil.FailErr(t, "snapshot FIFO", err)
	if len(snapFIFO.Pending) != 2 ||
		snapFIFO.Pending[0].RuleName != "approvals/rules/deny-first" ||
		snapFIFO.Pending[1].RuleName != "approvals/rules/deny-second" {
		t.Fatalf("FIFO violated after failed replay: %+v", snapFIFO.Pending)
	}
	occ1, occ2 := snapFIFO.Pending[0].ID, snapFIFO.Pending[1].ID

	// 2. Restart immediately after durable response commit BEFORE any CommitCoordinationDenied callback.
	testutil.FailErr(t, "bind req-immediate", restarted.BindCoordinationDeniedRequest(ctx, sess.ID, occ1, "req-immediate"))
	seedCommittedAssistantMessage(t, f.db, sess.ID, "resp-immediate", 1)
	testutil.FailErr(t, "record provenance at commit", restarted.RecordCoordinationDeniedResponse(ctx, sess.ID, "req-immediate", "resp-immediate"))

	// Crash/restart before CommitCoordinationDenied is ever called: fresh tracker reconciles occ1
	// and serves occ2 next without repeating occ1.
	afterCrash := newTracker()
	noticeNext, nextOcc, okNext, err := afterCrash.PrepareCoordinationDenied(ctx, sess)
	testutil.FailErr(t, "prepare after crash right after commit", err)
	if !okNext || nextOcc != occ2 || noticeNext.RuleName != "approvals/rules/deny-second" {
		t.Fatalf("after crash = (%+v, %q, %t), want occ2=%q (occ1 must be reconciled)", noticeNext, nextOcc, okNext, occ2)
	}
	snapAfterCrash, err := afterCrash.Snapshot(ctx, sess.ID)
	testutil.FailErr(t, "snapshot after crash", err)
	if len(snapAfterCrash.Delivered) != 1 || snapAfterCrash.Delivered[0].OccurrenceID != occ1 ||
		snapAfterCrash.Delivered[0].RequestID != "req-immediate" || snapAfterCrash.Delivered[0].ResponseID != "resp-immediate" {
		t.Fatalf("delivered after crash = %+v, want (occ1, req-immediate, resp-immediate)", snapAfterCrash.Delivered)
	}
}
