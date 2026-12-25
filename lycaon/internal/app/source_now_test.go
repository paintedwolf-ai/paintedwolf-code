package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type preparedBranch struct{}

func (preparedBranch) ValidateMeta(context.Context) error          { return nil }
func (preparedBranch) EnsureParents(context.Context, string) error { return nil }

// Each reader is told of the file it would find itself, and of nothing it may not
// read.
func TestSourceNowIsWhatTheReaderWouldFind(t *testing.T) {
	project, branch, outside := t.TempDir(), t.TempDir(), t.TempDir()
	write := func(dir, name, content string) {
		t.Helper()
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
	write(project, "shared.txt", "project\n")
	write(branch, "shared.txt", "branch\n")
	write(project, "only.txt", "project\n")
	write(project, ".env", "secret\n")
	write(project, ".ENV", "secret\n")
	write(outside, "far.txt", "outside\n")
	testutil.FailErr(t, "make a folder", os.Mkdir(filepath.Join(project, "folder"), 0o700))
	testutil.FailErr(t, "link out", os.Symlink(filepath.Join(outside, "far.txt"), filepath.Join(project, "link.txt")))
	testutil.FailErr(t, "link to .env", os.Symlink(".env", filepath.Join(project, "env-link.txt")))

	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{
		{ID: toolprofiles.DefaultToolProfileID, Tools: map[string]bool{"read": true}},
	})
	var coordinator tools.ToolContext
	coordinator.Identity.Agent, coordinator.Identity.SessionID = toolprofiles.DefaultToolProfileID, "session"
	coordinator.Source.Roots = []projectroot.RootRef{{ID: "r1", Label: "root", Path: project, IsPrimary: true}}
	coordinator.Source.ActiveRootID, coordinator.Source.SourceWorkspaceKind = "r1", api.SourceWorkspaceKindProject
	worker := coordinator
	worker.Identity.SessionID, worker.Identity.WorkerJobID = "child", "w1"
	worker.Source.WorkerBranchRoot, worker.Source.BranchWorkspace = branch, preparedBranch{}

	holds := func(content string) recall.SourceNow { return recall.SourceNow{SHA256: textfile.StringSHA256(content)} }
	gone, refused := recall.SourceNow{Missing: true}, recall.SourceNow{Refused: true}
	for _, reader := range []struct {
		name string
		tctx tools.ToolContext
		want map[[2]string]recall.SourceNow
	}{
		{"coordinator", coordinator, map[[2]string]recall.SourceNow{
			{"r1", "shared.txt"}: holds("project\n"), {"r1", "only.txt"}: holds("project\n"), {"r1", "none.txt"}: gone, {"r1", "folder"}: gone,
			{"r1", ".env"}: refused, {"r1", ".ENV"}: refused, {"r1", "env-link.txt"}: refused, {"r1", "link.txt"}: refused, {"other", "shared.txt"}: refused,
		}},
		{"worker", worker, map[[2]string]recall.SourceNow{
			{"r1", "shared.txt"}: holds("branch\n"), {"r1", "only.txt"}: gone, {"r1", ".env"}: refused,
		}},
	} {
		read := sourceNow(boundary, reader.tctx)
		for place, want := range reader.want {
			got, err := read(t.Context(), place[0], place[1])
			testutil.FailErr(t, "read "+place[1], err)
			if got != want {
				t.Errorf("%s finds %+v at %v, want %+v", reader.name, got, place, want)
			}
		}
	}
}
