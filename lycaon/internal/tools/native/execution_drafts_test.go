package native

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

// An operation on a path saves the person's drafts there and beneath it, and
// leaves drafts elsewhere unsaved.
func TestSaveDraftsSavesDraftsAtAndBeneathThePath(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "directory", os.Mkdir(filepath.Join(dir, "dir"), 0o755))
	for _, name := range []string{"dir/a.txt", "dir/b.txt", "other.txt"} {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(dir, name), []byte("saved\n"), 0o644))
	}
	docs := &fakeEditorDocuments{docs: map[string]*tools.EditorDocumentText{
		"r1/dir/a.txt": openDoc("doc-a", "typed a\n", true),
		"r1/dir/b.txt": openDoc("doc-b", "typed b\n", true),
		"r1/other.txt": openDoc("doc-other", "typed other\n", true),
	}}
	revisions := ExecutionRevisions{Boundary: nativefixture.Boundary(t)}
	tctx := editorCtx(dir, docs)
	testutil.FailErr(t, "save one path", revisions.SaveDrafts(t.Context(), tctx, filepath.Join(dir, "dir", "a.txt"), false))
	if !docs.docs["r1/dir/a.txt"].IsItsFile || docs.docs["r1/dir/b.txt"].IsItsFile {
		t.Fatalf("one path saved %+v and %+v", docs.docs["r1/dir/a.txt"], docs.docs["r1/dir/b.txt"])
	}
	testutil.FailErr(t, "save subtree", revisions.SaveDrafts(t.Context(), tctx, filepath.Join(dir, "dir"), true))
	if !docs.docs["r1/dir/b.txt"].IsItsFile || docs.docs["r1/other.txt"].IsItsFile {
		t.Fatalf("subtree saved %+v; outside it %+v", docs.docs["r1/dir/b.txt"], docs.docs["r1/other.txt"])
	}
}

type divergedDiskDocuments struct {
	*fakeEditorDocuments
	diskSHA    string
	diskAbsent bool
}

func (d *divergedDiskDocuments) SaveForAgentOperation(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string, descendants bool, call tools.EditorAgentCall) error {
	return d.VisitUnsavedDocuments(ctx, projectID, branch, rootID, path, descendants, func(state tools.EditorDocumentState) error {
		doc := d.docs[state.RootID+"/"+state.Path]
		if doc.Diverged {
			return &tools.EditorFileChanged{RootID: state.RootID, Path: state.Path, BaseSHA256: doc.BaseSHA256, DiskSHA256: d.diskSHA, DiskAbsent: d.diskAbsent}
		}
		return d.fakeEditorDocuments.SaveForAgentOperation(ctx, projectID, branch, rootID, path, descendants, call)
	})
}

// A draft held over a file that changed outside it is a revision conflict that
// names both revisions, distinguishing rewritten disk bytes from an absent file.
func TestSaveDraftsRefusesAFileChangedOutsideItsDocument(t *testing.T) {
	outside := []byte("outside\n")
	outsideSHA := textfile.SHA256(outside)
	for _, tc := range []struct {
		name       string
		diskSHA    string
		diskAbsent bool
		wantMode   toolcontract.ExecutionRevisionMode
	}{
		{name: "rewritten on disk", diskSHA: outsideSHA, diskAbsent: false, wantMode: toolcontract.PublishedDiskRevision},
		{name: "absent on disk", diskSHA: "", diskAbsent: true, wantMode: toolcontract.AbsentRevision},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if !tc.diskAbsent {
				testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dir, "a.txt"), outside, 0o644))
			}
			doc := openDoc("doc-a", "typed\n", true)
			doc.Diverged, doc.BaseSHA256 = true, strings.Repeat("b", 64)
			baseDocs := &fakeEditorDocuments{docs: map[string]*tools.EditorDocumentText{"r1/a.txt": doc}}
			tctx := editorCtx(dir, baseDocs)
			tctx.Source.EditorDocuments = &divergedDiskDocuments{fakeEditorDocuments: baseDocs, diskSHA: tc.diskSHA, diskAbsent: tc.diskAbsent}
			revisions := ExecutionRevisions{Boundary: nativefixture.Boundary(t)}
			err := revisions.SaveDrafts(t.Context(), tctx, filepath.Join(dir, "a.txt"), false)
			var conflict *ExecutionRevisionConflict
			if !errors.As(err, &conflict) || conflict.Pinned.Mode != toolcontract.PublishedDiskRevision || conflict.Pinned.DiskSHA256 != doc.BaseSHA256 || conflict.Current.Mode != tc.wantMode || conflict.Current.DiskSHA256 != tc.diskSHA || conflict.Current.ContentSHA256 != tc.diskSHA {
				t.Fatalf("conflict = %+v (err=%v)", conflict, err)
			}
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code != policycode.CommandRevisionConflict || reject.Data["expected_revision"] == nil || reject.Data["observed_revision"] == nil {
				t.Fatalf("reject=%+v", reject)
			}
			if baseDocs.docs["r1/a.txt"].IsItsFile {
				t.Fatal("the draft was saved over the outside change")
			}
		})
	}
}

type destinationDocuments struct {
	*fakeEditorDocuments
	opens int
}

func (d *destinationDocuments) OpenDocument(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string) (tools.EditorDocumentText, bool, error) {
	d.opens++
	return d.fakeEditorDocuments.OpenDocument(ctx, projectID, branch, rootID, path)
}

func TestCaptureDestinationPinsTheRevisionItOpened(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "out.txt")
	testutil.FailErr(t, "write destination", os.WriteFile(path, []byte("saved\n"), 0o644))
	doc := openDoc("doc-out", "typed\n", true)
	docs := &destinationDocuments{fakeEditorDocuments: &fakeEditorDocuments{
		docs: map[string]*tools.EditorDocumentText{"r1/out.txt": doc},
	}}
	drafts := tools.NewProgramDrafts("command", nil)
	ctx, release := tools.WithDraftPins(tools.WithProgramDrafts(t.Context(), drafts))
	t.Cleanup(release)
	revisions := ExecutionRevisions{Boundary: nativefixture.Boundary(t)}
	tc := editorCtx(dir, docs.fakeEditorDocuments)
	tc.Source.EditorDocuments = docs
	pin, err := revisions.CaptureDestination(ctx, tc, path)
	testutil.FailErr(t, "capture destination", err)
	if docs.opens != 1 || pin.DocumentRevision != doc.Revision || !drafts.Pinned(doc.ID, pin.DocumentRevision) {
		t.Fatalf("opened %d times, captured %+v, pinned: %v", docs.opens, pin, drafts.Pinned(doc.ID, pin.DocumentRevision))
	}
	release()
	if drafts.Pinned(doc.ID, pin.DocumentRevision) {
		t.Fatal("settled destination still pinned")
	}
}
