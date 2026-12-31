package worker

import (
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type conflictFiles struct {
	MergeReconcileRegistrar
	files []string
}

func (c *conflictFiles) SetMergeReconcilePaths(_ string, files []string) { c.files = files }

func (c *conflictFiles) Allowed(_, file string) bool {
	for _, conflict := range c.files {
		if conflict == file {
			return true
		}
	}
	return false
}

// A conflict opens the file of its own folder, not the same path in another.
func TestAConflictOpensOnlyItsFolderForWriting(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	roots := []projectroot.RootRef{{ID: "a", Label: "a", Path: a, IsPrimary: true}, {ID: "b", Label: "b", Path: b}}
	task := &api.WorkerTask{WorkspacePath: a, WorkspaceRootID: "a", WorkerFolders: api.WorkerFolders{WorkspaceRoot: t.TempDir()}}
	for conflict, open := range map[string]string{"src/x.go": a, "@b/src/x.go": b} {
		registered := &conflictFiles{}
		service := &MergeService{Reconcile: registered}
		testutil.FailErr(t, "register conflicts", service.registerReconcilePaths("chat", task, roots, PromoteAssessment{Conflicts: []PromoteConflict{{Path: conflict}}}))
		boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{{ID: "coordinator", WriteGlobs: []string{"notes/**"}, MergeReconcileWrites: true}})
		boundary.SetMergeReconcileAllowlister(registered)
		ctx := sandbox.WithSessionID(t.Context(), "chat")
		for _, folder := range []string{a, b} {
			if err := boundary.AssertWriteScope(ctx, folder, "src/x.go", "coordinator"); (err == nil) != (folder == open) {
				t.Fatalf("conflict %s, write in %s: %v", conflict, folder, err)
			}
		}
	}
}
