package sourcecontracts

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"github.com/lycaon/lycaon/internal/workeridentity"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"
	hostapi "github.com/lycaon/lycaon/internal/api"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"

	"github.com/lycaon/lycaon/internal/workspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func createTreeViewForTest(t *testing.T, srv *hostapi.Server, p *wire.Project, workspaceID string, intent wire.SourceTreeIntent) wire.SourceTreeView {
	t.Helper()
	body, err := json.Marshal(wire.SourceViewCreate{
		Tree: &wire.SourceTreeViewCreate{
			Kind:        "tree",
			OperationID: uuid.NewString(),
			ClientID:    "worker-tree-test-client",
			WorkspaceID: workspaceID,
			Intent:      intent,
		},
	})
	testutil.FailErr(t, "marshal tree create", err)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodPost, "/v1/projects/"+p.ID+"/source/views", bytes.NewReader(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create tree view = %d %s", rec.Code, rec.Body.String())
	}
	var res wire.SourceView
	testutil.FailErr(t, "decode tree view", json.Unmarshal(rec.Body.Bytes(), &res))
	if res.Tree == nil {
		t.Fatalf("expected tree view response, got %+v", res)
	}
	return *res.Tree
}

func acquireTreePresentationForTest(t *testing.T, srv *hostapi.Server, projectID, viewID string) (string, wire.SourceTreeView) {
	t.Helper()
	var state wire.SourceTreeView
	testutil.WaitFor(t, "tree view becomes ready", func() bool {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+projectID+"/source/views/"+viewID, nil))
		if rec.Code != http.StatusOK {
			return false
		}
		var out wire.SourceView
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Tree == nil {
			return false
		}
		state = *out.Tree
		return state.State == "ready"
	})
	pres := contractfixture.PresentationForTest(t, srv, projectID, viewID, state.IntentRevision)
	return pres.ID, *pres.View.Tree
}

// awaitTreeRowForTest reads a fresh presentation each time the view's
// projection advances, until a row matches. Presentations are created only
// for new projections, so the wait stays within the host's request limits.
func awaitTreeRowForTest(t *testing.T, srv *hostapi.Server, projectID, viewID, step string, match func(wire.SourceTreeRow) bool) (string, wire.SourceTreeFrame) {
	t.Helper()
	var presID, seen string
	var frame wire.SourceTreeFrame
	testutil.WaitFor(t, step, func() bool {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+projectID+"/source/views/"+viewID, nil))
		var out wire.SourceView
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.Tree == nil || out.Tree.State != "ready" {
			return false
		}
		if presID != "" && out.Tree.ProjectionRevision == seen {
			return false
		}
		seen = out.Tree.ProjectionRevision
		presID = contractfixture.PresentationForTest(t, srv, projectID, viewID, out.Tree.IntentRevision).ID
		frame = readTreeFrameForTest(t, srv, projectID, viewID, presID, nil)
		return slices.ContainsFunc(frame.Rows, match)
	})
	return presID, frame
}

func readTreeFrameForTest(t *testing.T, srv *hostapi.Server, projectID, viewID, presID string, q url.Values) wire.SourceTreeFrame {
	t.Helper()
	u := "/v1/projects/" + projectID + "/source/views/" + viewID + "/presentations/" + presID + "/rows"
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodGet, u, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("read tree frame = %d %s", rec.Code, rec.Body.String())
	}
	var out wire.SourceViewFrame
	testutil.FailErr(t, "decode tree frame", json.Unmarshal(rec.Body.Bytes(), &out))
	if out.Tree == nil {
		t.Fatalf("expected tree frame, got %+v", out)
	}
	return *out.Tree
}

func applyTreeCommandForTest(t *testing.T, srv *hostapi.Server, projectID, viewID, expectedIntent string, cmd wire.SourceTreeCommand) wire.SourceTreeView {
	t.Helper()
	body, err := json.Marshal(wire.SourceViewUpdate{
		Tree: &wire.SourceTreeViewUpdate{
			Kind:                   "tree",
			OperationID:            uuid.NewString(),
			ExpectedIntentRevision: expectedIntent,
			Command:                cmd,
		},
	})
	testutil.FailErr(t, "marshal tree apply", err)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodPost, "/v1/projects/"+projectID+"/source/views/"+viewID+"/apply", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("apply tree command = %d %s", rec.Code, rec.Body.String())
	}
	var out wire.SourceView
	testutil.FailErr(t, "decode apply response", json.Unmarshal(rec.Body.Bytes(), &out))
	if out.Tree == nil {
		t.Fatalf("expected tree view, got %+v", out)
	}
	return *out.Tree
}

func TestWorkerWorkspaceTreeSectionsDisclosureLocateAndChatSwitch(t *testing.T) {
	database := testdbfixture.Open(t, "worker_tree_http.db")
	queueServices := worker.NewSQLServices(database, 1)
	queue := queueServices.Queue
	projects := project.NewSQLRegistry(database)
	srv := contractfixture.NewTestServer(t, contractfixture.WithWorkers(queue, queueServices.Tasks), func(d *hostapi.Dependencies) {
		d.Core.Database = database
		d.Core.Store = store.NewSQL(database)
		d.Core.Projects = projects
	})

	primary := t.TempDir()
	testutil.FailErr(t, "write project file", os.WriteFile(filepath.Join(primary, "README.md"), []byte("project\n"), 0o644))
	p := contractfixture.CreateProjectForTest(t, srv, primary)
	physical, err := projects.Get(t.Context(), p.ID)
	testutil.FailErr(t, "load physical project", err)
	workspaceID := physical.WorkspaceID()
	rootID := p.Roots[0].ID

	// Two chats in the same project with identical (empty) outside locations,
	// each owning a distinct worker workspace.
	chat1 := contractfixture.CreateSessionForProject(t, srv, p.ID)
	chat2 := contractfixture.CreateSessionForProject(t, srv, p.ID)

	branch1 := workertest.NewBranch(t, database)
	testutil.FailErr(t, "write branch1 file", os.WriteFile(filepath.Join(branch1, "worker1.ts"), []byte("w1\n"), 0o644))
	testutil.FailErr(t, "write job1 meta", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branch1), workspace.JobMeta{
		Roots:            []workspace.JobMetaRoot{{ID: rootID, Label: p.Roots[0].Label, Path: primary, IsPrimary: true}},
		SnapshotComplete: true,
	}))
	job1, err := queue.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		AgentType: "implementer",
		Prompt:    "w1", Brief: "w1", WorkerName: "alpha", ProjectID: p.ID, ParentSessionID: chat1.ID,
		WorkspacePath: primary, WorkerFolders: wire.WorkerFolders{WorkspaceRoot: branch1},
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue job1", err)
	workertest.BindBranch(t, database, job1, branch1)
	key1 := workeridentity.WorkspaceKey(p.ID, "", job1)

	branch2 := workertest.NewBranch(t, database)
	testutil.FailErr(t, "write branch2 file", os.WriteFile(filepath.Join(branch2, "worker2.ts"), []byte("w2\n"), 0o644))
	testutil.FailErr(t, "write job2 meta", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branch2), workspace.JobMeta{
		Roots:            []workspace.JobMetaRoot{{ID: rootID, Label: p.Roots[0].Label, Path: primary, IsPrimary: true}},
		SnapshotComplete: true,
	}))
	job2, err := queue.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		AgentType: "implementer",
		Prompt:    "w2", Brief: "w2", WorkerName: "beta", ProjectID: p.ID, ParentSessionID: chat2.ID,
		WorkspacePath: primary, WorkerFolders: wire.WorkerFolders{WorkspaceRoot: branch2},
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue job2", err)
	workertest.BindBranch(t, database, job2, branch2)
	key2 := workeridentity.WorkspaceKey(p.ID, "", job2)

	// 1. Without include_workers: no worker_workspaces, no workers section.
	viewNoWorkers := createTreeViewForTest(t, srv, &p, workspaceID, wire.SourceTreeIntent{ChatID: chat1.ID})
	if len(viewNoWorkers.WorkerWorkspaces) != 0 {
		t.Fatalf("expected no worker_workspaces without include_workers, got %+v", viewNoWorkers.WorkerWorkspaces)
	}
	pres0, _ := acquireTreePresentationForTest(t, srv, p.ID, viewNoWorkers.ID)
	frame0 := readTreeFrameForTest(t, srv, p.ID, viewNoWorkers.ID, pres0, nil)
	if len(frame0.Sections) != 1 || frame0.Sections[0].Kind != wire.SourceTreeSectionKindProject {
		t.Fatalf("sections without include_workers = %+v, want [project]", frame0.Sections)
	}

	// 2. With include_workers: true: chat1's worker alpha appears, chat2's beta does not.
	view := createTreeViewForTest(t, srv, &p, workspaceID, wire.SourceTreeIntent{ChatID: chat1.ID, IncludeWorkers: true})
	if len(view.WorkerWorkspaces) != 1 || view.WorkerWorkspaces[0].WorkspaceKey != key1 || view.WorkerWorkspaces[0].State != wire.WorkerWorkspaceStateReady {
		t.Fatalf("worker_workspaces = %+v, want only key1 ready", view.WorkerWorkspaces)
	}
	pres1, _ := acquireTreePresentationForTest(t, srv, p.ID, view.ID)
	frame1 := readTreeFrameForTest(t, srv, p.ID, view.ID, pres1, nil)
	if len(frame1.Sections) != 2 || frame1.Sections[0].Kind != wire.SourceTreeSectionKindProject || frame1.Sections[1].Kind != wire.SourceTreeSectionKindWorkers {
		t.Fatalf("sections = %+v, want project + workers", frame1.Sections)
	}

	// 3. Expand worker alpha and verify worker1.ts is listed and locatable.
	view = applyTreeCommandForTest(t, srv, p.ID, view.ID, view.IntentRevision, wire.SourceTreeCommand{
		Toggle: &wire.SourceTreeToggle{
			Kind:    "toggle",
			Address: wire.SourceTreeAddress{WorkspaceKey: key1, RootID: key1, Path: "."},
		},
	})
	expandedPres, _ := awaitTreeRowForTest(t, srv, p.ID, view.ID, "expanded worker workspace lists worker1.ts", func(row wire.SourceTreeRow) bool {
		return row.Address.WorkspaceKey == key1 && row.Address.RootID == rootID && row.Address.Path == "worker1.ts"
	})

	// Locate worker1.ts via encoded anchor carrying workspace_key.
	anchorBytes, _ := json.Marshal(wire.SourceTreeAddress{WorkspaceKey: key1, RootID: rootID, Path: "worker1.ts"})
	anchor := base64.RawURLEncoding.EncodeToString(anchorBytes)
	locRec := httptest.NewRecorder()
	srv.ServeHTTP(locRec, contractfixture.NewAuthedRequest(http.MethodGet,
		"/v1/projects/"+p.ID+"/source/views/"+view.ID+"/presentations/"+expandedPres+"/locate?anchor="+url.QueryEscape(anchor), nil))
	if locRec.Code != http.StatusOK {
		t.Fatalf("locate worker file = %d %s", locRec.Code, locRec.Body.String())
	}
	var locOut wire.SourceViewLocation
	testutil.FailErr(t, "decode locate", json.Unmarshal(locRec.Body.Bytes(), &locOut))
	if locOut.Tree == nil || !locOut.Tree.Visible || locOut.Tree.Address.WorkspaceKey != key1 || locOut.Tree.Address.Path != "worker1.ts" {
		t.Fatalf("locate result = %+v, want visible worker1.ts", locOut.Tree)
	}

	// Malformed workspace_key in locate anchor must be rejected with 400.
	badAnchorBytes, _ := json.Marshal(wire.SourceTreeAddress{WorkspaceKey: "not-a-uuid", RootID: rootID, Path: "worker1.ts"})
	badAnchor := base64.RawURLEncoding.EncodeToString(badAnchorBytes)
	badLocRec := httptest.NewRecorder()
	srv.ServeHTTP(badLocRec, contractfixture.NewAuthedRequest(http.MethodGet,
		"/v1/projects/"+p.ID+"/source/views/"+view.ID+"/presentations/"+expandedPres+"/locate?anchor="+url.QueryEscape(badAnchor), nil))
	if badLocRec.Code != http.StatusBadRequest {
		t.Fatalf("malformed workspace_key locate = %d %s, want 400", badLocRec.Code, badLocRec.Body.String())
	}

	// 4. Write a new file into branch1 and emit a worker-kind sourcefeed event -> disclosed workspace refreshes!
	testutil.FailErr(t, "write live file", os.WriteFile(filepath.Join(branch1, "live-update.ts"), []byte("live\n"), 0o644))
	sourcefeed.Emit(t.Context(), sourcefeed.Change{
		ProjectID:     p.ID,
		WorkspaceID:   workspaceID,
		WorkspaceKind: wire.SourceWorkspaceKindWorker,
		RootID:        rootID,
		Path:          "live-update.ts",
		Op:            wire.SourceChangeOpWrite,
		Origin:        wire.SourceChangeOriginAgent,
		JobID:         job1,
	})
	awaitTreeRowForTest(t, srv, p.ID, view.ID, "worker-kind source event refreshes disclosed workspace", func(row wire.SourceTreeRow) bool {
		return row.Address.WorkspaceKey == key1 && row.Address.Path == "live-update.ts"
	})

	// 5. Switch chat to chat2 (equal outside locations = empty, different workers) -> alpha replaced by beta!
	view = applyTreeCommandForTest(t, srv, p.ID, view.ID, view.IntentRevision, wire.SourceTreeCommand{
		SelectChat: &wire.SourceTreeSelectChat{
			Kind:   "select_chat",
			ChatID: chat2.ID,
		},
	})
	if len(view.WorkerWorkspaces) != 1 || view.WorkerWorkspaces[0].WorkspaceKey != key2 {
		t.Fatalf("after chat switch: worker_workspaces = %+v, want only key2", view.WorkerWorkspaces)
	}
	pres2, _ := acquireTreePresentationForTest(t, srv, p.ID, view.ID)
	frame2 := readTreeFrameForTest(t, srv, p.ID, view.ID, pres2, nil)
	var sawBeta bool
	for _, row := range frame2.Rows {
		if row.WorkspaceKey == key1 {
			t.Fatalf("chat1 worker leaked into chat2 tree after chat switch: %+v", row)
		}
		if row.Kind == "workspace" && row.WorkspaceKey == key2 && row.WorkspaceState == wire.WorkerWorkspaceStateReady {
			sawBeta = true
		}
	}
	if !sawBeta {
		t.Fatalf("expected chat2 worker beta in frame after chat switch: %+v", frame2.Rows)
	}
}
