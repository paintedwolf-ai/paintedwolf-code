package settings

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A file that is a link has two places, and a rule for either one holds,
// however the call spells the link.
func TestAPathRuleHoldsForALinkAndForWhereItLeads(t *testing.T) {
	root := pathgrant.Canonical(t.TempDir())
	target, link := filepath.Join(root, "target.txt"), filepath.Join(root, "alias.txt")
	testutil.FailErr(t, "write the target", os.WriteFile(target, nil, 0o600))
	testutil.FailErr(t, "link to it", os.Symlink("target.txt", link))
	for _, spelling := range []string{"alias.txt", "./alias.txt", link} {
		for pattern, want := range map[string]bool{"./alias.txt": true, "alias.txt": true, link: true, "./target.txt": true, target: true, "./other.txt": false} {
			action := hitl.ProposedAction{
				Invocation: hitl.ActionInvocation{Tool: "view_image", Files: []string{spelling}, ResolvedFiles: []string{target}},
				Scope:      hitl.ActionScope{ProjectDir: root},
			}
			if got := pathRuleCoversAction(ApprovalRule{Category: ApprovalCategoryPath, Pattern: pattern}, action); got != want {
				t.Errorf("%q for the file %q: covered %t, want %t", pattern, spelling, got, want)
			}
		}
	}
}
