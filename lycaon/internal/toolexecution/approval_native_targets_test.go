package toolexecution

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestApprovalNativeTargetOrigin(t *testing.T) {
	boundary := &Boundary{Metadata: &Metadata{}}
	tc := tools.ToolContext{Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r", Label: "root", Path: t.TempDir(), IsPrimary: true}}, ActiveRootID: "r"}}
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "load standard approvals", err)
	defer store.Close()
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	outside := t.TempDir()
	fake := map[string]any{"read": []any{}, "write": []any{}}
	for _, value := range []any{nil, false, map[string]any{}, fake, map[string]any{"read": []any{tc.ActiveRootPath()}}} {
		args := map[string]any{"path": outside, "path_targets": value}
		eval := boundary.preInvokePolicyContext("list_dir", "fixture", args, tc, confine.Request{})
		action := proposedActionFromPolicy(eval)
		inv := action.Invocation
		result, err := gate.Evaluate(t.Context(), action)
		testutil.FailErr(t, "review outside listing", err)
		if inv.NativePathTargets != nil || !slices.Equal(inv.Files, []string{outside}) || result.Gate() != api.GateOutsideRootsRead {
			t.Fatalf("ordinary path lost for %v targets=%+v files=%v gate=%s", value, inv.NativePathTargets, inv.Files, result.Gate())
		}
	}
	args := map[string]any{"project_dir": "site", "download_dir": "downloads", "path_targets": fake}
	capture := proposedActionFromPolicy(boundary.preInvokePolicyContext("capture_page", "fixture", args, tc, confine.Request{}))
	if got := capture.Invocation.NativePathTargets; !slices.Equal(got, []hitl.NativePathTarget{{Path: "site"}, {Path: "site/index.html"}, {Path: "downloads", Write: true}}) {
		t.Fatalf("page authority changed: %+v", got)
	}
	for _, bad := range []map[string]any{nil, {}, {"read": []any{}}, {"read": []any{}, "write": nil}, {"read": []any{outside, 1}}, {"read": []any{outside}, "unknown": []any{}}} {
		if got := boundPathTargets(bad); got != nil {
			t.Fatalf("invalid %v became explicit targets %+v", bad, got)
		}
	}
	if got := boundPathTargets(map[string]any{"read": []any{outside}}); !slices.Equal(got, []hitl.NativePathTarget{{Path: outside}}) {
		t.Fatalf("lost exact host read %+v", got)
	}
}
