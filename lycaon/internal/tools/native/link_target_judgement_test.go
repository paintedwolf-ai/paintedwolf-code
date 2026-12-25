package native

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/writescope"
	"github.com/lycaon/lycaon/pkg/api"
)

// An operation that follows a link is allowed on it exactly when it is allowed
// on the file the link names, under every kind of write scope.
func TestALinkIsJudgedAsTheFileItNames(t *testing.T) {
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{
		{ID: "everywhere"},
		{ID: "docs", WriteGlobs: []string{"docs/**", "*.link"}},
		{ID: writescope.CoordinatorProfile, WriteGlobs: []string{"notes/**", "*.link"}},
	})
	boundary.SetPathScopes(sandbox.PathScopeRegistry{toolcontract.CoordinatorProductWriteScope: {Write: []string{"**"}, Deny: []string{"notes/**"}}})
	followers := map[string]func(tools.ToolContext, string) (string, error){
		"chmod": func(tc tools.ToolContext, path string) (string, error) {
			target, resolved, _, err := assertChmodTarget(t.Context(), boundary, tc, path, tc.ProfileID())
			if err == nil {
				err = chmodAgentPath(t.Context(), tc, target, 0o600)
			}
			return resolved.Abs, err
		},
		"chown": func(tc tools.ToolContext, path string) (string, error) {
			target, uid, gid, err := assertChownTarget(t.Context(), boundary, tc, path, tc.ProfileID())
			if err == nil {
				err = chownAgentPath(t.Context(), tc, target, uid, gid)
			}
			return target.Abs, err
		},
		"write": func(tc tools.ToolContext, path string) (string, error) {
			return "", tc.ReviewFileChanges(t.Context(), tools.FileChange{Path: filepath.Join(tc.ActiveRootPath(), path),
				Preview: api.ApprovalFileChange{Path: path, Operation: string(api.SourceChangeOpWrite)}})
		},
		"copy source": func(tc tools.ToolContext, path string) (string, error) {
			resolved, err := assertMutationFileSource(t.Context(), boundary, tc, path, tc.ProfileID(), "copy",
				policycode.CopyNotFound, policycode.CopyIsDirectory, policycode.CopySymlinkEscape, assertCopyWritePath)
			return resolved.Abs, err
		},
	}
	files := []string{"docs/guide.md", "notes/plan.md", "src/main.go", ".git/hooks/pre-commit"}
	root := t.TempDir()
	for _, file := range files {
		full := filepath.Join(root, filepath.FromSlash(file))
		testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(full), 0o700))
		testutil.FailErr(t, "write file", os.WriteFile(full, []byte("x"), 0o600))
		testutil.FailErr(t, "link file", os.Symlink(filepath.FromSlash(file), filepath.Join(root, filepath.Base(file)+".link")))
	}
	for _, caller := range []struct{ profile, surface string }{
		{"everywhere", ""}, {"docs", ""},
		{writescope.CoordinatorProfile, toolcontract.SurfaceImplementInvestigate},
		{writescope.CoordinatorProfile, surface.SurfaceImplementOverlayReview},
	} {
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{Agent: caller.profile},
			Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, Label: "repo", IsPrimary: true}}, ActiveRootID: "root"},
			Turn:     tools.InvocationTurn{TurnSurfaceID: caller.surface},
		}
		for operation, follow := range followers {
			tc.Files.WriteScope = writescope.Check(boundary, operation)
			for _, file := range files {
				t.Run(caller.profile+caller.surface+"/"+operation+"/"+file, func(t *testing.T) {
					_, err := assertWritePath(t.Context(), boundary, tc, filepath.Base(file)+".link", tc.ProfileID(), operation, func(string) error { return os.ErrPermission })
					testutil.FailErr(t, "write the link itself", err)
					direct, directErr := follow(tc, file)
					linked, linkedErr := follow(tc, filepath.Base(file)+".link")
					if linked != direct || rejectionCode(linkedErr) != rejectionCode(directErr) || (linkedErr == nil) != (directErr == nil) {
						t.Errorf("through the link: %q, %v; the file itself: %q, %v", linked, linkedErr, direct, directErr)
					}
					if reject := toolrejection.AsToolReject(linkedErr); operation == "write" && reject != nil && reject.Data["link_path"] != filepath.Base(file)+".link" {
						t.Errorf("the refusal names the link %v", reject.Data["link_path"])
					}
				})
			}
		}
	}
}

func rejectionCode(err error) string {
	if reject := toolrejection.AsToolReject(err); reject != nil {
		return reject.Code.String()
	}
	return ""
}
