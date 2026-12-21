package sourceapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/gitadmin"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/taskgroup"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/apitestdeps"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func callSourceViewHandler(t *testing.T, handler http.HandlerFunc, projectID, viewID string, body any) *httptest.ResponseRecorder {
	t.Helper()
	return callSourceViewHandlerAs(t, people.WithCaller(t.Context(), testutil.HostOwner()), handler, projectID, viewID, body)
}

func callSourceViewHandlerAs(t *testing.T, ctx context.Context, handler http.HandlerFunc, projectID, viewID string, body any) *httptest.ResponseRecorder {
	t.Helper()
	encoded, err := json.Marshal(body)
	testutil.FailErr(t, "encode source view request", err)
	request := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(encoded))
	request.Header.Set("Content-Type", "application/json")
	route := chi.NewRouteContext()
	route.URLParams.Add("id", projectID)
	route.URLParams.Add("view_id", viewID)
	ctx = context.WithValue(ctx, chi.RouteCtxKey, route)
	response := httptest.NewRecorder()
	handler(response, request.WithContext(ctx))
	return response
}

func readSourceViewResponse(t *testing.T, response *httptest.ResponseRecorder, status int) wire.SourceView {
	t.Helper()
	if response.Code != status {
		t.Fatalf("source view status=%d body=%s", response.Code, response.Body.String())
	}
	var view wire.SourceView
	testutil.FailErr(t, "decode source view", json.Unmarshal(response.Body.Bytes(), &view))
	return view
}

type sourceFixtureRoots struct {
	mu      sync.Mutex
	baseDir string
	nextDir int
	paths   []string
	seen    map[string]struct{}
}

var (
	fixtureRootsMu sync.Mutex
	fixtureRoots   = map[*Handler]*sourceFixtureRoots{}
)

func fixtureTempDir(t *testing.T, server *Handler) string {
	t.Helper()
	fixtureRootsMu.Lock()
	state := fixtureRoots[server]
	fixtureRootsMu.Unlock()
	if state == nil {
		return t.TempDir()
	}
	state.mu.Lock()
	state.nextDir++
	dir := filepath.Join(state.baseDir, fmt.Sprintf("root-%d", state.nextDir))
	state.mu.Unlock()
	testutil.FailErr(t, "create fixture root dir", os.Mkdir(dir, 0o750))
	trackFixtureRoot(server, dir)
	return dir
}

func trackFixtureRoot(server *Handler, paths ...string) {
	fixtureRootsMu.Lock()
	state := fixtureRoots[server]
	fixtureRootsMu.Unlock()
	if state == nil {
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	for _, raw := range paths {
		for _, candidate := range resolvedFixturePaths(raw) {
			if _, ok := state.seen[candidate]; ok {
				continue
			}
			state.seen[candidate] = struct{}{}
			state.paths = append(state.paths, candidate)
		}
	}
}

func resolvedFixturePaths(raw string) []string {
	clean := filepath.Clean(strings.TrimSpace(raw))
	if clean == "" || clean == "." {
		return nil
	}
	out := []string{clean}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		resolved = filepath.Clean(strings.TrimSpace(resolved))
		if resolved != "" && resolved != clean {
			out = append(out, resolved)
		}
	}
	return out
}

func newSourceHandlerFixture(t *testing.T, opts ...func(*Deps)) *Handler {
	t.Helper()
	// Allocate the fixture root directory before registering handler teardown so
	// LIFO cleanup stops/joins producers and releases catalog roots before removal.
	fixtureBaseDir := t.TempDir()
	sessionFixture := storetest.New(t)

	group := &taskgroup.Group{}
	deps := Deps{

		SessionStore: sessionFixture,
		Git:          &gitadmin.Handler{},
	}
	for _, opt := range opts {
		opt(&deps)
	}
	required := apitestdeps.Deps{
		Store: deps.SessionStore, Projects: deps.ProjectRegistry, EditorDocuments: deps.EditorDocuments,
		FileBriefings: deps.Briefings.Files, ManagedSecrets: deps.ManagedSecrets, MutationGate: deps.MutationGate,
		SourceLedger: deps.SourceLedger, SourceMutations: deps.SourceMutations, FileOperations: deps.FileOperations,
		Workers: deps.Workers,
	}
	apitestdeps.Fill(t, &required)
	deps.ProjectRegistry = required.Projects
	deps.EditorDocuments, deps.Briefings.Files, deps.ManagedSecrets = required.EditorDocuments, required.FileBriefings, required.ManagedSecrets
	deps.MutationGate, deps.SourceLedger = required.MutationGate, required.SourceLedger
	deps.SourceMutations, deps.FileOperations = required.SourceMutations, required.FileOperations
	deps.Workers = required.Workers
	if deps.Branches == nil {
		deps.Branches = required.Branches
	}
	handler := New(&httpio.Responder{Logger: slog.Default()}, group, Operations{}, deps)
	rootsState := &sourceFixtureRoots{baseDir: fixtureBaseDir, seen: map[string]struct{}{}}
	fixtureRootsMu.Lock()
	fixtureRoots[&handler] = rootsState
	fixtureRootsMu.Unlock()
	t.Cleanup(func() {
		defer func() {
			fixtureRootsMu.Lock()
			delete(fixtureRoots, &handler)
			fixtureRootsMu.Unlock()
		}()
		ctx := context.Background()
		if deadline, ok := testutil.WaitDeadline(t); ok {
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, deadline)
			defer cancel()
		}
		group.Stop()
		handler.Watch.Stop(ctx)
		group.Wait(ctx)
		testutil.FailErr(t, "drain source watches", handler.Watch.Wait(ctx))
		testutil.FailErr(t, "drain source background", ctx.Err())
		if handler.Workspace.ProjectRegistry != nil {
			projects, err := handler.Workspace.ProjectRegistry.List(ctx)
			testutil.FailErr(t, "list projects for source release", err)
			for i := range projects {
				for _, root := range projects[i].Roots {
					trackFixtureRoot(&handler, root.Path)
				}
			}
		}
		rootsState.mu.Lock()
		paths := append([]string(nil), rootsState.paths...)
		rootsState.mu.Unlock()
		for _, path := range paths {
			testutil.FailErr(t, "release catalog root "+path, sourcecatalog.Process().Trees.ReleaseTreeRoot(ctx, path))
		}
	})
	return &handler
}
