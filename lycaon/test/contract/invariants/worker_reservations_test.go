package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestNativeChangesReserveInTheirReview(t *testing.T) {
	rule := invariantstest.Rule(t, forbiddencalls.Family, "native-changes-reserve-in-their-review")
	files := map[string]string{
		"lycaon/internal/tools/review.go": `package tools
type WorkerWriteCoordinator interface { BeforeWorkerWrite() }
type ToolContext struct{ Coord WorkerWriteCoordinator }
func (tc ToolContext) ReviewFileChanges() { tc.reserveWorkerFiles() }
func (tc ToolContext) reserveWorkerFiles() { tc.Coord.BeforeWorkerWrite() }
`,
		"lycaon/internal/session/workerworkspace/service.go": `package workerworkspace
type Service struct{}
func (*Service) BeforeWorkerWrite() {}
`,
		"lycaon/internal/tools/native/write.go": `package native
import "github.com/lycaon/lycaon/internal/tools"
func reviewAgentMutation(tc tools.ToolContext) { tc.ReviewFileChanges() }
func reviewHeldAgentMutation(tc tools.ToolContext) { tc.ReviewFileChanges() }
func prepareAgentMutation() {}
func discardAgentEntry() { prepareAgentMutation() }
func write(tc tools.ToolContext) { reviewAgentMutation(tc); prepareAgentMutation() }
func remove(tc tools.ToolContext) { reviewAgentMutation(tc); discardAgentEntry() }
`,
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), invariantstest.Passes, 0)
	files["lycaon/internal/tools/native/bypass.go"] = `package native
import "github.com/lycaon/lycaon/internal/tools"
import "github.com/lycaon/lycaon/internal/session/workerworkspace"
func beforeWrite(tc tools.ToolContext) { tc.Coord.BeforeWorkerWrite() }
func beforeCopy(s *workerworkspace.Service) { s.BeforeWorkerWrite() }
func move() { prepareAgentMutation() }
func replace() { discardAgentEntry() }
`
	result := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
	invariantstest.Expect(t, result, invariantstest.Violates, 4)
	invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/tools/native/bypass.go", 6, 15, invariants.ID{Call: "check", Finding: "violation", Key: "internal/tools/native/bypass.go:move"})
}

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
