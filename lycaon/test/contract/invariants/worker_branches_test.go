package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestAWorkersFolderIsDeletedOnlyWithConsent(t *testing.T) {
	t.Parallel()
	removal := map[string]string{
		"lycaon/internal/workspace/branch_removal.go": `package workspace

import "os"

type BranchHold struct{ root string }

type RemovalConsent struct{ hold *BranchHold }

func checkedRemoval(hold *BranchHold) RemovalConsent { return RemovalConsent{hold: hold} }

func (c RemovalConsent) removeTree() error { return os.RemoveAll(c.hold.root) }

func removeBranchRecord(root string) error { return os.RemoveAll(root + ".meta") }

func removeRecordPart(root string) error { return os.RemoveAll(root + ".meta/part") }

func discardUnfinishedCopy(copied string) { _ = os.RemoveAll(copied) }
`,
	}
	for name, tc := range map[string]struct {
		evict string
		want  invariantstest.Outcome
	}{
		"with the check's consent": {"func evict(hold *BranchHold) error { return checkedRemoval(hold).removeTree() }", invariantstest.Passes},
		"without a consent":        {"func evict(hold *BranchHold) error { return os.RemoveAll(hold.root) }", invariantstest.Violates},
		"through an open folder":   {"func evict(parent *os.Root, hold *BranchHold) error { return parent.RemoveAll(hold.root) }", invariantstest.Violates},
		"through a named function": {"var evict = os.RemoveAll", invariantstest.Violates},
		"with a consent of its own": {
			"func evict(hold *BranchHold) error { return RemovalConsent{hold: hold}.removeTree() }", invariantstest.Violates,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			files := invariantstest.With(removal, map[string]string{
				"lycaon/internal/workspace/evict.go": "package workspace\n\nimport \"os\"\n\nvar _ = os.Remove\n\n" + tc.evict + "\n",
			})
			findings := 0
			if tc.want == invariantstest.Violates {
				findings = 1
			}
			rule := invariantstest.Rule(t, forbiddencalls.Family, "worker-folders-are-deleted-with-consent")
			res := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
			invariantstest.Expect(t, res, tc.want, findings)
			if findings > 0 {
				invariantstest.ExpectSite(t, res.Violations, "internal/workspace/evict.go", 7, "")
			}
		})
	}
}
