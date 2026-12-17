package toolexecution

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestApprovalResolutionPreservesUnresolvedTargets(t *testing.T) {
	root := t.TempDir()
	tc := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Label: "folder", Path: root, IsPrimary: true}},
			ActiveRootID: "root"},
	}
	tc.Invocation.PathArguments = approvalCatalog(t).Tools["copy"].PathArguments
	for _, worker := range []bool{false, true} {
		if worker {
			tc.Source.WorkerBranchRoot = t.TempDir()
		}
		for _, invalid := range []string{"../escape.txt", "@missing/file.txt", "nul\x00path"} {
			args := map[string]any{"copies": []any{map[string]any{"from": "valid.txt", "to": invalid}}}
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
	tc.Invocation.PathArguments = approvalCatalog(t).Tools["read"].PathArguments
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

// A captured command can interleave access directions. Approval groups
// reads first and file screening needs an unambiguous write destination.
func TestCommandReviewConservesBoundPathsAcrossApprovalAndScreening(t *testing.T) {
	t.Parallel()
	for mask := 0; mask < 16; mask++ {
		var review commandprogram.ArgvReview
		var reads, writes []hitl.NativePathTarget
		for i := 0; i < 4; i++ {
			path := fmt.Sprintf("folder/%d", i)
			write := mask&(1<<i) != 0
			review.PathTargets = append(review.PathTargets, commandprogram.PathTarget{Path: path, Write: write})
			item := hitl.NativePathTarget{Path: path, Write: write}
			if write {
				writes = append(writes, item)
			} else {
				reads = append(reads, item)
			}
		}
		args := review.Arguments()
		want := slices.Concat(reads, writes)
		if got := nativePathTargetsFromArgs("command", args, nil); !slices.Equal(got, want) {
			t.Fatalf("paths %v: got %v want %v", review.PathTargets, got, want)
		}
		destination := ""
		if len(writes) == 1 {
			destination = writes[0].Path
		}
		if got := fileSecretPath(args); got != destination {
			t.Fatalf("paths %v routed to %q, want %q", review.PathTargets, got, destination)
		}
	}
	for _, tc := range []struct {
		args map[string]any
		want []hitl.NativePathTarget
	}{
		{commandprogram.ArgvReview{}.Arguments(), nil},
		{commandprogram.ArgvReview{PathTargets: []commandprogram.PathTarget{}}.Arguments(), []hitl.NativePathTarget{}},
		{map[string]any{"path_targets": "malformed"}, []hitl.NativePathTarget{}},
		{map[string]any{"path_targets": map[string]any{"write": []string{"unsupported"}}}, []hitl.NativePathTarget{}},
		{map[string]any{"path_targets": map[string]any{"read": []any{1, "src"}, "write": []any{"out", nil}}}, []hitl.NativePathTarget{{Path: "src"}, {Path: "out", Write: true}}},
	} {
		got := nativePathTargetsFromArgs("command", tc.args, nil)
		if (got == nil) != (tc.want == nil) || !slices.Equal(got, tc.want) || fileSecretPath(tc.args) != "" {
			t.Fatalf("unsupported or absent inputs %#v: got %#v, destination %q", tc.args, got, fileSecretPath(tc.args))
		}
	}
}
