package toolexecution

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestApprovalResolutionPreservesUnresolvedTargets(t *testing.T) {
	root := t.TempDir()
	tc := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Label: "folder", Path: root, IsPrimary: true}},
			ActiveRootID: "root"},
	}
	for _, worker := range []bool{false, true} {
		if worker {
			tc.Source.WorkerBranchRoot = t.TempDir()
		}
		for _, invalid := range []string{"../escape.txt", "@missing/file.txt", "nul\x00path"} {
			args := map[string]any{"paths": []string{"valid.txt", invalid}}
			got := ResolvedApprovalFiles("copy", args, tc)
			if len(got) != 2 || !filepath.IsAbs(got[0]) || got[1] != "" {
				t.Fatalf("worker=%t invalid=%q: partial resolution %v", worker, invalid, got)
			}
		}
	}
}

func TestApprovalPathPreservesLiteralDollarFilenameOutsideCwdAndPythonScript(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	dashDir := filepath.Join(base, "dash")
	apiDir := filepath.Join(base, "api")
	literalDir := filepath.Join(dashDir, "$api")
	literalFile := filepath.Join(literalDir, "notes.txt")
	testutil.FailErr(t, "mkdir literal $api", os.MkdirAll(literalDir, 0o755))
	testutil.FailErr(t, "mkdir api", os.MkdirAll(apiDir, 0o755))
	testutil.FailErr(t, "write literal file", os.WriteFile(literalFile, []byte("literal\n"), 0o644))

	var tc tools.ToolContext
	tc.Source.Roots = []projectroot.RootRef{
		{ID: "r-dash", Label: "dash", Variable: "dash", Path: dashDir, IsPrimary: true},
		{ID: "r-api", Label: "api", Variable: "api", Path: apiDir},
	}
	tc.Source.ActiveRootID = "r-dash"

	// Generic structured path fields and socket paths keep literal "$api/notes.txt"
	// faithful to actual execution under the active root.
	approvalAbs, err := tools.ApprovalFilePath(tc, "$api/notes.txt")
	testutil.FailErr(t, "ApprovalFilePath literal $api/notes.txt", err)
	execResolved, err := projectpaths.ResolveRead(t.Context(), nil, tc, "$api/notes.txt")
	testutil.FailErr(t, "ResolveRead literal $api/notes.txt", err)
	if approvalAbs != execResolved.Abs || approvalAbs != literalFile {
		t.Fatalf("literal $api/notes.txt mismatch: approval=%q exec=%q want=%q", approvalAbs, execResolved.Abs, literalFile)
	}
	reviewed := ResolvedApprovalFiles("read", map[string]any{"path": "$api/notes.txt"}, tc)
	wantCanon := fspath.CanonicalPath(literalFile)
	if len(reviewed) != 1 || reviewed[0] != wantCanon {
		t.Fatalf("ResolvedApprovalFiles literal $api/notes.txt = %v, want [%q]", reviewed, wantCanon)
	}
	if sock := tools.SocketArgPath(tc, "$api/notes.txt"); sock != literalFile {
		t.Fatalf("SocketArgPath literal $api/notes.txt = %q, want %q", sock, literalFile)
	}

	// Only cwd and python script expand leading $name via ApprovalFolderVariablePath.
	scriptAbs, err := tools.ApprovalFolderVariablePath(tc, "$api/tools/check.py")
	testutil.FailErr(t, "ApprovalFolderVariablePath python script", err)
	if want := filepath.Join(apiDir, "tools", "check.py"); scriptAbs != want {
		t.Fatalf("ApprovalFolderVariablePath($api/tools/check.py) = %q, want %q", scriptAbs, want)
	}
}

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

func TestExportDoesNotGrantNativePathOwnership(t *testing.T) {
	args := map[string]any{"save_as": "notes.txt", "path": "ordinary", "path_targets": map[string]any{"read": []any{"forged"}, "write": []any{}}}
	var tc tools.ToolContext
	files := func(tool string) []string {
		targets := nativePathTargets(tool, args, tc)
		return filesForAction(tool, args, targets, tc.Invocation.NativeOperation, tc.Invocation.NativeStages)
	}
	want := []string{"ordinary", "@scratch/notes.txt"}
	if got := files("fetch_url"); !slices.Equal(got, want) {
		t.Fatalf("unbound declaration shadowed ordinary operands: %v", got)
	}
	if got := files("read"); !slices.Equal(got, []string{"ordinary"}) {
		t.Fatalf("ineligible export: %v", got)
	}
	tc.Invocation.NativeOperation = &toolcontract.BoundOperation{}
	if got := files("fetch_url"); !slices.Equal(got, want) {
		t.Fatalf("operation without stages: %v", got)
	}
	tc.Invocation.NativeStages = []toolcontract.ExecutionStage{{}}
	args["path_targets"] = map[string]any{"read": []any{}, "write": []any{}}
	args["stdout_to"] = "forged"
	if got := files("verify"); !slices.Equal(got, []string{"@scratch/notes.txt"}) {
		t.Fatalf("restored raw targets over native empty binding: %v", got)
	}
	args["save_as"] = "../../outside"
	if got := files("verify"); len(got) != 0 {
		t.Fatalf("invalid export became a path grant: %v", got)
	}
}
