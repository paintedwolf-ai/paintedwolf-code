package promptadmin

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

func TestWriteAttachmentErrorMapsConfinementRefusal(t *testing.T) {
	notices, err := usernotice.LoadEffective("", "")
	testutil.FailErr(t, "load notices", err)
	submission := &Submission{
		responses: &httpio.Responder{
			Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
			Notices: notices,
		},
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/projects/p/attachments", nil)
	cause := fmt.Errorf("managed browser launch: %w: %w", confine.ErrNotConfined, &linuxsandbox.Unavailability{
		Code:    linuxsandbox.UnavailableUserNamespacesAppArmor,
		Remedy:  linuxsandbox.RemedyInstallPackage,
		Profile: linuxsandbox.AppArmorProfile,
	})
	submission.WriteAttachmentError(rec, req, cause)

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
}
