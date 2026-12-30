package workerworkspace

import (
	"testing"

	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPythonSourceObservesCurrentWorkerScopeAndBranch(t *testing.T) {
	service := New(nil, nil, nil)
	t.Cleanup(service.Close)
	service.SetTasks(reservationJobs{jobs: map[string]*api.WorkerTask{
		"read":    {Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, WorkerFolders: api.WorkerFolders{WorkspaceRoot: "/review"}},
		"write":   {Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}, WorkerFolders: api.WorkerFolders{WorkspaceRoot: "/work"}},
		"pending": {Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}},
	}})
	child := &api.Session{ID: "child", ParentSessionID: "parent"}
	for _, row := range []struct {
		job              string
		readOnly, branch bool
	}{
		{"read", true, true}, {"write", false, true}, {"pending", false, false}, {"missing", true, false}, {"", true, false},
	} {
		t.Run("job="+row.job, func(t *testing.T) {
			got := service.PythonSource(workercontext.WithJob(t.Context(), row.job), child)
			if !got.Worker || got.ReadOnly != row.readOnly || got.OnBranch != row.branch {
				t.Fatalf("worker authority = %+v", got)
			}
		})
	}
}
