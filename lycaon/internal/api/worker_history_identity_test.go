package api

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestHistoryIdentityCollisions(t *testing.T) {
	for _, name := range []bool{false, true} {
		for _, child := range []bool{false, true} {
			for _, record := range []bool{false, true} {
				for _, job := range []bool{false, true} {
					t.Run(fmt.Sprintf("name=%t/child=%t/record=%t/job=%t", name, child, record, job), func(t *testing.T) {
						env := newWorkerHistoryTestEnv(t)
						target := env.childID
						want := ""
						if name {
							env.insertHistoryWorker(t, uuid.NewString(), target, "")
						}
						if child {
							want = uuid.NewString()
							env.insertHistoryWorker(t, want, "child", target)
						}
						if record {
							want = target
							env.insertHistoryWorker(t, want, "record", "")
						}
						if job {
							want = uuid.NewString()
							env.insertHistoryWorker(t, want, "round", "")
							env.admitHistoryJob(t, want, target)
						}
						for _, sessionID := range []string{env.sessionID, env.childID} {
							rec, page := env.getHistory(t, url.Values{
								"project_id": {env.projectID}, "session_id": {sessionID}, "worker": {target},
							})
							if want == "" || sessionID != env.sessionID {
								if rec.Code != http.StatusNotFound {
									t.Fatalf("unresolved subject returned %d", rec.Code)
								}
							} else if rec.Code != http.StatusOK || page.WorkerID != want {
								t.Fatalf("resolved history = %d %q, want %d %q", rec.Code, page.WorkerID, http.StatusOK, want)
							}
						}
					})
				}
			}
		}
	}
}

func (e *workerHistoryTestEnv) insertHistoryWorker(t *testing.T, id, name, child string) {
	t.Helper()
	err := db.New(e.sqlDB).InsertWorker(t.Context(), db.InsertWorkerParams{
		ID: id, ProjectID: e.projectID, SessionID: e.sessionID, Name: name, ChildSessionID: db.NullString(child),
		AgentType: "implementer", ScopeMode: "read", CharterJson: "{}", FilesJson: "[]", CriteriaJson: "[]", OperationID: id,
	})
	testutil.FailErr(t, "insert history worker", err)
}

func (e *workerHistoryTestEnv) admitHistoryJob(t *testing.T, workerID, jobID string) {
	t.Helper()
	ctx := t.Context()
	_, err := e.queue.Enqueue(ctx, wire.WorkerTask{
		ID: jobID, ProjectID: e.projectID, ParentSessionID: e.sessionID, AgentType: "implementer",
		Status: wire.WorkerStatusPending, ExecutionTarget: wire.ExecutionTargetLocal, Prompt: "work", Brief: "review",
	})
	testutil.FailErr(t, "enqueue history job", err)
	actor := workerrecords.Actor{SessionID: e.sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: e.sessionID}
	_, err = e.records.AdmitRound(ctx, actor, workerrecords.Op{ID: jobID}, workerID, workerrecords.RoundSpec{
		JobID: jobID, ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit history round", err)
}
