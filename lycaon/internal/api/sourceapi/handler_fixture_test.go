package sourceapi

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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

func newSourceHandlerFixture(t *testing.T, opts ...func(*Deps)) *Handler {
	sessionFixture := storetest.New(t)

	t.Helper()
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
	t.Cleanup(func() {
		group.Stop()
		handler.Watch.Stop(t.Context())
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		group.Wait(ctx)
		testutil.FailErr(t, "drain source watches", handler.Watch.Wait(ctx))
		if handler.Workspace.ProjectRegistry != nil {
			projects, err := handler.Workspace.ProjectRegistry.List(ctx)
			testutil.FailErr(t, "list projects for source release", err)
			for i := range projects {
				for _, root := range projects[i].Roots {
					if path := strings.TrimSpace(root.Path); path != "" {
						testutil.FailErr(t, "release catalog root "+path, sourcecatalog.Process().Trees.ReleaseTreeRoot(ctx, path))
					}
				}
			}
		}
		testutil.FailErr(t, "drain source background", ctx.Err())
	})
	return &handler
}
