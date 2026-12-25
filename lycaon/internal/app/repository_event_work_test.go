package app

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workcount"
)

// Every kind of repository event reaches every listener the host registers. One
// that leaves the tree alone makes none of them walk the project again.
func TestEventsOutsideTheTreeWalkNoProject(t *testing.T) {
	built, root := buildWithWorkspace(t, func(root string) {
		repochangetest.ControlStream(t, root, repochange.SettleQuiet)
		testutil.FailErr(t, "make source folder", os.Mkdir(filepath.Join(root, "src"), 0o700))
		testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(root, "src", "a.go"), []byte("package src\n"), 0o600))
		testutil.FailErr(t, "write credential file", os.WriteFile(filepath.Join(root, ".env"), []byte("TOKEN=walk-count-value-4411"), 0o600))
	})
	credentials := built.Sessions.Manager.ToolContext.CredentialFiles
	catalogRoot := sourcecatalog.Root{ID: "repo", Path: root}
	read := func() {
		t.Helper()
		testutil.FailErr(t, "read credentials", credentials.Await(t.Context(), tools.CredentialWait{ProjectID: testdbseed.DefaultProjectID}))
		index, _, err := sourcecatalog.Process().Trees.OpenIndex(t.Context(), testdbseed.DefaultProjectID, catalogRoot, 10*time.Second)
		testutil.FailErr(t, "read source index", err)
		testutil.FailErr(t, "close source index", index.Close())
	}
	walks := []string{"credential_index_passes", "catalog_walks_started"}
	work := func(event func()) map[string]int64 {
		done := make(map[string]int64, len(walks))
		for _, name := range walks {
			done[name] = -workcount.For(name).Count(catalogRoot.ID)
		}
		event()
		read()
		for _, name := range walks {
			done[name] += workcount.For(name).Count(catalogRoot.ID)
		}
		return done
	}
	read()
	for _, kind := range repochangetest.Kinds() {
		done := work(func() { repochangetest.Publish(t, repochange.Event{ProjectDir: root, Kind: kind}) })
		for _, name := range walks {
			if kind.LeavesTree() && done[name] != 0 {
				t.Errorf("event kind %d caused %d %s", kind, done[name], name)
			}
			if kind == repochange.WorktreeChanged && done[name] == 0 {
				t.Errorf("a changed tree caused no %s", name)
			}
		}
	}
}
