//go:build darwin || linux

package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/mcp"
	"github.com/lycaon/lycaon/internal/projectroot"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// The outside namespace is relative to the filesystem root. Reading and saving
// a file through it must not widen what a chat or its workers may write.
func TestOutsideFileAccessLeavesWriteRootsUnchanged(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the full app graph with shipped config")
	testutil.RequireConfinement(t, confine.Available())
	admissiontest.Enable(t)
	t.Setenv("LYCAON_BYPASS_APPROVALS", "0")
	t.Setenv("LYCAON_SANDBOX", "on")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "py-api-reopen-token")
	app, err := Build(t.Context(), testBuildConfig(t, configlayout.FindModuleRoot()))
	testutil.FailErr(t, "build the app", err)
	t.Cleanup(func() { _ = app.Close() })
	server := httptest.NewServer(app.Server)
	t.Cleanup(server.Close)

	project := mustCreateProjectHTTP(t, server.URL, t.TempDir())
	chat := mustCreateBuildSessionHTTP(t, server.URL, project.ID)
	manager := app.Sessions.Manager
	type session struct {
		ctx context.Context
		*wire.Session
	}
	sessions := map[string]session{"chat": {t.Context(), &chat}}
	for name, mode := range map[string]wire.TaskScopeMode{"reading worker": wire.TaskScopeModeRead, "writing worker": wire.TaskScopeModeWrite} {
		child, err := sessionstore.NewSQL(app.DB).Sessions.CreateChild(t.Context(), &chat, wire.SpawnChildRequest{AgentType: "implementer", Prompt: "edit"})
		testutil.FailErr(t, "create the "+name, err)
		job, err := app.Workers.Queue.Enqueue(t.Context(), wire.WorkerTask{
			AgentType: "implementer", Prompt: "edit", Brief: "edit", ProjectID: project.ID,
			ParentSessionID: chat.ID, ChildSessionID: child.ID,
			WorkspacePath: project.Roots[0].Path, Scope: &wire.TaskScope{Mode: mode, Paths: []string{"."}},
		})
		testutil.FailErr(t, "enqueue the "+name, err)
		_, err = app.Workers.Queue.ClaimNext(t.Context(), worker.ClaimRequest{
			ProjectID: project.ID, ClaimedBy: name, ExecutionTarget: wire.ExecutionTargetLocal,
		})
		testutil.FailErr(t, "claim the "+name, err)
		sessions[name] = session{workercontext.WithJob(t.Context(), job), child}
	}

	folder, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve the outside folder", err)
	file := filepath.Join(folder, "notes.txt")
	attached := fspath.CanonicalPath(project.Roots[0].Path)
	writeRoots := func(when string) map[string][]string {
		t.Helper()
		roots := map[string][]string{}
		for name, s := range sessions {
			tctx, err := manager.ToolContext.Build(s.ctx, s.Session, "implement", inject.Machine{})
			testutil.FailErr(t, when+": build the context of the "+name, err)
			tctx, err = manager.Workers.Workspaces.Enrich(s.ctx, s.Session, tctx)
			testutil.FailErr(t, when+": bind the workspace of the "+name, err)
			if tctx.Source.OutsideRoot.Path != projectroot.OutsidePath {
				t.Fatalf("%s: the %s has no outside namespace", when, name)
			}
			// Tools, terminals and Git launch through one request.
			launch, refused := tools.ConfineRequestForSpawn(s.ctx, tctx, nil)
			if refused != nil {
				t.Fatalf("%s: the %s may not launch: %v", when, name, refused)
			}
			own := attached
			if name == "writing worker" {
				if tctx.Source.WorkerBranchRoot == "" {
					t.Fatalf("%s: the %s has no branch", when, name)
				}
				own = fspath.CanonicalPath(tctx.Source.WorkerBranchRoot)
			}
			for use, tc := range map[string]struct {
				request confine.Request
				build   func(confine.Request) (*confine.Confinement, bool)
				want    string
			}{
				"launch":     {launch, confine.DefaultConfinement, own},
				"browser":    {confine.Request{Roots: []string{tctx.ActiveRootPath()}}, confine.BrowserConfinement, own},
				"MCP server": {confine.Request{Roots: mcp.ScopeFromToolContext(tctx).Roots}, confine.DefaultConfinement, own},
			} {
				box, _ := tc.build(tc.request)
				if box == nil {
					t.Fatalf("%s: the %s of the %s has no confinement", when, use, name)
				}
				given := slices.Concat(box.Roots, box.GrantedWriteRoots)
				for i, root := range given {
					given[i] = fspath.CanonicalPath(root)
					if confine.PathAtOrUnder(file, given[i]) {
						t.Errorf("%s: the %s of the %s may write the outside file through %s", when, use, name, root)
					}
				}
				if !launch.ReadOnlyProject && !slices.Contains(given, tc.want) {
					t.Errorf("%s: the %s of the %s may write %v, want its own folder %s", when, use, name, given, tc.want)
				}
				roots[name+", "+use] = given
			}
		}
		return roots
	}
	before := writeRoots("before the outside file is opened")

	testutil.FailErr(t, "write the outside file", os.WriteFile(file, []byte("first\n"), 0o600))
	base := server.URL + "/v1/projects/" + project.ID
	opened := requestJSON[wire.OpenedOutsideFile](t, http.MethodPost, base+"/source/outside-files", wire.OpenOutsideFileRequest{SessionID: chat.ID, Path: file})
	source := requestJSON[wire.ProjectSourceReadResponse](t, http.MethodGet, base+"/source?file_id="+url.QueryEscape(opened.FileID), nil)
	if source.Content != "first\n" {
		t.Fatalf("outside file reads %q", source.Content)
	}
	document := requestJSON[wire.EditorDocument](t, http.MethodPost, base+"/editor-documents", wire.OpenEditorDocumentRequest{FileID: opened.FileID, ClientID: "window"})
	checks := map[string]map[string][]string{"while the outside file is open": writeRoots("while the outside file is open")}
	address := base + "/editor-documents/" + document.ID
	document = requestJSON[wire.EditorDocument](t, http.MethodPut, address, wire.ReplaceEditorDocumentRequest{
		SessionID: &chat.ID, OperationID: uuid.NewString(), ClientID: "window", ExpectedRevision: document.Revision, Content: "second\n", EOL: "lf",
	})
	requestJSON[wire.EditorDocument](t, http.MethodPost, address+"/save", wire.SaveEditorDocumentRequest{
		SessionID: chat.ID, OperationID: uuid.NewString(), ClientID: "window", ExpectedRevision: document.Revision,
	})
	saved, err := os.ReadFile(file)
	testutil.FailErr(t, "read the saved outside file", err)
	if string(saved) != "second\n" {
		t.Fatalf("outside file holds %q after the save", saved)
	}
	checks["after the outside file is saved"] = writeRoots("after the outside file is saved")

	for when, roots := range checks {
		for name, want := range before {
			if !slices.Equal(roots[name], want) {
				t.Errorf("%s, %s may write %v, want %v", when, name, roots[name], want)
			}
		}
	}
}

func requestJSON[T any](t *testing.T, method, address string, body any) T {
	t.Helper()
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		testutil.FailErr(t, "encode the request", err)
	}
	status, raw := doAuthedHTTP(t, method, address, payload)
	if status < 200 || status > 299 {
		t.Fatalf("%s %s: status %d: %s", method, address, status, raw)
	}
	var out T
	testutil.FailErr(t, "decode the response", json.Unmarshal(raw, &out))
	return out
}
