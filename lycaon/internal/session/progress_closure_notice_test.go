package session

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/guidance"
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
			if tc.openStep {
				progresstest.SeedRows(t, store, rootID, progress.RowSpec{Label: "deliver feature"})
			} else {
				seeded := progresstest.SeedRows(t, store, rootID, progress.RowSpec{Label: "deliver feature"})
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
			testdbseed.InsertSession(t, repos.DB(), rootID, testdbseed.DefaultProjectID)
			sess, err := repos.Sessions.Get(ctx, rootID)
			testutil.FailErr(t, "load session", err)

			// Seed a settled worker result that has NOT been presented in any reply yet.
			const jobID = "job-finish-1"
			const handle = "fixer#1"
			childID := "child-" + tc.name
			_, err = repos.DB().ExecContext(ctx, `INSERT INTO sessions (
				id, project_id, owner_person_id, posture, status, parent_session_id, created_at, activity_at, updated_at, root_session_id
			) VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', ?, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', ?)`,
				childID, testdbseed.DefaultProjectID, rootID, rootID)
			testutil.FailErr(t, "insert child session", err)
			records := workerrecords.New(repos.DB())
			actor := workerrecords.Actor{SessionID: rootID, Role: workerrecords.RoleCoordinator, PrincipalID: rootID}
			w, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create-" + jobID}, workerrecords.WorkerSpec{
				Name: "fixer", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: childID,
			})
			testutil.FailErr(t, "create worker", err)
			_, err = repos.DB().ExecContext(ctx, `INSERT INTO worker_jobs (
				id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at
			) VALUES (?, ?, ?, ?, 'implementer', 'complete', 'do work', 'do work', '2026-01-01T00:00:00Z')`,
				jobID, testdbseed.DefaultProjectID, rootID, childID)
			testutil.FailErr(t, "insert job", err)
			attemptID := uuid.NewString()
			_, err = repos.DB().ExecContext(ctx, `INSERT INTO worker_attempts (
				id, worker_job_id, attempt, claim_token, status, started_at
			) VALUES (?, ?, 1, ?, 'succeeded', '2026-01-01T00:00:00Z')`, attemptID, jobID, uuid.NewString())
			testutil.FailErr(t, "insert attempt", err)
			_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "admit-" + jobID}, w.WorkerID, workerrecords.RoundSpec{
				JobID: jobID, ExecutionTarget: "local",
			})
			testutil.FailErr(t, "admit round", err)
			_, err = repos.DB().ExecContext(ctx, `INSERT INTO worker_results (
				id, worker_job_id, worker_attempt_id, status, result_json, created_at
			) VALUES (?, ?, ?, 'complete', '{"status":"complete","summary":"finished"}', '2026-01-01T00:00:01Z')`,
				handle, jobID, attemptID)
			testutil.FailErr(t, "insert worker result", err)
			_, err = repos.DB().ExecContext(ctx, `UPDATE worker_rounds SET settled_at = '2026-01-01T00:00:01Z' WHERE job_id = ?`, jobID)
			testutil.FailErr(t, "settle round", err)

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

			// Emit and deliver the finish notice before any reply has shown the result.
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

			// Store the reply that received the notice (recording presentation).
			turnExec, err := repos.Turns.BeginTurn(ctx, sessionstore.TurnStart{
				SessionID: rootID, ProjectID: testdbseed.DefaultProjectID, Origin: sessionstore.TurnOriginUser, InputJSON: "{}",
			})
			testutil.FailErr(t, "begin turn", err)
			_, err = repos.Turns.SettleModelOutput(ctx, sessionstore.ModelOutput{
				ID: uuid.NewString(), TurnAttemptID: turnExec.Attempt.ID, SessionID: rootID,
				Iteration: 1, MessageID: uuid.NewString(), Content: "reply", WorkerNotices: notices,
			})
			testutil.FailErr(t, "settle model output", err)

			// Now check the next gated tool start via BeforeTool.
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
				if !strings.Contains(noticeText, handle) {
					t.Fatalf("finish notice omitted handle %q:\n%s", handle, noticeText)
				}
				if !strings.Contains(refusal.Body, handle) {
					t.Fatalf("refusal body omitted handle %q:\n%s", handle, refusal.Body)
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
