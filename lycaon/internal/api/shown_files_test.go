//go:build darwin || linux

package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/editordoc/editordoctest"
	"github.com/lycaon/lycaon/internal/project"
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
	personID := uuid.NewString()
	testutil.FailErr(t, "report the open file", srv.Sources.Editor.ProjectViews.Replace(p.ID, personID,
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

	// Delete while the tab is hidden: switch to another file and wait for its
	// change to show so we know the first file left s.files and was disarmed.
	other := filepath.Join(root, "other.txt")
	testutil.FailErr(t, "write other.txt", os.WriteFile(other, []byte("initial"), 0o600))
	otherDoc, err := documents.Open(t.Context(), p, "other.txt", p.Roots[0].ID, "", "window", nil)
	testutil.FailErr(t, "open other.txt", err)
	testutil.FailErr(t, "change other.txt before switch", os.WriteFile(other, []byte("switched"), 0o600))
	testutil.FailErr(t, "switch window to other.txt", srv.Sources.Editor.ProjectViews.Replace(p.ID, personID,
		wire.ReplaceProjectViewRequest{ClientID: "window", Editor: &wire.ViewReportEditor{DocumentID: otherDoc.ID}}))
	srv.Sources.Editor.OnViewReplaced(t.Context())
	testutil.WaitFor(t, "other.txt shows switched", func() bool {
		current, err := documents.CurrentSnapshot(t.Context(), p.ID, otherDoc.ID)
		testutil.FailErr(t, "read other document", err)
		return !current.Absent && current.Draft == "switched"
	})
	testutil.FailErr(t, "delete while hidden", os.Remove(file))
	testutil.FailErr(t, "show the deleted file again", srv.Sources.Editor.ProjectViews.Replace(p.ID, personID,
		wire.ReplaceProjectViewRequest{ClientID: "window", Editor: &wire.ViewReportEditor{DocumentID: document.ID}}))
	srv.Sources.Editor.OnViewReplaced(t.Context())
	shows("deleted while hidden", func(d *editordoc.Document) bool { return d.Absent })

	// Deletion as the first change before the window ever reports the file.
	firstGone := filepath.Join(root, "gone-first.txt")
	testutil.FailErr(t, "write gone-first.txt", os.WriteFile(firstGone, []byte("initial"), 0o600))
	docFirstGone, err := documents.Open(t.Context(), p, "gone-first.txt", p.Roots[0].ID, "", "window-2", nil)
	testutil.FailErr(t, "open gone-first.txt", err)
	testutil.FailErr(t, "delete before first report", os.Remove(firstGone))
	testutil.FailErr(t, "report already-deleted file", srv.Sources.Editor.ProjectViews.Replace(p.ID, uuid.NewString(),
		wire.ReplaceProjectViewRequest{ClientID: "window-2", Editor: &wire.ViewReportEditor{DocumentID: docFirstGone.ID}}))
	srv.Sources.Editor.OnViewReplaced(t.Context())
	testutil.WaitFor(t, "the open file shows deleted before first report", func() bool {
		current, err := documents.CurrentSnapshot(t.Context(), p.ID, docFirstGone.ID)
		testutil.FailErr(t, "read gone-first document", err)
		return current.Absent
	})
}

type flakyProjectRegistry struct {
	project.Registry
	mu         sync.Mutex
	failID     string
	failErr    error
	failRemain int
}

func (r *flakyProjectRegistry) failNext(projectID string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failID = projectID
	r.failErr = err
	r.failRemain = 1
}

func (r *flakyProjectRegistry) Get(ctx context.Context, id string) (*project.Project, error) {
	r.mu.Lock()
	if id == r.failID && r.failRemain > 0 {
		r.failRemain--
		err := r.failErr
		r.mu.Unlock()
		return nil, err
	}
	r.mu.Unlock()
	return r.Registry.Get(ctx, id)
}

func TestShownFileWatchSurvivesTransientProjectReadFailure(t *testing.T) {
	database := testdbfixture.Open(t, "editor-flaky.db")
	var documents *editordoc.Service
	var flaky *flakyProjectRegistry
	srv := newTestServer(t, func(d *Dependencies) {
		flaky = &flakyProjectRegistry{Registry: d.Core.Projects}
		d.Core.Projects = flaky
		ledger := sourceledger.New(database, t.TempDir(), sourceledger.Timing{})
		documents = editordoc.New(editordoctest.NewStore(database), ledger, ledger.History, d.Core.Projects, documentcore.New)
		d.Source.EditorDocuments = documents
		d.Source.ProjectViews = viewstate.New(nil)
	})

	root1 := t.TempDir()
	repochangetest.ControlStream(t, root1, repochange.SettleUnproven)
	p1, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, root1)
	testutil.FailErr(t, "create project 1", err)
	testdbseed.InsertProjectRootWithID(t, database, p1.ID, p1.Roots[0].ID, root1)
	srv.Sources.Watch.EnsureSourceWatch(t.Context(), p1.ID)
	t.Cleanup(func() { sourcefeed.StopProjectWatch(context.Background(), p1.ID) })

	root2 := t.TempDir()
	repochangetest.ControlStream(t, root2, repochange.SettleUnproven)
	p2, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, root2)
	testutil.FailErr(t, "create project 2", err)
	testdbseed.InsertProjectRootWithID(t, database, p2.ID, p2.Roots[0].ID, root2)
	srv.Sources.Watch.EnsureSourceWatch(t.Context(), p2.ID)
	t.Cleanup(func() { sourcefeed.StopProjectWatch(context.Background(), p2.ID) })

	firstPath := filepath.Join(root1, "first.txt")
	secondPath := filepath.Join(root1, "second.txt")
	testutil.FailErr(t, "write first.txt", os.WriteFile(firstPath, []byte("first-v1"), 0o600))
	testutil.FailErr(t, "write second.txt", os.WriteFile(secondPath, []byte("second-v1"), 0o600))

	firstDoc, err := documents.Open(t.Context(), p1, "first.txt", p1.Roots[0].ID, "", "win-1", nil)
	testutil.FailErr(t, "open first.txt", err)
	secondDoc, err := documents.Open(t.Context(), p1, "second.txt", p1.Roots[0].ID, "", "win-2", nil)
	testutil.FailErr(t, "open second.txt", err)

	testutil.FailErr(t, "change first.txt before first report", os.WriteFile(firstPath, []byte("first-armed"), 0o600))
	testutil.FailErr(t, "change second.txt before first report", os.WriteFile(secondPath, []byte("second-armed"), 0o600))
	testutil.FailErr(t, "report first.txt", srv.Sources.Editor.ProjectViews.Replace(p1.ID, uuid.NewString(),
		wire.ReplaceProjectViewRequest{ClientID: "win-1", Editor: &wire.ViewReportEditor{DocumentID: firstDoc.ID}}))
	testutil.FailErr(t, "report second.txt", srv.Sources.Editor.ProjectViews.Replace(p1.ID, uuid.NewString(),
		wire.ReplaceProjectViewRequest{ClientID: "win-2", Editor: &wire.ViewReportEditor{DocumentID: secondDoc.ID}}))
	srv.Sources.Editor.OnViewReplaced(t.Context())

	waitText := func(projectID, docID, want string) {
		t.Helper()
		testutil.WaitFor(t, "document shows "+want, func() bool {
			current, readErr := documents.CurrentSnapshot(t.Context(), projectID, docID)
			testutil.FailErr(t, "read document", readErr)
			return !current.Absent && current.Draft == want
		})
	}
	waitText(p1.ID, firstDoc.ID, "first-armed")
	waitText(p1.ID, secondDoc.ID, "second-armed")

	// Trigger a refresh where reading p1 fails transiently while p2 reports a
	// newly shown file so waiting on p2 guarantees refresh+Keep finished.
	probePath := filepath.Join(root2, "probe.txt")
	testutil.FailErr(t, "write probe.txt", os.WriteFile(probePath, []byte("probe-v1"), 0o600))
	probeDoc, err := documents.Open(t.Context(), p2, "probe.txt", p2.Roots[0].ID, "", "win-probe", nil)
	testutil.FailErr(t, "open probe.txt", err)
	testutil.FailErr(t, "change probe.txt", os.WriteFile(probePath, []byte("probe-v2"), 0o600))

	flaky.failNext(p1.ID, errors.New("transient project read error"))
	testutil.FailErr(t, "report probe.txt", srv.Sources.Editor.ProjectViews.Replace(p2.ID, uuid.NewString(),
		wire.ReplaceProjectViewRequest{ClientID: "win-probe", Editor: &wire.ViewReportEditor{DocumentID: probeDoc.ID}}))
	srv.Sources.Editor.OnViewReplaced(t.Context())
	waitText(p2.ID, probeDoc.ID, "probe-v2")

	// The watch on first.txt must still be armed after the transient read error.
	testutil.FailErr(t, "modify first.txt after transient failure", os.WriteFile(firstPath, []byte("first-after-error"), 0o600))
	waitText(p1.ID, firstDoc.ID, "first-after-error")
}

func TestOverlappingProjectsBothHearShownFileChanges(t *testing.T) {
	database := testdbfixture.Open(t, "editor-overlap.db")
	var documents *editordoc.Service
	srv := newTestServer(t, func(d *Dependencies) {
		ledger := sourceledger.New(database, t.TempDir(), sourceledger.Timing{})
		documents = editordoc.New(editordoctest.NewStore(database), ledger, ledger.History, d.Core.Projects, documentcore.New)
		d.Source.EditorDocuments = documents
		d.Source.ProjectViews = viewstate.New(nil)
	})

	parentRoot := t.TempDir()
	childRoot := filepath.Join(parentRoot, "sub")
	testutil.FailErr(t, "mkdir child root", os.MkdirAll(childRoot, 0o750))
	repochangetest.ControlStream(t, parentRoot, repochange.SettleUnproven)
	repochangetest.ControlStream(t, childRoot, repochange.SettleUnproven)

	pParent, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, parentRoot)
	testutil.FailErr(t, "create parent project", err)
	testdbseed.InsertProjectRootWithID(t, database, pParent.ID, pParent.Roots[0].ID, parentRoot)
	srv.Sources.Watch.EnsureSourceWatch(t.Context(), pParent.ID)
	t.Cleanup(func() { sourcefeed.StopProjectWatch(context.Background(), pParent.ID) })

	pChild, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, childRoot)
	testutil.FailErr(t, "create child project", err)
	testdbseed.InsertProjectRootWithID(t, database, pChild.ID, pChild.Roots[0].ID, childRoot)
	srv.Sources.Watch.EnsureSourceWatch(t.Context(), pChild.ID)
	t.Cleanup(func() { sourcefeed.StopProjectWatch(context.Background(), pChild.ID) })

	sharedPath := filepath.Join(childRoot, "shared.txt")
	otherPath := filepath.Join(childRoot, "other.txt")
	testutil.FailErr(t, "write shared.txt", os.WriteFile(sharedPath, []byte("initial-v1"), 0o600))
	testutil.FailErr(t, "write other.txt", os.WriteFile(otherPath, []byte("other-v1"), 0o600))

	parentDoc, err := documents.Open(t.Context(), pParent, "sub/shared.txt", pParent.Roots[0].ID, "", "win-parent", nil)
	testutil.FailErr(t, "open parent doc", err)
	childDoc, err := documents.Open(t.Context(), pChild, "shared.txt", pChild.Roots[0].ID, "", "win-child", nil)
	testutil.FailErr(t, "open child doc", err)
	childOtherDoc, err := documents.Open(t.Context(), pChild, "other.txt", pChild.Roots[0].ID, "", "win-child", nil)
	testutil.FailErr(t, "open child other doc", err)

	testutil.FailErr(t, "change shared.txt before first report", os.WriteFile(sharedPath, []byte("armed-initial"), 0o600))
	parentPerson := uuid.NewString()
	childPerson := uuid.NewString()
	testutil.FailErr(t, "report parent view", srv.Sources.Editor.ProjectViews.Replace(pParent.ID, parentPerson,
		wire.ReplaceProjectViewRequest{ClientID: "win-parent", Editor: &wire.ViewReportEditor{DocumentID: parentDoc.ID}}))
	testutil.FailErr(t, "report child view", srv.Sources.Editor.ProjectViews.Replace(pChild.ID, childPerson,
		wire.ReplaceProjectViewRequest{ClientID: "win-child", Editor: &wire.ViewReportEditor{DocumentID: childDoc.ID}}))
	srv.Sources.Editor.OnViewReplaced(t.Context())

	waitText := func(projectID, docID, want string) {
		t.Helper()
		testutil.WaitFor(t, "document shows "+want, func() bool {
			current, readErr := documents.CurrentSnapshot(t.Context(), projectID, docID)
			testutil.FailErr(t, "read document", readErr)
			return !current.Absent && current.Draft == want
		})
	}
	waitText(pParent.ID, parentDoc.ID, "armed-initial")
	waitText(pChild.ID, childDoc.ID, "armed-initial")

	// Both overlapping projects must hear a disk change to the same file.
	testutil.FailErr(t, "write v2", os.WriteFile(sharedPath, []byte("both-see-version-2"), 0o600))
	waitText(pParent.ID, parentDoc.ID, "both-see-version-2")
	waitText(pChild.ID, childDoc.ID, "both-see-version-2")

	// Hide the child window by switching it to other.txt; parent still hears v3.
	testutil.FailErr(t, "change other.txt", os.WriteFile(otherPath, []byte("other-switched-v2"), 0o600))
	testutil.FailErr(t, "switch child window to other.txt", srv.Sources.Editor.ProjectViews.Replace(pChild.ID, childPerson,
		wire.ReplaceProjectViewRequest{ClientID: "win-child", Editor: &wire.ViewReportEditor{DocumentID: childOtherDoc.ID}}))
	srv.Sources.Editor.OnViewReplaced(t.Context())
	waitText(pChild.ID, childOtherDoc.ID, "other-switched-v2")

	testutil.FailErr(t, "write v3 while child hidden", os.WriteFile(sharedPath, []byte("parent-sees-version-three"), 0o600))
	waitText(pParent.ID, parentDoc.ID, "parent-sees-version-three")

	// Show shared.txt in the child window again: it must be reported once and
	// catch up to v3, and both projects must hear a subsequent v4 change.
	testutil.FailErr(t, "show shared.txt in child again", srv.Sources.Editor.ProjectViews.Replace(pChild.ID, childPerson,
		wire.ReplaceProjectViewRequest{ClientID: "win-child", Editor: &wire.ViewReportEditor{DocumentID: childDoc.ID}}))
	srv.Sources.Editor.OnViewReplaced(t.Context())
	waitText(pChild.ID, childDoc.ID, "parent-sees-version-three")

	testutil.FailErr(t, "write v4", os.WriteFile(sharedPath, []byte("both-hear-version-four-final"), 0o600))
	waitText(pParent.ID, parentDoc.ID, "both-hear-version-four-final")
	waitText(pChild.ID, childDoc.ID, "both-hear-version-four-final")
}

func TestOpenFileNoticesRenamedParentAndAncestorFoldersWithoutFileEvents(t *testing.T) {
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

	ancestorDir := filepath.Join(root, "a")
	parentDir := filepath.Join(ancestorDir, "b")
	testutil.FailErr(t, "mkdir nested", os.MkdirAll(parentDir, 0o750))
	filePath := filepath.Join(parentDir, "deep.txt")
	testutil.FailErr(t, "write deep.txt", os.WriteFile(filePath, []byte("initial"), 0o600))

	srv.Sources.Watch.EnsureSourceWatch(t.Context(), p.ID)
	t.Cleanup(func() { sourcefeed.StopProjectWatch(context.Background(), p.ID) })

	doc, err := documents.Open(t.Context(), p, "a/b/deep.txt", p.Roots[0].ID, "", "window", nil)
	testutil.FailErr(t, "open deep.txt", err)
	testutil.FailErr(t, "change before report", os.WriteFile(filePath, []byte("armed"), 0o600))
	personID := uuid.NewString()
	testutil.FailErr(t, "report open file", srv.Sources.Editor.ProjectViews.Replace(p.ID, personID,
		wire.ReplaceProjectViewRequest{ClientID: "window", Editor: &wire.ViewReportEditor{DocumentID: doc.ID}}))
	srv.Sources.Editor.OnViewReplaced(t.Context())

	shows := func(what string, matches func(*editordoc.Document) bool) {
		t.Helper()
		testutil.WaitFor(t, "the open file shows "+what, func() bool {
			current, readErr := documents.CurrentSnapshot(t.Context(), p.ID, doc.ID)
			testutil.FailErr(t, "read document", readErr)
			return matches(current)
		})
	}
	text := func(want string) func(*editordoc.Document) bool {
		return func(d *editordoc.Document) bool { return !d.Absent && d.Draft == want }
	}
	shows("armed content", text("armed"))

	// Rename the direct parent folder while the ordinary watcher is silent.
	movedParent := filepath.Join(ancestorDir, "b-moved")
	testutil.FailErr(t, "rename parent folder", os.Rename(parentDir, movedParent))
	shows("absent after parent rename", func(d *editordoc.Document) bool { return d.Absent })

	// Restore the parent folder and update the file.
	testutil.FailErr(t, "restore parent folder", os.Rename(movedParent, parentDir))
	testutil.FailErr(t, "write after parent restore", os.WriteFile(filePath, []byte("after-parent-restore"), 0o600))
	shows("restored after parent rename", text("after-parent-restore"))

	// Rename a higher ancestor folder while the ordinary watcher is silent.
	movedAncestor := filepath.Join(root, "a-moved")
	testutil.FailErr(t, "rename ancestor folder", os.Rename(ancestorDir, movedAncestor))
	shows("absent after ancestor rename", func(d *editordoc.Document) bool { return d.Absent })

	// Restore the ancestor folder and update the file.
	testutil.FailErr(t, "restore ancestor folder", os.Rename(movedAncestor, ancestorDir))
	testutil.FailErr(t, "write after ancestor restore", os.WriteFile(filePath, []byte("after-ancestor-restore"), 0o600))
	shows("restored after ancestor rename", text("after-ancestor-restore"))
}
