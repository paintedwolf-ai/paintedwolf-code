package capabilityadmin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/osrefusal"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/usernotice"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestApprovalSetupErrorReturnsTyped422InsteadOf500(t *testing.T) {
	config, err := usernotice.LoadNoticeDir(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "host", "user-notices"))
	testutil.FailErr(t, "load host notices", err)
	actions := &CheckpointActions{responses: &httpio.Responder{Notices: usernotice.NewCatalog(config)}}

	for _, tc := range []struct {
		name               string
		kind               osrefusal.Kind
		wantActionContains string
	}{
		{"os_privacy", osrefusal.KindOSPrivacy, "System Settings"},
		{"file_permissions", osrefusal.KindFilePermissions, "permissions"},
		{"system_protection", osrefusal.KindSystemProtection, "Choose another option"},
		{"system_refused", osrefusal.KindSystemRefused, "Choose another option"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			setupErr := &ApprovalSetupError{
				Path:    "/tmp/example/out",
				Refusal: osrefusal.Refusal{Kind: tc.kind, Path: "/tmp/example", Errno: syscall.EPERM},
				Reason:  "create approved directory",
				Err:     syscall.EPERM,
			}
			actions.writeCheckpointResolveError(rec, httptest.NewRequest(http.MethodPost, "/v1/sessions/s/checkpoints/c", nil), setupErr)
			var body wire.ErrorResponse
			testutil.FailErr(t, "decode setup error response", json.Unmarshal(rec.Body.Bytes(), &body))
			if rec.Code != http.StatusUnprocessableEntity || body.Code != wire.ApiErrorCodeApprovalSetupFailed || body.Retryable {
				t.Fatalf("status=%d body=%+v, want 422 approval_setup_failed non-retryable", rec.Code, body)
			}
			if body.Details["path"] != "/tmp/example/out" || body.Details["refusal_kind"] != string(tc.kind) || body.Details["checkpoint_pending"] != true {
				t.Fatalf("details = %+v", body.Details)
			}
			if !strings.Contains(body.SuggestedAction, tc.wantActionContains) {
				t.Fatalf("SuggestedAction = %q, want substring %q", body.SuggestedAction, tc.wantActionContains)
			}
		})
	}
}

func TestRealizeApprovedEntryReturnsApprovalSetupErrorOnReadOnlyParent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses 0555 directory permissions")
	}
	parent := t.TempDir()
	locked := filepath.Join(parent, "locked")
	testutil.FailErr(t, "mkdir locked", os.Mkdir(locked, 0o755))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	parentID, err := fspath.EntryIdentity(locked)
	testutil.FailErr(t, "parent identity", err)
	testutil.FailErr(t, "chmod locked 0555", os.Chmod(locked, 0o555))

	_, _, err = realizeApprovedEntry(t.Context(), hitl.ApprovedWriteRootCreation{
		Path:           filepath.Join(locked, "newdir"),
		ParentIdentity: parentID,
	}, parentID)
	if err == nil {
		t.Fatal("expected realizeApprovedEntry to fail under 0555 parent")
	}
	var setupErr *ApprovalSetupError
	if !strings.Contains(err.Error(), "approval setup") || !asApprovalSetupError(err, &setupErr) {
		t.Fatalf("err = %T (%v), want *ApprovalSetupError", err, err)
	}
	if setupErr.Refusal.Kind != osrefusal.KindFilePermissions {
		t.Fatalf("refusal kind = %q, want %q", setupErr.Refusal.Kind, osrefusal.KindFilePermissions)
	}
}

func asApprovalSetupError(err error, target **ApprovalSetupError) bool {
	if e, ok := err.(*ApprovalSetupError); ok {
		*target = e
		return true
	}
	return false
}
