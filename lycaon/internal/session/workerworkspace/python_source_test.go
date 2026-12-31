package workerworkspace

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPythonSourceObservesCurrentWorkerScopeAndBranch(t *testing.T) {
	service := New(nil, nil, nil)
	t.Cleanup(service.Close)
	service.SetTasks(reservationJobs{jobs: map[string]*api.WorkerTask{
		"read":    {ID: "read", ParentSessionID: "parent", ChildSessionID: "child", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, WorkerFolders: api.WorkerFolders{WorkspaceRoot: "/review"}},
		"write":   {ID: "write", ParentSessionID: "parent", ChildSessionID: "child", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}, WorkerFolders: api.WorkerFolders{WorkspaceRoot: "/work"}},
		"foreign": {ID: "foreign", ParentSessionID: "parent", ChildSessionID: "other"},
		"pending": {ID: "pending", ParentSessionID: "parent", ChildSessionID: "child", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}},
	}})
	child := &api.Session{ID: "child", ParentSessionID: "parent"}
	for _, row := range []struct {
		job              string
		readOnly, branch bool
	}{
		{"read", true, true}, {"write", false, true}, {"pending", false, false}, {"foreign", true, false}, {"missing", true, false}, {"", true, false},
	} {
		t.Run("job="+row.job, func(t *testing.T) {
			task, err := service.PromptJob(workercontext.WithJob(t.Context(), row.job), child)
			if row.job == "missing" || row.job == "foreign" {
				if !errors.Is(err, ErrTaskUnavailable) {
					t.Fatalf("missing job = %v", err)
				}
				return
			}
			root, got := PromptSource(child, task)
			if err != nil || (root != "") != row.branch {
				t.Fatalf("root=%q err=%v", root, err)
			}
			if !got.Worker || got.ReadOnly != row.readOnly || got.OnBranch != row.branch {
				t.Fatalf("worker authority = %+v", got)
			}
		})
	}
}
