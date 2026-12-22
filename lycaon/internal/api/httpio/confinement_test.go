package httpio

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/linuxsandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/usernotice"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func loadTestNotices(t *testing.T) *usernotice.Catalog {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test file")
	}
	dir := filepath.Join(filepath.Dir(file), "..", "..", "..", "config", "packs", "painted-wolf", "platform", "host", "user-notices")
	cfg, err := usernotice.LoadNoticeDir(dir)
	testutil.FailErr(t, "load notices", err)
	return usernotice.NewCatalog(cfg)
}

func TestConfinementErrorClassifiesRefusalsAndWithholdsRawDiagnostics(t *testing.T) {
	responder := &Responder{
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Notices: loadTestNotices(t),
	}

	t.Run("ignores unrelated error", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/projects/p/editor-documents", nil)
		if responder.ConfinementError(rec, req, errors.New("store offline")) {
			t.Fatal("unrelated error must not match confinement refusal")
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("unexpected body written: %s", rec.Body.String())
		}
	})

	t.Run("bare ErrNotConfined", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/projects/p/editor-documents", nil)
		if !responder.ConfinementError(rec, req, fmt.Errorf("document core confinement: %w", confine.ErrNotConfined)) {
			t.Fatal("wrapped ErrNotConfined must be handled")
		}
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
		}
		var body wire.ErrorResponse
		testutil.FailErr(t, "decode response", json.Unmarshal(rec.Body.Bytes(), &body))
		if body.Code != wire.ApiErrorCodeConfinementUnavailable {
			t.Fatalf("code = %q, want %q", body.Code, wire.ApiErrorCodeConfinementUnavailable)
		}
		if body.Title == "" || body.Message == "" || body.SuggestedAction == "" {
			t.Fatalf("expected rendered notice fields, got %+v", body)
		}
		if body.Tier != wire.NoticeTierNonCatastrophic || body.Scope != wire.NoticeScopeApp {
			t.Fatalf("placement = (%q, %q), want (non_catastrophic, app)", body.Tier, body.Scope)
		}
		if len(body.Details) != 0 {
			t.Fatalf("details = %v, want empty", body.Details)
		}
	})

	t.Run("typed linux unavailability preserves structured fields without leaking raw detail", func(t *testing.T) {
		rawSentinel := "raw-kernel-errno-permission-denied-internal"
		cause := fmt.Errorf("document core confinement: %w: %w", confine.ErrNotConfined, &linuxsandbox.Unavailability{
			Code:    linuxsandbox.UnavailableUserNamespacesAppArmor,
			Detail:  rawSentinel,
			Remedy:  linuxsandbox.RemedyInstallPackage,
			Profile: linuxsandbox.AppArmorProfile,
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/projects/p/editor-documents", nil)
		if !responder.ConfinementError(rec, req, cause) {
			t.Fatal("typed confinement refusal must be handled")
		}
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
		}
		if strings.Contains(rec.Body.String(), rawSentinel) {
			t.Fatalf("wire body leaked raw diagnostic detail: %s", rec.Body.String())
		}
		var body wire.ErrorResponse
		testutil.FailErr(t, "decode response", json.Unmarshal(rec.Body.Bytes(), &body))
		if body.Code != wire.ApiErrorCodeConfinementUnavailable {
			t.Fatalf("code = %q, want %q", body.Code, wire.ApiErrorCodeConfinementUnavailable)
		}
		if body.Details["reason"] != linuxsandbox.UnavailableUserNamespacesAppArmor {
			t.Fatalf("details.reason = %v, want %q", body.Details["reason"], linuxsandbox.UnavailableUserNamespacesAppArmor)
		}
		if body.Details["remedy"] != string(linuxsandbox.RemedyInstallPackage) {
			t.Fatalf("details.remedy = %v, want %q", body.Details["remedy"], linuxsandbox.RemedyInstallPackage)
		}
		if body.Details["profile"] != linuxsandbox.AppArmorProfile {
			t.Fatalf("details.profile = %v, want %q", body.Details["profile"], linuxsandbox.AppArmorProfile)
		}
		if !strings.Contains(body.SuggestedAction, linuxsandbox.AppArmorProfile) {
			t.Fatalf("suggested_action = %q, want profile %q", body.SuggestedAction, linuxsandbox.AppArmorProfile)
		}
	})

	t.Run("typed linux unavailability without profile", func(t *testing.T) {
		cause := fmt.Errorf("mcp launch: %w: %w", confine.ErrNotConfined, &linuxsandbox.Unavailability{
			Code:   linuxsandbox.UnavailableLandlock,
			Remedy: linuxsandbox.RemedyUpgradeKernel,
		})
		rec := httptest.NewRecorder()
		if !responder.ConfinementError(rec, nil, cause) {
			t.Fatal("typed confinement refusal with nil request must be handled")
		}
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
		}
		var body wire.ErrorResponse
		testutil.FailErr(t, "decode response", json.Unmarshal(rec.Body.Bytes(), &body))
		if body.Details["reason"] != linuxsandbox.UnavailableLandlock {
			t.Fatalf("details.reason = %v", body.Details["reason"])
		}
		if body.Details["remedy"] != string(linuxsandbox.RemedyUpgradeKernel) {
			t.Fatalf("details.remedy = %v", body.Details["remedy"])
		}
		if _, hasProfile := body.Details["profile"]; hasProfile {
			t.Fatalf("unexpected profile key in details: %v", body.Details)
		}
	})

	t.Run("InternalError fallback maps ErrNotConfined to 503 confinement_unavailable", func(t *testing.T) {
		rawSentinel := "raw-internal-fallback-detail-must-not-leak"
		cause := fmt.Errorf("document core confinement: %w: %w", confine.ErrNotConfined, &linuxsandbox.Unavailability{
			Code:    linuxsandbox.UnavailableUserNamespacesAppArmor,
			Detail:  rawSentinel,
			Remedy:  linuxsandbox.RemedyInstallPackage,
			Profile: linuxsandbox.AppArmorProfile,
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/projects/p/editor-documents", nil)
		responder.InternalError(rec, req, cause)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want %d body=%s", rec.Code, http.StatusServiceUnavailable, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), rawSentinel) {
			t.Fatalf("wire body leaked raw diagnostic detail: %s", rec.Body.String())
		}
		var body wire.ErrorResponse
		testutil.FailErr(t, "decode response", json.Unmarshal(rec.Body.Bytes(), &body))
		if body.Code != wire.ApiErrorCodeConfinementUnavailable {
			t.Fatalf("code = %q, want %q", body.Code, wire.ApiErrorCodeConfinementUnavailable)
		}
		if body.Details["reason"] != linuxsandbox.UnavailableUserNamespacesAppArmor {
			t.Fatalf("details.reason = %v", body.Details["reason"])
		}
	})
}
