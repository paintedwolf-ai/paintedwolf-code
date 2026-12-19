package sourceapi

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

func TestSourceErrorsMapConfinementRefusal(t *testing.T) {
	notices, err := usernotice.LoadEffective("", "")
	testutil.FailErr(t, "load notices", err)
	workspace := &Workspace{
		responses: &httpio.Responder{
			Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
			Notices: notices,
		},
	}
	cause := fmt.Errorf("document core confinement: %w: %w", confine.ErrNotConfined, &linuxsandbox.Unavailability{
		Code:    linuxsandbox.UnavailableUserNamespacesAppArmor,
		Remedy:  linuxsandbox.RemedyInstallPackage,
		Profile: linuxsandbox.AppArmorProfile,
	})

	for _, tc := range []struct {
		name  string
		write func(http.ResponseWriter, *http.Request, error)
	}{
		{"write", workspace.WriteProjectSourceError},
		{"read", workspace.writeSourceReadError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/v1/projects/p/source", nil)
			tc.write(rec, req, cause)
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want %d body=%s", rec.Code, http.StatusServiceUnavailable, rec.Body.String())
			}
			var body wire.ErrorResponse
			testutil.FailErr(t, "decode error", json.Unmarshal(rec.Body.Bytes(), &body))
			if body.Code != wire.ApiErrorCodeConfinementUnavailable {
				t.Fatalf("code = %q, want %q", body.Code, wire.ApiErrorCodeConfinementUnavailable)
			}
			if body.Details["reason"] != linuxsandbox.UnavailableUserNamespacesAppArmor {
				t.Fatalf("details.reason = %v, want %q", body.Details["reason"], linuxsandbox.UnavailableUserNamespacesAppArmor)
			}
		})
	}
}
