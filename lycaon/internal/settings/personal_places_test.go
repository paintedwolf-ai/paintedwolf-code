package settings

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A personal place is closed to programs exactly when a call that names a file
// in it would be asked about the place.
func TestAPersonalPlaceIsClosedExactlyWhenReadingItAsks(t *testing.T) {
	home := pathgrant.Canonical(t.TempDir())
	t.Setenv("HOME", home)
	catalog, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load the list", err)
	documents, downloads := filepath.Join(home, "Documents"), filepath.Join(home, "Downloads")
	for _, dir := range []string{documents, downloads} {
		testutil.FailErr(t, "create folder", os.MkdirAll(dir, 0o755))
	}
	none := func(*RuleApprovalGate, *hitl.ActionScope) {}
	attach := func(path string) func(*RuleApprovalGate, *hitl.ActionScope) {
		return func(_ *RuleApprovalGate, scope *hitl.ActionScope) {
			scope.Folders = append(scope.Folders, pathrule.Folder{Project: path, Here: path})
		}
	}
	for name, tc := range map[string]struct {
		posture gate.Posture
		change  func(*RuleApprovalGate, *hitl.ActionScope)
		open    []string
		all     bool
	}{
		"balanced":       {posture: gate.PostureBalanced, change: none},
		"strict":         {posture: gate.PostureStrict, change: none},
		"light":          {posture: gate.PostureLight, change: none, all: true},
		"attached":       {posture: gate.PostureBalanced, change: attach(documents), open: []string{documents}},
		"attached below": {posture: gate.PostureBalanced, change: attach(filepath.Join(documents, "app"))},
		"attached home":  {posture: gate.PostureBalanced, change: attach(home), all: true},
		"quiet for the chat": {posture: gate.PostureBalanced, open: []string{documents}, change: func(approvals *RuleApprovalGate, scope *hitl.ActionScope) {
			approvals.PutAskQuiet(hitl.AskQuiet{ChatSessionID: scope.ChatSession(), Key: string(api.GateSensitiveLocation) + ":user-documents"}, 0)
		}},
		"approved for the chat": {posture: gate.PostureBalanced, open: []string{downloads}, change: func(approvals *RuleApprovalGate, scope *hitl.ActionScope) {
			approvals.grants.put(hitl.ApprovalGrant{ID: "folder", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: scope.ChatSession(), Predicate: hitl.ApprovalGrantPredicate{
				Category: hitl.ApprovalGrantCategoryPath, Path: &pathgrant.Path{Path: downloads, Access: pathgrant.AccessRead, Tree: true},
			}})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			approvals := ladderGate(t)
			approvals.sources.Locations = catalog
			testutil.FailErr(t, "set the posture", approvals.store.PutGlobal(ApprovalConfig{Posture: tc.posture}))
			scope := hitl.ActionScope{SessionID: "chat", ProjectDir: "/nonexistent-project"}
			tc.change(approvals, &scope)
			closed := approvals.ClosedPersonalPlaces(t.Context(), scope)
			for _, place := range catalog.PathsClosedToPrograms() {
				want := !tc.all && !slices.Contains(tc.open, place)
				if got := slices.Contains(closed, place); got != want {
					t.Errorf("%s closed = %v, want %v", place, got, want)
				}
				file := filepath.Join(place, "letter.txt")
				action := hitl.ProposedAction{Scope: scope, Invocation: hitl.ActionInvocation{
					Tool: "command", Files: []string{file}, ResolvedFiles: []string{file}, NativePathTargets: []hitl.NativePathTarget{{Path: file}},
				}, Execution: hitl.ActionExecution{Contained: hitl.Contained{FSJailed: true, Egress: hitl.ContainedEgressProxy}}}
				for _, folder := range scope.Folders {
					action.Execution.Contained.Roots = append(action.Execution.Contained.Roots, folder.Here)
				}
				result, err := approvals.Evaluate(t.Context(), action)
				testutil.FailErr(t, "judge the named file", err)
				asks := result.Required() && slices.Contains(result.Decision.Gates(), api.GateSensitiveLocation)
				// A quieted question is still decided and then not shown.
				_, quiet := approvals.AskQuietLive(scope.ChatSession(), string(api.GateSensitiveLocation)+":user-documents")
				if quieted := quiet && place == documents; (asks && !quieted) != want {
					t.Errorf("a call that names %s asks = %v, closed = %v", file, asks, want)
				}
			}
		})
	}
}
