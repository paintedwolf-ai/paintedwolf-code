package session

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBuildControlPlaneCardTargetKindsAndUnknownAccessRefusal(t *testing.T) {
	t.Parallel()

	dir := fspath.CanonicalPath(t.TempDir())
	path := filepath.Join(dir, "config.yaml")
	in := controlPlaneReviewInput{
		tool:       "command",
		projectDir: dir,
		chatID:     "sess-1",
		command:    "cat config.yaml",
		identity: confine.ControlPlaneInvocation{
			SessionID:  "sess-1",
			ToolCallID: "call-1",
			ProjectID:  "proj-1",
		},
	}

	for _, tc := range []struct {
		name     string
		access   confine.FilesystemAccess
		wantKind api.ApprovalTargetKind
	}{
		{name: "read", access: confine.AccessRead, wantKind: api.ApprovalTargetKindControlPlaneRead},
		{name: "write", access: confine.AccessWrite, wantKind: api.ApprovalTargetKindControlPlaneWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			binding := confine.ControlPlaneAccessBinding{
				Subject:        confine.ControlPlaneStateTree,
				Path:           path,
				ResolvedPath:   path,
				Access:         tc.access,
				ParentIdentity: "parent-1",
				EntryIdentity:  "entry-1",
			}
			act := controlPlaneAction(in, binding)
			card, err := buildControlPlaneCard(in, act, binding, hitl.GrantKey(act).String())
			if err != nil {
				t.Fatalf("buildControlPlaneCard(%q) unexpected error: %v", tc.access, err)
			}
			if len(card.Plan.Subject.Targets) != 1 || card.Plan.Subject.Targets[0].Kind != tc.wantKind {
				t.Fatalf("targets = %+v, want single target with kind %q", card.Plan.Subject.Targets, tc.wantKind)
			}
		})
	}

	for _, invalid := range []confine.FilesystemAccess{"", confine.FilesystemAccess("execute")} {
		t.Run("invalid_"+string(invalid), func(t *testing.T) {
			t.Parallel()
			if kind, ok := hitl.ApprovalTargetKindControlPlane(invalid); ok || kind != "" {
				t.Fatalf("ApprovalTargetKindControlPlane(%q) = (%q, %v), want (\"\", false)", invalid, kind, ok)
			}
			binding := confine.ControlPlaneAccessBinding{
				Subject:        confine.ControlPlaneStateTree,
				Path:           path,
				ResolvedPath:   path,
				Access:         invalid,
				ParentIdentity: "parent-1",
				EntryIdentity:  "entry-1",
			}
			act := controlPlaneAction(in, binding)
			_, err := buildControlPlaneCard(in, act, binding, hitl.GrantKey(act).String())
			rej := toolrejection.AsToolReject(err)
			if rej == nil || rej.Code != policycode.HostApprovalPlanInvalid {
				t.Fatalf("buildControlPlaneCard(%q) err = %v, want ToolReject %q", invalid, err, policycode.HostApprovalPlanInvalid)
			}
		})
	}
}
