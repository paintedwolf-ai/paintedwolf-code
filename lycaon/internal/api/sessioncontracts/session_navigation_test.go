package sessioncontracts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/lycaon/lycaon/internal/workeridentity"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	hostapi "github.com/lycaon/lycaon/internal/api"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/internal/workerplacement"
	"github.com/lycaon/lycaon/internal/workerworkspace"
	"github.com/lycaon/lycaon/internal/workspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestMessageNavigationEndpointResolvesStoredDestinations(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "hidden file", os.WriteFile(filepath.Join(root, ".local.txt"), []byte("local"), 0600))
	srv := contractfixture.NewTestServer(t)
	srv.Admin.SessionAdmin.Lifecycle.Sessions.SetProjectRegistry(srv.Sources.Workspace.ProjectRegistry)
	sess := contractfixture.CreateSessionAtPathOnServer(t, srv, root, wire.SessionPostureBuild)
	project, err := srv.Sources.Workspace.ProjectRegistry.Get(t.Context(), sess.ProjectID)
	testutil.FailErr(t, "project", err)
	content := "See [local](.local.txt)"
	refs := []wire.NavigationReference{{Mention: ".local.txt", ProjectID: project.ID, RootID: project.Roots[0].ID, Path: ".local.txt", Explicit: true, ID: "ref-0", Syntax: "link", Status: wire.NavigationPending}}
	testutil.FailErr(t, "assistant message", srv.Admin.SessionAdmin.Transcript.TranscriptStore.AppendMessages(t.Context(), sess.ID, wire.Message{ID: "navigation-message", Role: wire.MessageRoleAssistant, Content: content, Visibility: wire.MessageVisibilityTranscript, NavigationRefs: refs}))
	request := wire.ResolveMessageNavigationRequest{MessageID: "navigation-message", ContentSHA256: store.NavigationContentHash(content)}
	raw, err := json.Marshal(request)
	testutil.FailErr(t, "encode request", err)
	response := httptest.NewRecorder()
	srv.ServeHTTP(response, contractfixture.NewAuthedRequest(http.MethodPost, "/v1/sessions/"+sess.ID+"/navigation", bytes.NewReader(raw)))
	if response.Code != http.StatusOK {
		t.Fatalf("resolve status=%d body=%s", response.Code, response.Body.String())
	}
	var result wire.MessageNavigationResponse
	testutil.FailErr(t, "decode result", json.Unmarshal(response.Body.Bytes(), &result))
	if len(result.References) != 1 || result.References[0].Status != wire.NavigationResolved {
		t.Fatalf("result=%+v", result)
	}
	request.ContentSHA256 = store.NavigationContentHash("new text")
	raw, err = json.Marshal(request)
	testutil.FailErr(t, "encode stale request", err)
	response = httptest.NewRecorder()
	srv.ServeHTTP(response, contractfixture.NewAuthedRequest(http.MethodPost, "/v1/sessions/"+sess.ID+"/navigation", bytes.NewReader(raw)))
	if response.Code != http.StatusConflict {
		t.Fatalf("stale response=%d %s", response.Code, response.Body.String())
	}
}

func TestMessageNavigationUsesWorkerTree(t *testing.T) {
	database := testdbfixture.Open(t, "workers.db")
	primary, branch := t.TempDir(), workertest.NewBranch(t, database)
	testutil.FailErr(t, "primary-only file", os.WriteFile(filepath.Join(primary, "primary.go"), nil, 0600))
	testutil.FailErr(t, "worker-only file", os.WriteFile(filepath.Join(branch, "worker.go"), nil, 0600))
	queue := worker.NewSQLServices(database, 1).Queue
	srv := contractfixture.NewTestServer(t, func(d *hostapi.Dependencies) {
		d.Core.Database = database
		d.Core.Store = store.NewSQL(database)
		d.Core.Projects = project.NewSQLRegistry(database)
		d.Workflow.Workers = queue
	})
	proj := contractfixture.CreateProjectForTest(t, srv, primary)
	rootID := proj.Roots[0].ID
	sess := contractfixture.CreateSessionForProject(t, srv, proj.ID)
	testutil.FailErr(t, "branch metadata", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branch), workspace.JobMeta{
		Roots: []workspace.JobMetaRoot{{ID: rootID, Label: proj.Roots[0].Label, Path: primary, IsPrimary: true}}, SnapshotComplete: true,
	}))
	jobID, err := queue.EnqueueWithProjectID(t.Context(), proj.ID, wire.WorkerTask{
		AgentType: "implementer",
		Prompt:    "fixture", Brief: "fixture", ProjectID: proj.ID, ParentSessionID: sess.ID,
		WorkspacePath: primary, WorkspaceRoot: branch,
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue worker", err)
	workertest.BindBranch(t, database, jobID, branch)
	server := srv.Admin.SessionAdmin.Navigation
	p, err := srv.Sources.Workspace.ProjectRegistry.Get(t.Context(), proj.ID)
	testutil.FailErr(t, "get project", err)
	owner := people.Person{ID: sess.OwnerPersonID}
	refs := []wire.NavigationReference{
		{Mention: "worker.go", ProjectID: proj.ID, RootID: rootID, Path: "worker.go", Explicit: true, ID: "ref-0", Syntax: "code", Status: wire.NavigationPending},
		{Mention: "primary.go", ProjectID: proj.ID, RootID: rootID, Path: "primary.go", Explicit: true, ID: "ref-1", Syntax: "code", Status: wire.NavigationPending},
	}
	out, err := server.ResolveNavigationWorkspace(t.Context(), owner, sess.ID, p, wire.Message{WorkerID: jobID}, refs)
	testutil.FailErr(t, "resolve links", err)
	if out[0].Status != wire.NavigationResolved || out[0].WorkerID != jobID || out[0].WorkspaceKey == "" || out[0].Incarnation == "" || out[1].Status != wire.NavigationMissing {
		t.Fatalf("worker navigation=%+v", out)
	}
	refs[0].WorkerID = jobID
	copied, err := server.ResolveNavigationWorkspace(t.Context(), owner, sess.ID, p, wire.Message{}, refs[:1])
	testutil.FailErr(t, "resolve links", err)
	if copied[0].Status != wire.NavigationResolved || copied[0].WorkerID != jobID || copied[0].WorkspaceKey == "" {
		t.Fatalf("copied worker destination=%+v", copied)
	}
}

type navCountingBranches struct {
	inner worker.WorkerBranches
	calls atomic.Int32
}

func (c *navCountingBranches) EnsureWorkerBranch(ctx context.Context, jobID string) (*wire.WorkerTask, *worker.BranchLease, worker.BranchEnsureReport, error) {
	c.calls.Add(1)
	return c.inner.EnsureWorkerBranch(ctx, jobID)
}

// placedBranch makes a branch for jobID on a volume of its own, in the on-disk
// shapes the placement registry reads, and returns how to take the volume away.
func placedBranch(t *testing.T, stateRoot, jobID string) (branch string, disconnect func()) {
	t.Helper()
	const id = "away"
	projectKey := enginepaths.ProjectKey(stateRoot)
	folder := filepath.Join(t.TempDir(), enginepaths.WorkerPlacementDirName(os.Getuid(), stateRoot))
	branch = filepath.Join(enginepaths.WorkerBranchesRootUnder(folder), projectKey, jobID)
	testutil.FailErr(t, "make placed branch", os.MkdirAll(branch, 0o700))
	write := func(path string, value any) {
		raw, err := json.Marshal(value)
		testutil.FailErr(t, "encode placement", err)
		testutil.FailErr(t, "write placement", os.WriteFile(path, raw, 0o600))
	}
	write(filepath.Join(folder, "placement.json"), map[string]any{"format_version": 1, "id": id, "state_key": projectKey})
	write(filepath.Join(stateRoot, enginepaths.WorkerPlacementsFileName), workerplacement.Registry{
		FormatVersion: 1,
		Folders:       []workerplacement.Folder{{ID: id, Path: folder, VolumeRoot: filepath.Dir(folder), Kind: workerplacement.KindVolumeRoot}},
		Branches:      map[string]string{workerplacement.BranchKey(projectKey, jobID): id},
	})
	return branch, func() { testutil.FailErr(t, "disconnect the volume", os.RemoveAll(folder)) }
}

// A workspace on a volume that is not connected has no answer yet, so a link
// into it keeps the one it has.
func TestMessageNavigationKeepsLinksIntoAnAbsentVolume(t *testing.T) {
	database := testdbfixture.Open(t, "placed.db")
	primary := t.TempDir()
	queue := worker.NewSQLServices(database, 1).Queue
	srv := contractfixture.NewTestServer(t, func(d *hostapi.Dependencies) {
		d.Core.Database = database
		d.Core.Store = store.NewSQL(database)
		d.Core.Projects = project.NewSQLRegistry(database)
		d.Workflow.Workers = queue
	})
	proj := contractfixture.CreateProjectForTest(t, srv, primary)
	sess := contractfixture.CreateSessionForProject(t, srv, proj.ID)
	jobID, err := queue.EnqueueWithProjectID(t.Context(), proj.ID, wire.WorkerTask{
		AgentType: "implementer",
		Prompt:    "a", Brief: "a", ProjectID: proj.ID, ParentSessionID: sess.ID,
		WorkspacePath: primary,
		Scope:         &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue placed worker", err)
	branch, disconnect := placedBranch(t, db.DataDir(database), jobID)
	testutil.FailErr(t, "placed branch meta", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branch), workspace.JobMeta{
		Roots:            []workspace.JobMetaRoot{{ID: proj.Roots[0].ID, Label: proj.Roots[0].Label, Path: primary, IsPrimary: true}},
		SnapshotComplete: true,
	}))
	workertest.BindBranch(t, database, jobID, branch)
	disconnect()
	p, err := srv.Sources.Workspace.ProjectRegistry.Get(t.Context(), proj.ID)
	testutil.FailErr(t, "get project", err)
	refs := []wire.NavigationReference{
		{ID: "ref-away", Syntax: "link", Mention: "primary.go", ProjectID: proj.ID, RootID: proj.Roots[0].ID, Path: "primary.go", Explicit: true, Status: wire.NavigationPending},
	}
	out, err := srv.Admin.SessionAdmin.Navigation.ResolveNavigationJob(t.Context(), people.Person{ID: sess.OwnerPersonID}, sess.ID, p, jobID, refs)
	if !errors.Is(err, workspace.ErrBranchVolumeUnavailable) || !reflect.DeepEqual(out, refs) {
		t.Fatalf("link into an absent volume = %+v, %v", out, err)
	}
}

func TestMessageNavigationWorkerWorkspaceLifecycleAndZeroRebuilds(t *testing.T) {
	database := testdbfixture.Open(t, "worker_workspace_nav.db")
	primary := t.TempDir()
	branch := workertest.NewBranch(t, database)
	goneBranch := workertest.NewBranch(t, database)
	testutil.FailErr(t, "primary file", os.WriteFile(filepath.Join(primary, "primary.go"), []byte("package primary\n"), 0o600))
	testutil.FailErr(t, "worker file", os.WriteFile(filepath.Join(branch, "worker.go"), []byte("package worker\n"), 0o600))
	testutil.FailErr(t, "gone worker file", os.WriteFile(filepath.Join(goneBranch, "gone.go"), []byte("package gone\n"), 0o600))

	queue := worker.NewSQLServices(database, 1).Queue
	branchCounter := &navCountingBranches{inner: queue.Branches}
	srv := contractfixture.NewTestServer(t, func(d *hostapi.Dependencies) {
		d.Core.Database = database
		d.Core.Store = store.NewSQL(database)
		d.Core.Projects = project.NewSQLRegistry(database)
		d.Workflow.Workers = queue
	})
	workspaces := workerworkspace.New(workerworkspace.Dependencies{
		Database: database,
		Sessions: srv.Admin.SessionAdmin.Navigation.SessionStore,
		Workers:  queue,
		Branches: branchCounter,
		Projects: srv.Sources.Workspace.ProjectRegistry,
	})
	srv.Admin.SessionAdmin.Navigation.WorkerWorkspaces = workspaces
	srv.Admin.SessionAdmin.WorkerWorkspaces.Workspaces = workspaces

	proj := contractfixture.CreateProjectForTest(t, srv, primary)
	rootID := proj.Roots[0].ID
	sess := contractfixture.CreateSessionForProject(t, srv, proj.ID)

	testutil.FailErr(t, "branch meta", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branch), workspace.JobMeta{
		Roots:            []workspace.JobMetaRoot{{ID: rootID, Label: proj.Roots[0].Label, Path: primary, IsPrimary: true}},
		SnapshotComplete: true,
	}))
	testutil.FailErr(t, "gone branch meta", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(goneBranch), workspace.JobMeta{
		Roots:            []workspace.JobMetaRoot{{ID: rootID, Label: proj.Roots[0].Label, Path: primary, IsPrimary: true}},
		SnapshotComplete: true,
	}))

	jobID, err := queue.EnqueueWithProjectID(t.Context(), proj.ID, wire.WorkerTask{
		AgentType: "implementer",
		Prompt:    "w", Brief: "w", ProjectID: proj.ID, ParentSessionID: sess.ID,
		WorkspacePath: primary, WorkspaceRoot: branch,
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue write worker", err)
	workertest.BindBranch(t, database, jobID, branch)
	expectedKey := workeridentity.WorkspaceKey(proj.ID, "", jobID)

	goneJobID, err := queue.EnqueueWithProjectID(t.Context(), proj.ID, wire.WorkerTask{
		AgentType: "implementer",
		Prompt:    "g", Brief: "g", ProjectID: proj.ID, ParentSessionID: sess.ID,
		WorkspacePath: primary, WorkspaceRoot: goneBranch,
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue gone worker", err)
	workertest.BindBranch(t, database, goneJobID, goneBranch)

	sharedJobID, err := queue.EnqueueWithProjectID(t.Context(), proj.ID, wire.WorkerTask{
		AgentType: "repo-researcher",
		Prompt:    "s", Brief: "s", ProjectID: proj.ID, ParentSessionID: sess.ID,
		WorkspacePath: primary,
		Scope:         &wire.TaskScope{Mode: wire.TaskScopeModeRead, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue shared worker", err)

	content := "See [worker](worker.go) and [primary](primary.go)"
	msgID := "nav-worker-msg"
	refs := []wire.NavigationReference{
		{ID: "ref-0", Syntax: "link", Mention: "worker.go", ProjectID: proj.ID, RootID: rootID, Path: "worker.go", Explicit: true, Status: wire.NavigationPending},
		{ID: "ref-1", Syntax: "link", Mention: "primary.go", ProjectID: proj.ID, RootID: rootID, Path: "primary.go", Explicit: true, Status: wire.NavigationPending},
	}
	testutil.FailErr(t, "append message", srv.Admin.SessionAdmin.Transcript.TranscriptStore.AppendMessages(t.Context(), sess.ID, wire.Message{
		ID: msgID, Role: wire.MessageRoleAssistant, Content: content,
		Visibility: wire.MessageVisibilityTranscript, WorkerID: jobID, NavigationRefs: refs,
	}))

	postNav := func(req wire.ResolveMessageNavigationRequest) wire.MessageNavigationResponse {
		t.Helper()
		raw, err := json.Marshal(req)
		testutil.FailErr(t, "marshal nav req", err)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodPost, "/v1/sessions/"+sess.ID+"/navigation", bytes.NewReader(raw)))
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /navigation = %d %s", rec.Code, rec.Body.String())
		}
		var out wire.MessageNavigationResponse
		testutil.FailErr(t, "decode nav resp", json.Unmarshal(rec.Body.Bytes(), &out))
		return out
	}

	hash := store.NavigationContentHash(content)

	// 1. Bulk resolution resolves worker.go strictly through workerworkspace and marks primary-only file missing.
	bulk := postNav(wire.ResolveMessageNavigationRequest{MessageID: msgID, ContentSHA256: hash})
	if len(bulk.References) != 2 {
		t.Fatalf("bulk refs = %+v", bulk.References)
	}
	if bulk.References[0].Status != wire.NavigationResolved ||
		bulk.References[0].WorkspaceKey != expectedKey ||
		bulk.References[0].Incarnation == "" ||
		bulk.References[0].UnavailableReason != "" {
		t.Fatalf("bulk ref-0 = %+v, want resolved with workspace_key=%q and incarnation", bulk.References[0], expectedKey)
	}
	if bulk.References[1].Status != wire.NavigationMissing {
		t.Fatalf("bulk ref-1 (primary-only) = %+v, want missing (no fallback to project trunk)", bulk.References[1])
	}

	checkJobWorkspaceNavigation(t, srv, sess.ID, jobID, sharedJobID, bulk)

	// 2. Evict worker tree with a retained checkpoint (cleared). Single-reference activation
	// revalidates without persisting and reports workspace_cleared with zero rebuilds.
	testutil.FailErr(t, "evict worker tree", workspace.EvictJobTree(t.Context(), branch))
	testutil.FailErr(t, "write cleared checkpoint meta", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branch), workspace.JobMeta{
		Roots:                     []workspace.JobMetaRoot{{ID: rootID, Label: proj.Roots[0].Label, Path: primary, IsPrimary: true}},
		SnapshotComplete:          false,
		LastPublishedCheckpointID: "cp-nav-1",
		CheckpointStoreDir:        t.TempDir(),
	}))

	activated := postNav(wire.ResolveMessageNavigationRequest{MessageID: msgID, ContentSHA256: hash, ReferenceID: "ref-0"})
	if len(activated.References) != 1 ||
		activated.References[0].Status != wire.NavigationUnavailable ||
		activated.References[0].UnavailableReason != wire.NavigationUnavailableReasonWorkspaceCleared ||
		activated.References[0].WorkspaceKey != expectedKey ||
		activated.References[0].Incarnation != "" {
		t.Fatalf("activated ref-0 after eviction = %+v, want unavailable/workspace_cleared", activated.References)
	}

	// Stored bulk status must remain untouched by single-reference activation.
	storedMsg, err := srv.Admin.SessionAdmin.Transcript.TranscriptStore.GetMessage(t.Context(), sess.ID, msgID)
	testutil.FailErr(t, "get stored message", err)
	if storedMsg.NavigationRefs[0].Status != wire.NavigationResolved {
		t.Fatalf("single-reference activation mutated persisted status: got %q, want resolved", storedMsg.NavigationRefs[0].Status)
	}

	// 3. Evicted unrecoverable workspace reports workspace_gone without falling back to project.
	testutil.FailErr(t, "evict gone tree", workspace.EvictJobTree(t.Context(), goneBranch))
	p, err := srv.Sources.Workspace.ProjectRegistry.Get(t.Context(), proj.ID)
	testutil.FailErr(t, "get project", err)
	owner := people.Person{ID: sess.OwnerPersonID}
	goneOut, err := srv.Admin.SessionAdmin.Navigation.ResolveNavigationJob(t.Context(), owner, sess.ID, p, goneJobID, []wire.NavigationReference{
		{ID: "ref-gone", Syntax: "link", Mention: "primary.go", ProjectID: proj.ID, RootID: rootID, Path: "primary.go", Explicit: true, Status: wire.NavigationPending},
	})
	testutil.FailErr(t, "resolve worker link", err)
	if len(goneOut) != 1 || goneOut[0].Status != wire.NavigationUnavailable || goneOut[0].UnavailableReason != wire.NavigationUnavailableReasonWorkspaceGone {
		t.Fatalf("gone worker navigation = %+v, want unavailable/workspace_gone", goneOut)
	}

	// 4. Shared-scope worker resolves against the project trunk with no worker_id or workspace_key.
	sharedOut, err := srv.Admin.SessionAdmin.Navigation.ResolveNavigationJob(t.Context(), owner, sess.ID, p, sharedJobID, []wire.NavigationReference{
		{ID: "ref-shared", Syntax: "link", Mention: "primary.go", ProjectID: proj.ID, RootID: rootID, Path: "primary.go", Explicit: true, Status: wire.NavigationPending},
	})
	testutil.FailErr(t, "resolve worker link", err)
	if len(sharedOut) != 1 || sharedOut[0].Status != wire.NavigationResolved || sharedOut[0].WorkerID != "" || sharedOut[0].WorkspaceKey != "" {
		t.Fatalf("shared worker navigation = %+v, want resolved against project trunk", sharedOut)
	}

	// 5. Zero rebuilds throughout navigation resolution and link activation.
	if got := branchCounter.calls.Load(); got != 0 {
		t.Fatalf("navigation called EnsureWorkerBranch %d times, want 0", got)
	}
}

func checkJobWorkspaceNavigation(t *testing.T, srv http.Handler, sessionID, jobID, sharedJobID string, bulk wire.MessageNavigationResponse) {
	t.Helper()
	getJobWorkspace := func(job string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/sessions/"+sessionID+"/workers/"+job+"/workspace", nil))
		return rec
	}
	jobRec := getJobWorkspace(jobID)
	var jobWorkspace wire.WorkerWorkspaceDescriptor
	if jobRec.Code != http.StatusOK || json.Unmarshal(jobRec.Body.Bytes(), &jobWorkspace) != nil ||
		jobWorkspace.WorkspaceKey != bulk.References[0].WorkspaceKey || jobWorkspace.Incarnation != bulk.References[0].Incarnation {
		t.Fatalf("GET job workspace = %d %s, want the navigation key %q and incarnation %q", jobRec.Code, jobRec.Body.String(), bulk.References[0].WorkspaceKey, bulk.References[0].Incarnation)
	}
	for _, job := range []string{sharedJobID, uuid.NewString()} {
		rec := getJobWorkspace(job)
		var apiErr wire.ErrorResponse
		if rec.Code != http.StatusNotFound || json.Unmarshal(rec.Body.Bytes(), &apiErr) != nil || apiErr.Code != wire.ApiErrorCodeWorkerWorkspaceNotFound {
			t.Fatalf("GET job workspace for %s = %d %s, want worker_workspace_not_found", job, rec.Code, rec.Body.String())
		}
	}
	if rec := getJobWorkspace("not-a-uuid"); rec.Code != http.StatusBadRequest {
		t.Fatalf("GET job workspace with a malformed job = %d, want 400", rec.Code)
	}
}
