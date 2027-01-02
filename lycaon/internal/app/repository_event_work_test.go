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
	"github.com/lycaon/lycaon/internal/workcount"
)

func TestEventsOutsideTheTreeWalkNoProject(t *testing.T) {
	_, root := buildWithWorkspace(t, func(root string) {
		repochangetest.ControlStream(t, root, repochange.SettleQuiet)
		testutil.FailErr(t, "make source folder", os.Mkdir(filepath.Join(root, "src"), 0o700))
		testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(root, "src", "a.go"), []byte("package src\n"), 0o600))
	})
	catalogRoot := sourcecatalog.Root{ID: "repo", Path: root}
	read := func() {
		t.Helper()
		index, _, err := sourcecatalog.Process().Trees.OpenIndex(t.Context(), testdbseed.DefaultProjectID, catalogRoot, 10*time.Second)
		testutil.FailErr(t, "read source index", err)
		testutil.FailErr(t, "close source index", index.Close())
	}
	walks := workcount.For("catalog_walks_started")
	read()
	for _, kind := range repochangetest.Kinds() {
		before := walks.Count(catalogRoot.ID)
		repochangetest.Publish(t, repochange.Event{ProjectDir: root, Kind: kind})
		read()
		done := walks.Count(catalogRoot.ID) - before
		if kind.LeavesTree() && done != 0 {
			t.Errorf("event kind %d caused %d catalog walks", kind, done)
		}
		if kind == repochange.WorktreeChanged && done == 0 {
			t.Error("a changed tree caused no catalog walk")
		}
	}
}
