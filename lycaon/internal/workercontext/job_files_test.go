package workercontext_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"testing"

	sessionworkercontext "github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workercontext"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestJobFilesSelectPolicyAcrossRestart(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []string
		raw   sql.NullString
	}{
		{"override", []string{"job.go"}, sql.NullString{Valid: true, String: `["job.go"]`}},
		{"empty", []string{}, sql.NullString{Valid: true, String: "[]"}},
		{"absent", nil, sql.NullString{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "worker.db")
			var id string
			for _, phase := range []string{"initial", "reopened"} {
				if !t.Run(phase, func(t *testing.T) {
					ctx := t.Context()
					database := testdbfixture.OpenPath(t, path)
					records := workerrecords.New(database)
					svc := worker.NewSQLServices(database, 1)
					q := svc.Queue
					agent := "repo-researcher"
					if phase == "initial" {
						testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
						testdbseed.InsertChildSession(t, database, "child", "parent")
						actor := workerrecords.Actor{SessionID: "parent", Role: workerrecords.RoleCoordinator, PrincipalID: "parent"}
						w, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{
							Name: "reader", ChildSessionID: "child", ScopeMode: workerrecords.ScopeRead, AgentType: agent, Files: []string{"plan.go"},
						})
						testutil.FailErr(t, "create worker", err)
						id, err = q.Enqueue(ctx, api.WorkerTask{
							ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "parent", ChildSessionID: "child",
							AgentType: agent, Prompt: "review", Brief: "review", Files: tc.files,
							Scope: &api.TaskScope{Mode: api.TaskScopeModeRead, Paths: []string{"scope"}},
						})
						testutil.FailErr(t, "enqueue", err)
						_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "round"}, w.WorkerID, workerrecords.RoundSpec{JobID: id, ExecutionTarget: "local"})
						testutil.FailErr(t, "admit", err)
					}
					var job sql.NullString
					var plan string
					err := database.QueryRowContext(ctx, `SELECT j.files_json, w.files_json FROM worker_jobs j JOIN worker_rounds r ON r.job_id=j.id JOIN workers w ON w.id=r.worker_id WHERE j.id=?`, id).Scan(&job, &plan)
					testutil.FailErr(t, "read stored lists", err)
					if job != tc.raw || plan != `["plan.go"]` {
						t.Fatalf("job=%+v plan=%q", job, plan)
					}
					workspace := workerworkspace.New(nil, nil, nil)
					defer workspace.Close()
					workspace.SetTasks(svc.Tasks)
					paths := []string{"not called"}
					builder := workercontext.CompositeWorkerContext{
						Records: records, PromptJob: workspace.PromptJob,
						AgentsMDChain: func(_ context.Context, _, _ string, selected []string) (api.Message, error) {
							paths = slices.Clone(selected)
							return api.Message{}, nil
						},
					}
					child := &api.Session{ID: "child", ParentSessionID: "parent", AgentType: agent}
					_, err = builder.BuildWorkerPromptContext(sessionworkercontext.WithJob(ctx, id), child.ID, child)
					testutil.FailErr(t, "read policy context", err)
					if !slices.Equal(paths, tc.files) {
						t.Fatalf("policy selected %v, want %v", paths, tc.files)
					}
				}) {
					break
				}
			}
		})
	}
}
