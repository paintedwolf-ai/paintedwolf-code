package requestscope

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/project"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type stubProjectRegistry struct {
	project.Registry
	get func(ctx context.Context, id string) (*project.Project, error)
}

func (r stubProjectRegistry) Get(ctx context.Context, id string) (*project.Project, error) {
	return r.get(ctx, id)
}

func TestProjectLookupMapsUnknownTo404AndReadFailureTo500(t *testing.T) {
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
		name string
		call func(reg project.Registry, resp *httpio.Responder, w http.ResponseWriter, r *http.Request) bool
	}{
		{
			name: "ProjectByID",
			call: func(reg project.Registry, resp *httpio.Responder, w http.ResponseWriter, r *http.Request) bool {
				_, ok := ProjectByID(reg, resp, w, r, "proj-1")
				return ok
			},
		},
		{
			name: "ProjectByURLID",
			call: func(reg project.Registry, resp *httpio.Responder, w http.ResponseWriter, r *http.Request) bool {
				routeCtx := chi.NewRouteContext()
				routeCtx.URLParams.Add("id", "proj-1")
				_, ok := ProjectByURLID(reg, resp, w, r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, routeCtx)))
				return ok
			},
		},
		{
			name: "ProjectIDQuery",
			call: func(reg project.Registry, resp *httpio.Responder, w http.ResponseWriter, r *http.Request) bool {
				_, _, ok := ProjectIDQuery(reg, resp, w, r)
				return ok
			},
		},
	}

	resp := &httpio.Responder{Logger: slog.New(slog.DiscardHandler)}
	for _, door := range doors {
		for _, tc := range cases {
			t.Run(door.name+"/"+tc.name, func(t *testing.T) {
				reg := stubProjectRegistry{
					get: func(context.Context, string) (*project.Project, error) {
						return nil, tc.err
					},
				}
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "/v1/projects?project_id=proj-1", nil)
				if door.call(reg, resp, rec, req) {
					t.Fatalf("expected lookup failure, got ok")
				}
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
