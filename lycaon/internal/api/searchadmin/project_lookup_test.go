package searchadmin

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/project"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type stubSearchProjects struct {
	project.Registry
	get func(ctx context.Context, id string) (*project.Project, error)
}

func (r stubSearchProjects) Get(ctx context.Context, id string) (*project.Project, error) {
	return r.get(ctx, id)
}

func TestSearchDoorsDistinguishUnknownProjectFromReadFailure(t *testing.T) {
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
		name   string
		invoke func(h *Handler, w http.ResponseWriter)
	}{
		{
			name: "HandleSearch",
			invoke: func(h *Handler, w http.ResponseWriter) {
				body := `{"query":"needle","origin_project_id":"proj-1"}`
				req := httptest.NewRequest(http.MethodPost, "/v1/search", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				h.HandleSearch(w, req)
			},
		},
		{
			name: "HandleExportSearchResults",
			invoke: func(h *Handler, w http.ResponseWriter) {
				body := `{"query":"needle","format":"jsonl","origin_project_id":"proj-1"}`
				req := httptest.NewRequest(http.MethodPost, "/v1/search/export", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				h.HandleExportSearchResults(w, req)
			},
		},
		{
			name: "HandleApplySearchReplacement",
			invoke: func(h *Handler, w http.ResponseWriter) {
				body, _ := json.Marshal(wire.SearchReplaceApplyRequest{
					Query:           "needle",
					OperationID:     uuid.NewString(),
					OriginProjectID: "proj-1",
					Replacement:     "replacement",
				})
				req := httptest.NewRequest(http.MethodPost, "/v1/search/replace/apply", strings.NewReader(string(body)))
				req.Header.Set("Content-Type", "application/json")
				h.HandleApplySearchReplacement(w, req)
			},
		},
	}

	for _, door := range doors {
		for _, tc := range cases {
			t.Run(door.name+"/"+tc.name, func(t *testing.T) {
				h := New(&httpio.Responder{Logger: slog.New(slog.DiscardHandler)}, Dependencies{
					Projects: stubSearchProjects{
						get: func(context.Context, string) (*project.Project, error) {
							return nil, tc.err
						},
					},
				})
				rec := httptest.NewRecorder()
				door.invoke(&h, rec)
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
