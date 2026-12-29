package sessionadmin

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/session/chats"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/usernotice"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestHandleDeleteSessionRejectsInvalidAdmissionQueryParameters(t *testing.T) {
	cfg, err := usernotice.LoadNoticeDir(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "host", "user-notices"))
	testutil.FailErr(t, "load user notices", err)
	lifecycle := &Lifecycle{responses: &httpio.Responder{Notices: usernotice.NewCatalog(cfg)}}

	cases := []struct {
		name  string
		query string
	}{
		{"unsupported mode", "?background_admission=unknown"},
		{"expected without mode", "?expected_background_processes=p1"},
		{"expected with uncertain", "?background_admission=uncertain&expected_background_processes=p1"},
		{"blank expected handle", "?background_admission=reviewed&expected_background_processes=%20"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodDelete, "/v1/sessions/sess-1"+tc.query, nil)
			lifecycle.HandleDeleteSession(rec, req)
			assertSessionRefusal(t, rec, wire.ApiErrorCodeInvalidRequest)
		})
	}

	// Verify domain refusal mapping and user notice resolution for session_background_changed.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/v1/sessions/sess-1", nil)
	lifecycle.writeSessionLifecycleError(rec, req, fmt.Errorf("delete: %w", chats.ErrSessionBackgroundChanged))
	assertSessionRefusal(t, rec, wire.ApiErrorCodeSessionBackgroundChanged)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusConflict)
	}

	recInvalid := httptest.NewRecorder()
	lifecycle.writeSessionLifecycleError(recInvalid, req, fmt.Errorf("delete: %w", chats.ErrInvalidDeleteAdmission))
	assertSessionRefusal(t, recInvalid, wire.ApiErrorCodeInvalidRequest)
}
