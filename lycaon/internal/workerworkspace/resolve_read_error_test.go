package workerworkspace_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerworkspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type failingWorkerTasks struct {
	worker.WorkerTasks
	err error
}

func (f *failingWorkerTasks) ReadTask(context.Context, string) (*api.WorkerTask, bool, error) {
	return nil, false, f.err
}

func TestDescriptorForJobReturnsUnavailableOnTaskReadError(t *testing.T) {
	database, repos, projects, q, tasks, project, primary, sess := newTestEnv(t)
	jobID, err := q.EnqueueWithProjectID(t.Context(), project.ID, api.WorkerTask{
		AgentType: "implementer", Prompt: "edit", Brief: "edit", ProjectID: project.ID, ParentSessionID: sess.ID, WorkspacePath: primary,
		Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue", err)
	boom := errors.New("task table unreadable")
	svc := workerworkspace.New(workerworkspace.Dependencies{
		Database: database, Sessions: repos.Sessions, Tasks: &failingWorkerTasks{WorkerTasks: tasks, err: boom}, Branches: q.Branches, Projects: projects,
	})
	defer svc.Close()
	_, err = svc.DescriptorForJob(t.Context(), people.Person{ID: sess.OwnerPersonID}, project.ID, sess.ID, jobID)
	var fault *workerworkspace.Fault
	if !errors.As(err, &fault) || fault.Kind != workerworkspace.FaultUnavailable || !errors.Is(err, boom) {
		t.Fatalf("DescriptorForJob err = %v, want FaultUnavailable wrapping %v", err, boom)
	}
}
