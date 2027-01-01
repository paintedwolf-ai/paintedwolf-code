package contractfixture

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	hostapi "github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func DeleteProject(t *testing.T, srv *hostapi.Server, projectID string) {
	t.Helper()
	reqBody, err := json.Marshal(wire.ProjectRemovalRequest{OperationID: uuid.NewString()})
	testutil.FailErr(t, "encode removal request", err)
	req := NewAuthedRequest(http.MethodPost, "/v1/projects/"+projectID+"/removals", bytes.NewReader(reqBody))
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("remove project status = %d body = %s", w.Code, w.Body.String())
	}
	DrainBackground(t, srv)
}

// RemoveRoot removes a folder as Den does and returns the settled outcome.
func RemoveRoot(t testing.TB, host http.Handler, projectID, rootID string, force bool) wire.ProjectRemovalResult {
	t.Helper()
	settle := SettleRemoval
	if force {
		settle = ForceRemoval
	}
	result, err := settle(t.Context(), host, projectID, wire.ProjectRemovalRequest{RootID: rootID})
	testutil.FailErr(t, "remove folder", err)
	return result
}

// ForceRemoval removes a folder or project and ends the work that each answer names.
func ForceRemoval(ctx context.Context, host http.Handler, projectID string, removal wire.ProjectRemovalRequest) (wire.ProjectRemovalResult, error) {
	result, err := SettleRemoval(ctx, host, projectID, removal)
	for range 3 {
		if err != nil || result.DependentsDigest == "" {
			break
		}
		removal.Force, removal.DependentsDigest = true, result.DependentsDigest
		result, err = SettleRemoval(ctx, host, projectID, removal)
	}
	return result, err
}

// SettleRemoval sends a removal under a new operation id and reads it until it settles.
func SettleRemoval(ctx context.Context, host http.Handler, projectID string, removal wire.ProjectRemovalRequest) (wire.ProjectRemovalResult, error) {
	var result wire.ProjectRemovalResult
	call := func(method, path string, body []byte, want int) error {
		w := httptest.NewRecorder()
		host.ServeHTTP(w, NewAuthedRequest(method, "/v1/projects/"+projectID+"/removals"+path, bytes.NewReader(body)).WithContext(ctx))
		if w.Code != want {
			return fmt.Errorf("%s removal status = %d body = %s", method, w.Code, w.Body.String())
		}
		result = wire.ProjectRemovalResult{}
		return json.Unmarshal(w.Body.Bytes(), &result)
	}
	removal.OperationID, removal.RemoveExtensions = uuid.NewString(), []string{}
	body, err := json.Marshal(removal)
	if err != nil {
		return result, err
	}
	if err := call(http.MethodPost, "", body, http.StatusAccepted); err != nil {
		return result, err
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for result.Progress != nil {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return result, ctx.Err()
		}
		// The host answers with the removal that already runs for the same subject.
		if err := call(http.MethodGet, "/"+result.OperationID, nil, http.StatusOK); err != nil {
			return result, err
		}
	}
	return result, nil
}

func EnqueueBranchJob(t *testing.T, q *worker.SQLQueue, database db.Handle, projectID, branchRoot string) string {
	t.Helper()
	id, err := q.EnqueueWithProjectID(context.Background(), projectID, wire.WorkerTask{
		AgentType:     "implementer",
		Prompt:        "fixture",
		Brief:         "fixture",
		ProjectID:     projectID,
		WorkspacePath: t.TempDir(),
		WorkerFolders: wire.WorkerFolders{WorkspaceRoot: branchRoot},
		Scope:         &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue", err)
	if branchRoot != "" {
		workertest.BindBranch(t, database, id, branchRoot)
	}
	return id
}

func NewSnapshotTestServer(t *testing.T) *hostapi.Server {
	t.Helper()
	_, ledgerDB, withLedger := TestSourceLedger(t)
	// Shared persistence lets deletion cascade snapshot pins.
	return NewTestServer(t, withLedger, func(d *hostapi.Dependencies) {
		d.Core.Projects = project.NewSQLRegistry(ledgerDB)
		if d.Core.Sessions != nil {
			d.Core.Sessions.SetProjectRegistry(d.Core.Projects)
		}
	})
}

func PublishSnapshotFor(t *testing.T, srv *hostapi.Server, root string) {
	t.Helper()
	store := srv.Sources.Workspace.SourceLedger.Snapshots
	if store == nil {
		t.Fatal("test server has no snapshot store")
	}
	_, err := store.Ensure(t.Context(), sourcesnapshot.Request{
		Roots: []sourcesnapshot.Root{{Path: root}},
	})
	testutil.FailErr(t, "publish snapshot", err)
}

func SeedProjectWithSnapshot(t *testing.T, srv *hostapi.Server, root string) wire.Project {
	t.Helper()
	p := CreateProjectForTest(t, srv, root)
	DrainBackground(t, srv)
	PublishSnapshotFor(t, srv, p.Roots[0].Path)
	return p
}

// Deleting a project releases its snapshots and the content they pin.

func SnapshotCount(t *testing.T, srv *hostapi.Server) int {
	t.Helper()
	var count int
	testutil.FailErr(t, "count snapshots", srv.Sources.Workspace.SourceLedger.LedgerDB().
		QueryRowContext(t.Context(), `SELECT COUNT(*) FROM source_snapshots`).Scan(&count))
	return count
}

type SwitchingProjectRegistry struct {
	project.Registry
	First  *project.Project
	Second *project.Project
	Armed  atomic.Bool
	Gets   atomic.Int32
}

func (r *SwitchingProjectRegistry) Arm(first, second *project.Project) {
	r.First, r.Second = first, second
	r.Armed.Store(true)
}

func (r *SwitchingProjectRegistry) Get(ctx context.Context, id string) (*project.Project, error) {
	if !r.Armed.Load() {
		return r.Registry.Get(ctx, id)
	}
	if r.Gets.Add(1) == 1 {
		return r.First, nil
	}
	return r.Second, nil
}
