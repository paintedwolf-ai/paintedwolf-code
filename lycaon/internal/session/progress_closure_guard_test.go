package session

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func newClosureGuardManager(t *testing.T, store progress.Store) (*Host, *sessionstore.Repositories) {
	t.Helper()
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hint registry", err)
	rejectFmt := guidance.NewStaticRejectFormatter(hints)
	mgr, repos := newTestManager(t)
	mgr.SetRejectFormatter(rejectFmt)
	mgr.SetProgressStore(store)
	mgr.SetOARPipeline(testCoordinatorPreInvokePipeline(t), oar.NewRenderer(rejectFmt, nil))
	return mgr, repos
}

func seedSettledWorkerResult(t *testing.T, repos *sessionstore.Repositories, rootID, workerName, jobID, handle string) {
	t.Helper()
	ctx := t.Context()
	db := repos.DB()
	var exists int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id = ?`, rootID).Scan(&exists)
	if exists == 0 {
		testdbseed.InsertSession(t, db, rootID, testdbseed.DefaultProjectID)
	}
	childID := "child-" + rootID + "-" + jobID
	_, err := db.ExecContext(ctx, `INSERT INTO sessions (
		id, project_id, owner_person_id, posture, status, parent_session_id, created_at, activity_at, updated_at, root_session_id
	) VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', ?, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', ?)`,
		childID, testdbseed.DefaultProjectID, rootID, rootID)
	testutil.FailErr(t, "insert child session", err)
	records := workerrecords.New(db)
	actor := workerrecords.Actor{SessionID: rootID, Role: workerrecords.RoleCoordinator, PrincipalID: rootID}
	w, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create-" + jobID}, workerrecords.WorkerSpec{
		Name: workerName, AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: childID,
	})
	testutil.FailErr(t, "create worker", err)
	_, err = db.ExecContext(ctx, `
INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
VALUES (?, ?, ?, ?, 'implementer', 'complete', 'do work', 'do work', '2026-01-01T00:00:00Z');`,
		jobID, testdbseed.DefaultProjectID, rootID, childID)
	testutil.FailErr(t, "insert worker job", err)
	attemptID := uuid.NewString()
	_, err = db.ExecContext(ctx, `INSERT INTO worker_attempts (id, worker_job_id, attempt, claim_token, status, started_at) VALUES (?, ?, 1, ?, 'succeeded', '2026-01-01T00:00:00Z')`,
		attemptID, jobID, uuid.NewString())
	testutil.FailErr(t, "insert worker attempt", err)
	_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "admit-" + jobID}, w.WorkerID, workerrecords.RoundSpec{
		JobID: jobID, ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round", err)
	_, err = db.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, worker_attempt_id, status, result_json, created_at) VALUES (?, ?, ?, 'complete', '{"status":"complete","summary":"finished"}', '2026-01-01T00:00:01Z')`, handle, jobID, attemptID)
	testutil.FailErr(t, "insert worker result", err)
	_, err = db.ExecContext(ctx, `UPDATE worker_rounds SET settled_at = '2026-01-01T00:00:01Z' WHERE job_id = ?`, jobID)
	testutil.FailErr(t, "settle worker round", err)
}

func seedPresentedWorkerResult(t *testing.T, repos *sessionstore.Repositories, rootID, workerName, jobID, handle string) {
	t.Helper()
	seedSettledWorkerResult(t, repos, rootID, workerName, jobID, handle)
	_, err := repos.DB().ExecContext(t.Context(), `INSERT INTO worker_result_presentations (result_id, notice_id) VALUES (?, ?)`, handle, "notice-"+jobID)
	testutil.FailErr(t, "present worker result", err)
}

func testCoordinatorPreInvokePipeline(t *testing.T) *oar.GuardPipeline {
	t.Helper()
	catalogPath := filepath.Join("..", "..", "config", "packs", "painted-wolf", "platform", "host", "anchors", "catalog.yaml")
	testutil.FailErr(t, "install catalog", anchorcatalog.InstallFile(catalogPath))
	schemaDir := filepath.Join("..", "..", "..", "schemas")
	loader, err := oar.NewLoader(schemaDir)
	testutil.FailErr(t, "oar.NewLoader", err)
	rs, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "oar.LoadStock", err)
	pipeline := oar.NewGuardPipeline(rs, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorCoordinatorPreInvoke)
	return pipeline
}

func closureGuardPreInvoke(t *testing.T, mgr *Host, sess *api.Session, rootID, tool string) (bool, error) {
	t.Helper()
	snap, err := mgr.RewindRuntime.Progress.Snapshot(t.Context(), rootID)
	testutil.FailErr(t, "snapshot", err)
	rec, err := mgr.Coordinator.ProgressClosure.PresentedReconciliation(t.Context(), rootID)
	testutil.FailErr(t, "reconciliation", err)
	if snap.OpenStepCount() == 0 {
		rec = nil
	}
	reject, blocked, err := mgr.ToolPolicy.Block(t.Context(), oar.AnchorCoordinatorPreInvoke, sess, tool, nil, func(gc *oar.GuardContext) error {
		guard.ObserveProgressReconciliationBeforeDispatch(sess, snap.OpenStepCount(), tool, rec, gc)
		return nil
	})
	if err != nil {
		return false, err
	}
	if blocked {
		if reject != nil {
			return false, reject
		}
		return true, nil
	}
	return false, nil
}

func TestProgressClosureRejectWhenOwedAndNothingClosed(t *testing.T) {
	store := progresstest.New(t, "root-1")
	progresstest.SeedRows(t, store, "root-1",
		progress.RowSpec{Label: "step a", State: "done"},
		progress.RowSpec{Label: "step b"},
		progress.RowSpec{Label: "step c"},
	)
	mgr, repos := newClosureGuardManager(t, store)
	sess := &api.Session{ID: "root-1"}

	seedPresentedWorkerResult(t, repos, "root-1", "first", "job-1", "first#1")
	skip, err := closureGuardPreInvoke(t, mgr, sess, "root-1", "task")
	if err == nil || skip {
		t.Fatalf("skip=%v err=%v", skip, err)
	}
	refusal, ok := guidance.RefusalFromError(err)
	if !ok {
		t.Fatalf("err = %T want a refusal", err)
	}
	if refusal.Code() != policycode.ProgressReconciliationRequired {
		t.Fatalf("refusal code = %q", refusal.Code())
	}
	if !strings.Contains(refusal.Body, "PROGRESS_RECONCILIATION_REQUIRED") {
		t.Fatalf("body = %q", refusal.Body)
	}
	if strings.Contains(refusal.Body, "job-1") {
		t.Fatalf("body = %q names the job", refusal.Body)
	}
}

func TestProgressClosureAccumulatesCompletedWork(t *testing.T) {
	store := progresstest.New(t, "root-1")
	progresstest.SeedRows(t, store, "root-1",
		progress.RowSpec{Label: "step a"},
		progress.RowSpec{Label: "step b"},
	)
	mgr, repos := newClosureGuardManager(t, store)
	seedPresentedWorkerResult(t, repos, "root-1", "first", "job-1", "first#1")
	seedPresentedWorkerResult(t, repos, "root-1", "second", "job-2", "second#1")
	rec, err := mgr.Coordinator.ProgressClosure.Reconciliation(t.Context(), "root-1")
	testutil.FailErr(t, "reconciliation", err)
	if rec == nil || len(rec.Jobs) != 2 || rec.Jobs[0] != "job-1" || rec.Jobs[1] != "job-2" || len(rec.Settled) != 2 {
		t.Fatalf("reconciliation = %+v want job-1 then job-2", rec)
	}
}

func TestProgressClosureRejectBlocksWriteWhenOwed(t *testing.T) {
	store := progresstest.New(t, "root-1")
	progresstest.SeedRows(t, store, "root-1", progress.RowSpec{Label: "step a"})
	mgr, repos := newClosureGuardManager(t, store)
	sess := &api.Session{ID: "root-1"}
	seedPresentedWorkerResult(t, repos, "root-1", "first", "job-1", "first#1")
	skip, err := closureGuardPreInvoke(t, mgr, sess, "root-1", "write")
	if err == nil || skip {
		t.Fatalf("write should reject when owed; skip=%v err=%v", skip, err)
	}
}

func TestProgressClosureRejectAllowsReadWhenOwed(t *testing.T) {
	store := progresstest.New(t, "root-1")
	progresstest.SeedRows(t, store, "root-1", progress.RowSpec{Label: "step a"})
	mgr, repos := newClosureGuardManager(t, store)
	sess := &api.Session{ID: "root-1"}
	seedPresentedWorkerResult(t, repos, "root-1", "first", "job-1", "first#1")
	block, err := closureGuardPreInvoke(t, mgr, sess, "root-1", "read")
	if err != nil || block {
		t.Fatalf("read must allow; block=%v err=%v", block, err)
	}
}

func TestProgressClosureAllowsDispatchAfterAccount(t *testing.T) {
	store := progresstest.New(t, "root-1")
	progresstest.SeedRows(t, store, "root-1",
		progress.RowSpec{Label: "step a", State: "done"},
		progress.RowSpec{Label: "step b"},
	)
	mgr, repos := newClosureGuardManager(t, store)
	sess := &api.Session{ID: "root-1"}
	seedPresentedWorkerResult(t, repos, "root-1", "first", "job-1", "first#1")
	actor := workerrecords.Actor{SessionID: "root-1", Role: workerrecords.RoleCoordinator, PrincipalID: "root-1"}
	_, err := mgr.WorkerRecords.AccountResult(t.Context(), actor, workerrecords.Op{ID: "ack-1"}, "first#1")
	testutil.FailErr(t, "account result", err)

	block, err := closureGuardPreInvoke(t, mgr, sess, "root-1", "task")
	if err != nil || block {
		t.Fatalf("after accounting must allow; block=%v err=%v", block, err)
	}
	if rec, err := mgr.Coordinator.ProgressClosure.Reconciliation(t.Context(), "root-1"); err != nil || rec != nil {
		t.Fatalf("reconciliation should clear after accounting: %+v err=%v", rec, err)
	}
}

func TestProgressClosureRejectSilentWhenNothingOwed(t *testing.T) {
	store := progresstest.New(t, "root-1")
	progresstest.SeedRows(t, store, "root-1", progress.RowSpec{Label: "step a"})
	mgr, _ := newClosureGuardManager(t, store)
	sess := &api.Session{ID: "root-1"}
	block, err := closureGuardPreInvoke(t, mgr, sess, "root-1", "task")
	if err != nil || block {
		t.Fatalf("no owed results must allow; block=%v err=%v", block, err)
	}
}

func TestProgressClosureAllowsWhenNoOpenSteps(t *testing.T) {
	store := progresstest.New(t, "root-1")
	seeded := progresstest.SeedRows(t, store, "root-1",
		progress.RowSpec{Label: "done"},
		progress.RowSpec{Label: "note", State: "optional"},
	)
	progresstest.UpdateRows(t, store, "root-1",
		progress.UpdateRowSpec{ID: seeded.Rows[0].ID, State: progresstest.State("done")},
	)

	mgr, repos := newClosureGuardManager(t, store)
	sess := &api.Session{ID: "root-1"}
	seedPresentedWorkerResult(t, repos, "root-1", "first", "job-1", "first#1")
	block, err := closureGuardPreInvoke(t, mgr, sess, "root-1", "task")
	if err != nil || block {
		t.Fatalf("zero open steps must allow; block=%v err=%v", block, err)
	}
}

func TestProgressClosureRejectSkipsWorkerChild(t *testing.T) {
	store := progresstest.New(t, "root-1")
	progresstest.SeedRows(t, store, "root-1", progress.RowSpec{Label: "step a"})
	mgr, repos := newClosureGuardManager(t, store)
	sess := &api.Session{ID: "child-1", ParentSessionID: "root-1"}
	seedPresentedWorkerResult(t, repos, "root-1", "first", "job-1", "first#1")
	block, err := closureGuardPreInvoke(t, mgr, sess, "root-1", "task")
	if err != nil || block {
		t.Fatalf("worker child must allow; block=%v err=%v", block, err)
	}
}

func TestProgressClosureRowEditsDoNotClearWithoutHandleAck(t *testing.T) {
	store := progresstest.New(t, "root-1")
	seeded := progresstest.SeedRows(t, store, "root-1",
		progress.RowSpec{Label: "step a"},
		progress.RowSpec{Label: "step b"},
	)
	mgr, repos := newClosureGuardManager(t, store)
	seedPresentedWorkerResult(t, repos, "root-1", "first", "job-1", "first#1")

	progresstest.UpdateRows(t, store, "root-1",
		progress.UpdateRowSpec{ID: seeded.Rows[0].ID, State: progresstest.State("done")},
		progress.UpdateRowSpec{ID: seeded.Rows[1].ID, Label: progresstest.Label("step b — waiting on rerun")},
	)
	rec, err := mgr.Coordinator.ProgressClosure.Reconciliation(t.Context(), "root-1")
	testutil.FailErr(t, "reconciliation", err)
	if rec == nil || len(rec.Jobs) != 1 {
		t.Fatalf("row edits consumed a worker finish without acknowledge_results: %+v", rec)
	}
}

// TestFinishNoticeMatchesFollowingRefusal exercises the real notice -> reply ->
// tool-start path through guidancedelivery.DeliverPending: before the reply
// settles, the finish notice must warn when an open step will cause the next
// gated start to refuse with PROGRESS_RECONCILIATION_REQUIRED, and must neither
// warn nor refuse when no plan step is open.
func TestFinishNoticeMatchesFollowingRefusal(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader coordinator", err)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})

	for _, tc := range []struct {
		name     string
		openStep bool
	}{
		{name: "open_step_warns_and_refuses", openStep: true},
		{name: "no_open_step_neither_warns_nor_refuses", openStep: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			rootID := "root-" + tc.name
			store := progresstest.New(t, rootID)
			seeded := progresstest.SeedRows(t, store, rootID, progress.RowSpec{Label: "deliver feature"})
			if !tc.openStep {
				progresstest.UpdateRows(t, store, rootID, progress.UpdateRowSpec{
					ID:    seeded.Rows[0].ID,
					State: progresstest.State("done"),
				})
			}

			mgr, repos := newClosureGuardManager(t, store)
			mgr.SetPromptEngine(engine)
			mgr.Coordinator.Guidance.SetRequestReader(func(context.Context, *api.Session, []api.Message) (prompts.Reader, error) {
				return reader, nil
			})
			testutil.FailErr(t, "install anchor registry", mgr.Coordinator.Guidance.InstallAnchorRegistry())

			const jobID, handle = "job-finish-1", "fixer#1"
			seedSettledWorkerResult(t, repos, rootID, "fixer", jobID, handle)
			sess, err := repos.Sessions.Get(ctx, rootID)
			testutil.FailErr(t, "load session", err)

			mgr.Workers.Results.SetResultNotices(func(_ context.Context, id string) (map[string]any, int, error) {
				if id != jobID {
					return nil, 0, nil
				}
				return map[string]any{
					"worker":        "fixer",
					"result_handle": handle,
					"acknowledged":  false,
					"disposition":   "none",
				}, 1, nil
			})

			mgr.Coordinator.Guidance.Emit(ctx, rootID, anchor.WorkerTaskFinished, anchor.Envelope{
				Subject:       jobID,
				WorkerAttempt: 1,
			})
			testutil.FailErr(t, "DeliverPending", mgr.Coordinator.Guidance.DeliverPending(ctx, rootID))

			msgs, err := repos.Transcript.GetMessages(ctx, rootID)
			testutil.FailErr(t, "read transcript", err)
			var noticeText string
			for _, m := range msgs {
				if m.Kind == api.MessageKindHostKick {
					noticeText = m.Content
					for _, p := range m.ContentParts {
						noticeText += "\n" + p.Content
					}
				}
			}
			if noticeText == "" {
				t.Fatalf("DeliverPending produced no host kick notice in %+v", msgs)
			}
			notices := workercompletion.CurrentWorkerNotices(msgs)
			if len(notices) != 1 {
				t.Fatalf("CurrentWorkerNotices = %v, want 1 notice", notices)
			}

			turnExec, err := repos.Turns.BeginTurn(ctx, sessionstore.TurnStart{
				SessionID: rootID, ProjectID: testdbseed.DefaultProjectID, Origin: sessionstore.TurnOriginUser, InputJSON: "{}",
			})
			testutil.FailErr(t, "begin turn", err)
			_, err = repos.Turns.SettleModelOutput(ctx, sessionstore.ModelOutput{
				ID: uuid.NewString(), TurnAttemptID: turnExec.Attempt.ID, SessionID: rootID,
				Iteration: 1, MessageID: uuid.NewString(), Content: "reply", WorkerNotices: notices,
			})
			testutil.FailErr(t, "settle model output", err)

			_, _, beforeErr := mgr.Coordinator.Guards.BeforeTool(ctx, sess, msgs, "write", map[string]any{
				"path":    "notes.txt",
				"content": "updated",
			})
			if tc.openStep {
				refusal, isRefusal := guidance.RefusalFromError(beforeErr)
				if !isRefusal || refusal.Code() != policycode.ProgressReconciliationRequired {
					t.Fatalf("BeforeTool err = %v, want PROGRESS_RECONCILIATION_REQUIRED", beforeErr)
				}
				if !strings.Contains(noticeText, policycode.ProgressReconciliationRequired.String()) {
					t.Fatalf("finish notice omitted %s before refusal:\n%s", policycode.ProgressReconciliationRequired, noticeText)
				}
				if !strings.Contains(noticeText, handle) || !strings.Contains(refusal.Body, handle) {
					t.Fatalf("handle %q missing from notice or refusal", handle)
				}
			} else {
				if beforeErr != nil {
					t.Fatalf("BeforeTool with no open steps refused: %v", beforeErr)
				}
				if strings.Contains(noticeText, policycode.ProgressReconciliationRequired.String()) {
					t.Fatalf("finish notice with no open steps claimed to block:\n%s", noticeText)
				}
			}
		})
	}
}
