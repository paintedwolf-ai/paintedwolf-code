package workflowadmin_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type stubWorkflowProjects struct {
	project.Registry
	get func(ctx context.Context, id string) (*project.Project, error)
}

func (r stubWorkflowProjects) Get(ctx context.Context, id string) (*project.Project, error) {
	return r.get(ctx, id)
}

func TestWorkflowAndBlueprintDoorsDistinguishUnknownProjectFromReadFailure(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   wire.ApiErrorCode
	}{
		{
			name:       "unknown project",
			err:        project.ErrNotFound,
			wantStatus: http.StatusNotFound,
			wantCode:   wire.ApiErrorCodeProjectNotFound,
		},
		{
			name:       "read failure",
			err:        errors.New("database is locked"),
			wantStatus: http.StatusInternalServerError,
			wantCode:   wire.ApiErrorCodeInternalError,
		},
	}

	doors := []struct {
		name    string
		request func(projectID, blueprintID string) *http.Request
	}{
		{
			name: "HandleListWorkflows",
			request: func(projectID, _ string) *http.Request {
				return httptest.NewRequest(http.MethodGet, "/v1/workflows?project_id="+projectID, nil)
			},
		},
		{
			name: "HandleListBlueprints",
			request: func(projectID, _ string) *http.Request {
				return httptest.NewRequest(http.MethodGet, "/v1/projects/"+projectID+"/blueprints", nil)
			},
		},
		{
			name: "HandleGetBlueprint",
			request: func(projectID, blueprintID string) *http.Request {
				return httptest.NewRequest(http.MethodGet, "/v1/projects/"+projectID+"/blueprints/"+blueprintID, nil)
			},
		},
		{
			name: "HandleApproveBlueprint",
			request: func(projectID, blueprintID string) *http.Request {
				req := httptest.NewRequest(http.MethodPost, "/v1/projects/"+projectID+"/blueprints/"+blueprintID+"/approve", strings.NewReader(`{}`))
				req.Header.Set("Content-Type", "application/json")
				return req
			},
		},
		{
			name: "HandleLaunchBlueprint",
			request: func(projectID, blueprintID string) *http.Request {
				req := httptest.NewRequest(http.MethodPost, "/v1/projects/"+projectID+"/blueprints/"+blueprintID+"/launch", strings.NewReader(`{}`))
				req.Header.Set("Content-Type", "application/json")
				return req
			},
		},
	}

	for _, door := range doors {
		for _, tc := range cases {
			t.Run(door.name+"/"+tc.name, func(t *testing.T) {
				f := newRoutesFixture(t, nil)
				reg := stubWorkflowProjects{
					Registry: f.handler.RunControl.Projects,
					get: func(context.Context, string) (*project.Project, error) {
						return nil, tc.err
					},
				}
				f.handler.RunControl.Projects = reg
				f.handler.BlueprintRoutes.Projects = reg
				router := workflowRouter(f.handler)
				router.Get("/v1/projects/{id}/blueprints/{blueprint_id}", f.handler.BlueprintRoutes.HandleGetBlueprint)

				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, door.request(f.project.ID, "bp-1"))
				var out wire.ErrorResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
					t.Fatalf("decode error response: %v (body=%s)", err, rec.Body.String())
				}
				if rec.Code != tc.wantStatus || out.Code != tc.wantCode {
					t.Fatalf("status=%d code=%s, want status=%d code=%s", rec.Code, out.Code, tc.wantStatus, tc.wantCode)
				}
			})
		}
	}
}

func TestBlueprintReadAndApproveDoNotSilentlyDropSecondProjectLookup(t *testing.T) {
	f := newRoutesFixture(t, nil)
	bp, err := f.blueprints.Create(t.Context(), f.project.ID, "Plan", ".paintedwolf/blueprints/plan.md", "", "")
	testutil.FailErr(t, "create blueprint", err)

	base := f.handler.BlueprintRoutes.Projects

	t.Run("HandleListBlueprints", func(t *testing.T) {
		var calls atomic.Int32
		f.handler.BlueprintRoutes.Projects = stubWorkflowProjects{
			Registry: base,
			get: func(ctx context.Context, id string) (*project.Project, error) {
				if calls.Add(1) > 1 {
					return nil, errors.New("database is locked")
				}
				return base.Get(ctx, id)
			},
		}
		router := workflowRouter(f.handler)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/projects/"+f.project.ID+"/blueprints", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("list blueprints status=%d body=%s", rec.Code, rec.Body.String())
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("list blueprints looked up project %d times, want 1", got)
		}
	})

	t.Run("HandleGetBlueprint", func(t *testing.T) {
		var calls atomic.Int32
		f.handler.BlueprintRoutes.Projects = stubWorkflowProjects{
			Registry: base,
			get: func(ctx context.Context, id string) (*project.Project, error) {
				if calls.Add(1) > 1 {
					return nil, errors.New("database is locked")
				}
				return base.Get(ctx, id)
			},
		}
		router := workflowRouter(f.handler)
		router.Get("/v1/projects/{id}/blueprints/{blueprint_id}", f.handler.BlueprintRoutes.HandleGetBlueprint)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/projects/"+f.project.ID+"/blueprints/"+bp.ID, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("get blueprint status=%d body=%s", rec.Code, rec.Body.String())
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("get blueprint looked up project %d times, want 1", got)
		}
	})

	t.Run("HandleApproveBlueprint", func(t *testing.T) {
		var calls atomic.Int32
		f.handler.BlueprintRoutes.Projects = stubWorkflowProjects{
			Registry: base,
			get: func(ctx context.Context, id string) (*project.Project, error) {
				if calls.Add(1) > 1 {
					return nil, errors.New("database is locked")
				}
				return base.Get(ctx, id)
			},
		}
		router := workflowRouter(f.handler)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/projects/"+f.project.ID+"/blueprints/"+bp.ID+"/approve", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(rec, req)
		if got := calls.Load(); got != 1 {
			t.Fatalf("approve blueprint looked up project %d times, want 1", got)
		}
	})
}
