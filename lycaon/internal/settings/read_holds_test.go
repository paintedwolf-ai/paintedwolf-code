package settings

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// An opened folder never decides for a file without asking the list of
// sensitive places: for every entry of the list, however the folder was opened,
// a file is judged the same whether a call names it or finds it.
func TestAnOpenedFolderNeverOpensASensitivePlace(t *testing.T) {
	home := pathgrant.Canonical(t.TempDir())
	t.Setenv("HOME", home)
	catalog, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load the list", err)
	folder := filepath.Join(home, "work")
	testutil.FailErr(t, "create folder", os.MkdirAll(folder, 0o755))
	once := func(_ *RuleApprovalGate, action *hitl.ProposedAction, opened string) {
		action.Invocation.ApprovedFileAccess = []pathgrant.Path{{Path: opened, Access: pathgrant.AccessRead, Tree: true}}
	}
	lasting := func(approvals *RuleApprovalGate, action *hitl.ProposedAction, opened string) {
		action.Scope.SessionID = "chat"
		approvals.grants.put(hitl.ApprovalGrant{ID: "folder", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat", Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryPath, Path: &pathgrant.Path{Path: opened, Access: pathgrant.AccessRead, Tree: true},
		}})
	}
	for way, open := range map[string]func(*RuleApprovalGate, *hitl.ProposedAction, string){"once": once, "lasting": lasting} {
		t.Run(way, func(t *testing.T) {
			judge := func(opened, path string, namesOnly bool) (named, found bool) {
				approvals := ladderGate(t)
				approvals.sources.Locations = catalog
				action := hitl.ProposedAction{Invocation: hitl.ActionInvocation{Tool: "command"}, Scope: hitl.ActionScope{ProjectDir: "/nonexistent-project"},
					Execution: hitl.ActionExecution{Contained: hitl.Contained{FSJailed: true, Egress: hitl.ContainedEgressProxy}}}
				open(approvals, &action, opened)
				_, found = approvals.ReadHolds(t.Context(), action).Of(hitl.FoundFile{Path: path, Named: path})
				action.Invocation.Files, action.Invocation.ResolvedFiles = []string{path}, []string{path}
				action.Invocation.NativePathTargets = []hitl.NativePathTarget{{Path: path, NamesOnly: namesOnly}}
				result, err := approvals.Evaluate(t.Context(), action)
				testutil.FailErr(t, "judge the named file", err)
				return result.Denied || result.Required(), found
			}
			require := func(opened, path string, want bool) {
				t.Helper()
				if named, found := judge(opened, path, false); named != want || found != want {
					t.Errorf("%s in %s: asked when named %v, left out when found %v, want %v", path, opened, named, found, want)
				}
			}
			requireNameShown := func(opened, path string, want bool) {
				t.Helper()
				if asked, _ := judge(opened, path, true); asked == want {
					t.Errorf("%s in %s: asked for its name %v, want %v", path, opened, asked, !want)
				}
			}
			require(folder, filepath.Join(folder, "notes.txt"), false)
			require(folder, filepath.Join(folder, "deep", "notes.txt"), false)
			for _, location := range catalog.Locations() {
				if location.Mode == sensitivepath.ModeWrite || location.ExistingFallback {
					continue
				}
				for _, raw := range location.Paths {
					path := pathgrant.Canonical(strings.Replace(raw, "~", home, 1))
					require(filepath.Dir(path), path, true)
					require(filepath.Dir(path), filepath.Join(path, "notes.txt"), true)
					requireNameShown(filepath.Dir(path), filepath.Join(path, "notes.txt"), false)
					require(path, filepath.Join(path, "notes.txt"), false)
				}
				for _, glob := range location.Names {
					name := strings.ReplaceAll(glob, "*", "x")
					require(folder, filepath.Join(folder, name), true)
					require(folder, filepath.Join(folder, "deep", name), true)
					requireNameShown(folder, filepath.Join(folder, name), true)
				}
			}
			require(home, filepath.Join(home, ".config"), false)
		})
	}
}
