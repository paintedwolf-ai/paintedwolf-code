package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestNativeWritesHoldACheck(t *testing.T) {
	rule := invariantstest.Rule(t, forbiddencalls.Family, "native-writes-hold-a-check")
	files := map[string]string{
		"lycaon/internal/fseffect/write.go": `package fseffect
func Replace() {}
func StageReplace() {}
func CreateExclusive() {}
func Link() {}
func Remove() {}
func RemoveTreeGuarded() {}
func Rename() {}
func RenameNoReplace() {}
func RenameGuarded() {}
func RelocateGuarded() {}
func ReplaceByRelocateGuarded() {}
func ReplaceChild() {}
func RemoveChild() {}
func RemoveRootEntry() {}
`,
		"lycaon/internal/git/manager.go": `package git
type GitManager interface {
	Operate()
	Restore()
	Commit()
	Stash()
	DiscardAll()
	Pull()
	Checkout()
}
`,
		"lycaon/internal/tools/native/gitcmd/backend.go": `package gitcmd
import "github.com/lycaon/lycaon/internal/git"
type Backend interface { git.GitManager; RemoveWorktree() }
`,
		"lycaon/internal/tools/native/sourceview/checked.go": `package sourceview
type Checked struct{}
func CheckReplaced() Checked { return Checked{} }
`,
		"lycaon/internal/tools/native/write.go": `package native
import "github.com/lycaon/lycaon/internal/fseffect"
import "github.com/lycaon/lycaon/internal/git"
import "github.com/lycaon/lycaon/internal/tools/native/sourceview"
type gitReview struct{}
type WorktreeRemover interface { RemoveWorktree() }
func prepareAgentMutation(sourceview.Checked) {}
func checkTakenFrom() sourceview.Checked { return sourceview.CheckReplaced() }
func write() { prepareAgentMutation(checkTakenFrom()); fseffect.Replace() }
func remove(_ sourceview.Checked) { fseffect.Remove() }
func commit(m git.GitManager) { _ = gitReview{}; m.Commit() }
func removeWorktree(w WorktreeRemover) { checkTakenFrom(); w.RemoveWorktree() }
`,
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), invariantstest.Passes, 0)
	files["lycaon/internal/tools/native/bypass.go"] = `package native
import "github.com/lycaon/lycaon/internal/fseffect"
func overwrite() { fseffect.Replace() }
`
	files["lycaon/internal/tools/native/gitcmd/bypass.go"] = `package gitcmd
func commit(b Backend) { b.Commit() }
func remove(b Backend) { b.RemoveWorktree() }
`
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), invariantstest.Violates, 3)
}
