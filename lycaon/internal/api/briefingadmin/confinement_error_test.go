package briefingadmin

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/linuxsandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/usernotice"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestFileBriefingResolveMapsConfinementRefusal(t *testing.T) {
	notices, err := usernotice.LoadEffective("", "")
	testutil.FailErr(t, "load notices", err)
	handler := &Handler{
		responses: &httpio.Responder{
			Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
			Notices: notices,
		},
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/projects/p/source/file-briefings", nil)
	cause := fmt.Errorf("document core confinement: %w: %w", confine.ErrNotConfined, &linuxsandbox.Unavailability{
		Code:   linuxsandbox.UnavailableLandlock,
		Remedy: linuxsandbox.RemedyUpgradeKernel,
	})
	handler.writeResolveError(rec, req, cause)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d body=%s", rec.Code, http.StatusServiceUnavailable, rec.Body.String())
	}
	var body wire.ErrorResponse
	testutil.FailErr(t, "decode error", json.Unmarshal(rec.Body.Bytes(), &body))
	if body.Code != wire.ApiErrorCodeConfinementUnavailable {
		t.Fatalf("code = %q, want %q", body.Code, wire.ApiErrorCodeConfinementUnavailable)
	}
	if body.Details["reason"] != linuxsandbox.UnavailableLandlock {
		t.Fatalf("details.reason = %v, want %q", body.Details["reason"], linuxsandbox.UnavailableLandlock)
	}
}
