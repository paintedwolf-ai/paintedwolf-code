package app

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
)

// openDocumentState brings the open a.txt, saved as "saved\n", into a state.
// shown is what a command then reads at the path; nil means there is no file.
type openDocumentState struct {
	arrange func(t *testing.T, f *revisionFixture, id string)
	shown   []byte
}

func openDocumentStates() map[string]openDocumentState {
	typed := func(t *testing.T, f *revisionFixture, _ string) { f.personTypes(t, t.Context(), "a.txt", "typed\n") }
	remove := func(t *testing.T, f *revisionFixture, id string) {
		testutil.FailErr(t, "delete the file", os.Remove(filepath.Join(f.root, "a.txt")))
		f.observesDisk(t, id)
	}
	return map[string]openDocumentState{
		"saved":   {arrange: func(*testing.T, *revisionFixture, string) {}, shown: []byte("saved\n")},
		"dirty":   {arrange: typed, shown: []byte("typed\n")},
		"deleted": {arrange: remove},
		"deleted under typed text": {arrange: func(t *testing.T, f *revisionFixture, id string) {
			typed(t, f, id)
			remove(t, f, id)
		}, shown: []byte("typed\n")},
		// The text equals the last saved one, and no file holds it.
		"deleted under a held agent edit": {arrange: func(t *testing.T, f *revisionFixture, id string) {
			testutil.FailErr(t, "hold the save", os.Chmod(f.root, 0o555))
			err := f.exactWrite(t, "a.txt", testutil.EncodeTextFixture(t, "saved\n", textfile.UTF8BOM))
			testutil.FailErr(t, "release the folder", os.Chmod(f.root, 0o755))
			var unpublished *native.UnpublishedWrite
			if !errors.As(err, &unpublished) {
				t.Fatalf("held write: %v", err)
			}
			remove(t, f, id)
		}, shown: []byte("saved\n")},
		// The file is no longer text, so commands get its bytes.
		"diverged": {arrange: func(t *testing.T, f *revisionFixture, id string) {
			typed(t, f, id)
			testutil.FailErr(t, "write outside", os.WriteFile(filepath.Join(f.root, "a.txt"), []byte("outside\xff\n"), 0o644))
			f.observesDisk(t, id)
		}, shown: []byte("outside\xff\n")},
	}
}

func (f *revisionFixture) observesDisk(t *testing.T, id string) {
	t.Helper()
	_, err := f.service.ObserveDisk(t.Context(), f.project, id, "")
	testutil.FailErr(t, "observe the file", err)
}

// An append and an overwrite mean the same path a read and a search show,
// whatever became of the open document's file.
func TestCommandsAgreeOnAnOpenDocumentInEveryState(t *testing.T) {
	const added = "added\n"
	for name, state := range openDocumentStates() {
		for _, appends := range []bool{true, false} {
			t.Run(map[bool]string{true: "append/", false: "overwrite/"}[appends]+name, func(t *testing.T) {
				f := newRevisionFixture(t, map[string]string{"a.txt": "saved\n"})
				doc, _, err := f.adapter.OpenDocument(t.Context(), f.project.ID, f.project.SourceBranch, f.rootID, "a.txt")
				testutil.FailErr(t, "open", err)
				state.arrange(t, f, doc.ID)

				read, err := f.revisions.CaptureBytes(t.Context(), f.tctx, "a.txt", 1<<20)
				if state.shown == nil {
					if err == nil || (!errors.Is(err, fs.ErrNotExist) && toolrejection.AsToolReject(err) == nil) {
						t.Fatalf("read %q, %v; want no file", read.Bytes, err)
					}
				} else {
					testutil.FailErr(t, "read", err)
					if string(read.Bytes) != string(state.shown) {
						t.Fatalf("read %q, want %q", read.Bytes, state.shown)
					}
					read.Close()
				}
				abs := filepath.Join(f.root, "a.txt")
				searched, open := sourceview.DraftsFor(t.Context(), f.tctx).Lookup(abs)
				if !open {
					searched, _ = os.ReadFile(abs)
				}
				if string(searched) != string(state.shown) {
					t.Errorf("a search reads %q, want %q", searched, state.shown)
				}
				current, err := f.service.ResolveSourceSnapshot(t.Context(), f.project, projectsource.SourceReadRequest{RootID: f.rootID, Path: "a.txt"}, editordoc.ObserveCurrent)
				if (err == nil) != (state.shown != nil) && name != "diverged" {
					t.Errorf("the source reader finds a file: %v (%v)", err == nil, err)
				}
				if err == nil && current.Document != nil && name != "diverged" && current.Document.Draft != string(state.shown) {
					t.Errorf("the source reader shows %q, want %q", current.Document.Draft, state.shown)
				}

				destination, err := f.revisions.CaptureDestination(t.Context(), f.tctx, "a.txt")
				testutil.FailErr(t, "capture destination", err)
				var reviewed []tools.FileChange
				f.tctx.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
					reviewed = append(reviewed, changes...)
					return nil
				}
				_, err = f.write.Apply(t.Context(), native.WriteInput{Path: "a.txt", Exact: true, Append: appends, Bytes: []byte(added),
					Admission: native.WriteExecutionPinned, Destination: destination}, f.tctx)
				testutil.FailErr(t, "write", err)
				want := added
				if appends {
					want = string(state.shown) + added
				}
				if got := f.disk(t, "a.txt"); got != want {
					t.Errorf("a.txt holds %q, want %q", got, want)
				}
				before := ""
				if state.shown != nil {
					before = textfile.SHA256(state.shown)
				}
				if len(reviewed) != 1 || reviewed[0].Preview.BeforeSHA256 != before || reviewed[0].Preview.AfterSHA256 != textfile.SHA256([]byte(want)) {
					t.Errorf("reviewed as %+v", reviewed)
				}
			})
		}
	}
}
