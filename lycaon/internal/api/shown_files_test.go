//go:build darwin || linux

package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/editordoc/editordoctest"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/viewstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// The open file shows what the disk holds although the file watcher loses every
// event.
func TestOpenFileMatchesTheDiskWithoutFileEvents(t *testing.T) {
	database := testdbfixture.Open(t, "editor.db")
	var documents *editordoc.Service
	srv := newTestServer(t, func(d *Dependencies) {
		ledger := sourceledger.New(database, t.TempDir(), sourceledger.Timing{})
		documents = editordoc.New(editordoctest.NewStore(database), ledger, ledger.History, d.Core.Projects, documentcore.New)
		d.Source.EditorDocuments = documents
		d.Source.ProjectViews = viewstate.New(nil)
	})
	root := t.TempDir()
	repochangetest.ControlStream(t, root, repochange.SettleUnproven)
	p, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, root)
	testutil.FailErr(t, "create project", err)
	testdbseed.InsertProjectRootWithID(t, database, p.ID, p.Roots[0].ID, root)
	file := filepath.Join(root, "notes.txt")
	testutil.FailErr(t, "write file", os.WriteFile(file, []byte("opened"), 0o600))
	srv.Sources.Watch.EnsureSourceWatch(t.Context(), p.ID)
	t.Cleanup(func() { sourcefeed.StopProjectWatch(context.Background(), p.ID) })
	document, err := documents.Open(t.Context(), p, "notes.txt", p.Roots[0].ID, "", "window", nil)
	testutil.FailErr(t, "open document", err)
	testutil.FailErr(t, "change before the window reports it", os.WriteFile(file, []byte("already changed"), 0o600))
	testutil.FailErr(t, "report the open file", srv.Sources.Editor.ProjectViews.Replace(p.ID, uuid.NewString(),
		wire.ReplaceProjectViewRequest{ClientID: "window", Editor: &wire.ViewReportEditor{DocumentID: document.ID}}))
	srv.Sources.Editor.OnViewReplaced(t.Context())

	shows := func(what string, matches func(*editordoc.Document) bool) {
		t.Helper()
		testutil.WaitFor(t, "the open file shows "+what, func() bool {
			current, err := documents.CurrentSnapshot(t.Context(), p.ID, document.ID)
			testutil.FailErr(t, "read document", err)
			return matches(current)
		})
	}
	text := func(want string) func(*editordoc.Document) bool {
		return func(d *editordoc.Document) bool { return !d.Absent && d.Draft == want }
	}
	shows("the earlier change", text("already changed"))
	testutil.FailErr(t, "write in place", os.WriteFile(file, []byte("in place"), 0o600))
	shows("a write", text("in place"))
	next := filepath.Join(root, "next")
	testutil.FailErr(t, "replace the file", errors.Join(os.WriteFile(next, []byte("replaced"), 0o600), os.Rename(next, file)))
	shows("another file under its name", text("replaced"))
	testutil.FailErr(t, "write the replacement", os.WriteFile(file, []byte("replaced twice"), 0o600))
	shows("a write to that file", text("replaced twice"))
	testutil.FailErr(t, "delete the file", os.Remove(file))
	shows("that it is gone", func(d *editordoc.Document) bool { return d.Absent })
	testutil.FailErr(t, "create the file again", os.WriteFile(file, []byte("back"), 0o600))
	shows("the new file", text("back"))
}
