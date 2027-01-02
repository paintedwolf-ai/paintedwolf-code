package capabilityadmin

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
		name  string
		kind  osrefusal.Kind
		entry string
		cause syscall.Errno
	}{
		{"file_permissions", osrefusal.KindFilePermissions, "folder", syscall.EACCES},
		{"system_protection", osrefusal.KindSystemProtection, "file", syscall.EROFS},
		{"system_refused", osrefusal.KindSystemRefused, "folder", syscall.EPERM},
		{"missing_parent", osrefusal.KindNone, "file", syscall.ENOENT},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			entry := hitl.ApprovedWriteRootCreation{Path: filepath.Join(t.TempDir(), "out"), File: tc.entry == "file"}
			setupErr := approvalSetupError(entry, "create approved entry", tc.cause)
			actions.writeCheckpointResolveError(rec, httptest.NewRequest(http.MethodPost, "/v1/sessions/s/checkpoints/c", nil), setupErr)
			var body wire.ErrorResponse
			testutil.FailErr(t, "decode setup error response", json.Unmarshal(rec.Body.Bytes(), &body))
			if rec.Code != http.StatusUnprocessableEntity || body.Code != wire.ApiErrorCodeApprovalSetupFailed || body.Retryable {
				t.Fatalf("status=%d body=%+v, want 422 approval_setup_failed non-retryable", rec.Code, body)
			}
			if body.Details["path"] != entry.Path || body.Details["entry_kind"] != tc.entry || body.Details["checkpoint_pending"] != true {
				t.Fatalf("details = %+v", body.Details)
			}
			kind, hasKind := body.Details["refusal_kind"]
			if hasKind != (tc.kind != osrefusal.KindNone) || hasKind && kind != string(tc.kind) {
				t.Fatalf("refusal kind = %v, want %q", kind, tc.kind)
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
	if !errors.As(err, &setupErr) || !errors.Is(err, syscall.EACCES) {
		t.Fatalf("err = %T (%v), want *ApprovalSetupError", err, err)
	}
	if setupErr.Refusal.Kind != osrefusal.KindFilePermissions || setupErr.Refusal.Path != locked || setupErr.Path != filepath.Join(locked, "newdir") {
		t.Fatalf("refusal kind = %q, want %q", setupErr.Refusal.Kind, osrefusal.KindFilePermissions)
	}
}
