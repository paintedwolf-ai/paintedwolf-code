package extensionadmin

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/commandinvoke"
	"github.com/lycaon/lycaon/internal/contribution"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/submissions"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type failingProjectLookup struct {
	project.Registry
	err error
}

func (f failingProjectLookup) Get(context.Context, string) (*project.Project, error) {
	return nil, f.err
}

func TestInvokeSessionCommandDistinguishesUnknownProjectFromReadFailure(t *testing.T) {
	commandID := contribution.ID{Provider: "acme/reviewer", Name: "go-home"}
	chat := &wire.Session{ID: "chat-a", ProjectID: "proj-1", WorkspacePath: t.TempDir()}
	reqBody := wire.CommandInvokeRequest{OperationID: uuid.NewString(), FrameRevision: "frame-1"}
	data, err := json.Marshal(reqBody)
	testutil.FailErr(t, "encode request", err)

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
			receipts := &memoryReceipts{receipts: map[string]commandinvoke.Receipt{}}
			s := &Execution{
				responses: &httpio.Responder{Logger: slog.New(slog.DiscardHandler)},
				Projects:  failingProjectLookup{err: tc.err},
				Store:     knownSessions{chat.ID: chat},
				Sessions:  &session.Host{Submissions: &submissions.Service{}},
				Runtime:   ContributionRuntime{Receipts: receipts},
			}
			r := httptest.NewRequest(http.MethodPost, "/invoke", strings.NewReader(string(data)))
			r.Header.Set("Content-Type", "application/json")
			routeCtx := chi.NewRouteContext()
			routeCtx.URLParams.Add("id", chat.ID)
			routeCtx.URLParams.Add("command_id", url.PathEscape(commandID.String()))
			rec := httptest.NewRecorder()
			s.HandleInvokeSessionCommand(rec, r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, routeCtx)))

			var out wire.ErrorResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("decode error response: %v (body=%s)", err, rec.Body.String())
			}
			if rec.Code != tc.wantStatus || out.Code != tc.wantCode {
				t.Fatalf("status=%d code=%s, want status=%d code=%s", rec.Code, out.Code, tc.wantStatus, tc.wantCode)
			}
			if loads, saves := receipts.counts(); loads != 0 || saves != 0 {
				t.Fatalf("failed project lookup touched receipts: loads=%d saves=%d", loads, saves)
			}
		})
	}
}
