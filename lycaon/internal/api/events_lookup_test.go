package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/project"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type stubEventsProjectRegistry struct {
	project.Registry
	get func(ctx context.Context, id string) (*project.Project, error)
}

func (r stubEventsProjectRegistry) Get(ctx context.Context, id string) (*project.Project, error) {
	return r.get(ctx, id)
}

func TestHandleEventsDistinguishesUnknownProjectFromReadFailure(t *testing.T) {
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

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			activity := &Activity{
				projectRegistry: stubEventsProjectRegistry{
					get: func(context.Context, string) (*project.Project, error) {
						return nil, tc.err
					},
				},
				responses: &httpio.Responder{Logger: slog.New(slog.DiscardHandler)},
			}
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/v1/events?project_id=proj-1", nil)
			activity.handleEvents(rec, req)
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
