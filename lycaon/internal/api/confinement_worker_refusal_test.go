package api_test

import (
	"context"
	"net/http"
	"os"
	"sync/atomic"
	"testing"

	hostapi "github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/project"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/usernotice"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/internal/workeridentity"
	"github.com/lycaon/lycaon/internal/workspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// refusingRebuilder stands where a host without its sandbox stops a rebuild.
type refusingRebuilder struct {
	worker.WorkerWorkspaceManager
	hits *atomic.Int32
	err  error
}

func (refusingRebuilder) CheckFolder(context.Context, string) error { return nil }

func (r refusingRebuilder) RebuildRecoveredBranch(context.Context, string) (bool, error) {
	r.hits.Add(1)
	return false, r.err
}

func workerRestoreRefusalCase(t *testing.T, notices *usernotice.Catalog, cause error) confinementOperationCase {
	t.Helper()
	database := testdbfixture.Open(t, "worker_restore_refusal.db")
	services := worker.NewSQLServices(database, 1)
	srv := contractfixture.NewTestServer(t, contractfixture.WithWorkers(services.Queue, services.Tasks), func(d *hostapi.Dependencies) {
		d.Core.UserNotices = notices
		d.Core.Database = database
		d.Core.Store = sessionstore.NewSQL(database)
		d.Core.Projects = project.NewSQLRegistry(database)
		d.Workflow.Branches = services.Queue.Branches
	})
	contractfixture.StopBackgroundOnCleanup(t, srv)
	primary := t.TempDir()
	p := contractfixture.CreateProjectForTest(t, srv, primary)
	sess := contractfixture.CreateSessionForProject(t, srv, p.ID)
	branch := workertest.NewBranch(t, database)
	testutil.FailErr(t, "record worker folder", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branch), workspace.JobMeta{
		Roots: []workspace.JobMetaRoot{{ID: p.Roots[0].ID, Label: p.Roots[0].Label, Path: primary, IsPrimary: true}}, SnapshotComplete: true,
	}))
	jobID, err := services.Queue.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		AgentType: "implementer", Prompt: "edit", Brief: "edit", ProjectID: p.ID, ParentSessionID: sess.ID,
		WorkspacePath: primary, WorkerFolders: wire.WorkerFolders{WorkspaceRoot: branch}, Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue worker", err)
	workertest.BindBranch(t, database, jobID, branch)
	testutil.FailErr(t, "clear worker folder", os.RemoveAll(branch))
	hits := &atomic.Int32{}
	services.Queue.Branches.SetWorkerWorkspaceManager(refusingRebuilder{hits: hits, err: cause})
	return confinementOperationCase{
		srv: srv, hits: hits,
		build: func(t *testing.T, op specConfinementOperation) *http.Request {
			return contractfixture.NewAuthedRequest(op.Method, bindOperationPath(t, op.Path, map[string]string{
				"id": sess.ID, "workspace_key": workeridentity.WorkspaceKey(p.ID, "", jobID),
			}), nil)
		},
	}
}
