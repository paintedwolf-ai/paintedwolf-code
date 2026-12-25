package editordoc

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestOpeningSendsAReplicaOnlyWhatItLacks(t *testing.T) {
	db := testdbfixture.Open(t, "store.db")
	root := t.TempDir()
	projectID, rootID := testdbseed.DefaultProjectID, uuid.NewString()
	testdbseed.InsertProjectRootWithID(t, db, projectID, rootID, root)
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(root, "a.txt"), []byte("saved\n"), 0o644))
	p := &project.Project{ID: projectID, Roots: []project.Root{{ID: rootID, ProjectID: projectID, Path: root, IsPrimary: true}}}
	sourceHistory9 := sourceledger.New(db, t.TempDir(), sourceledger.Timing{})
	service := New(NewStore(db), sourceHistory9, sourceHistory9.History, fixedRoots{p: p}, documentcore.New)
	closeServiceAtCleanup(t, service)
	document, err := service.Open(t.Context(), p, "a.txt", rootID, "", "window", nil)
	testutil.FailErr(t, "open source", err)
	document, err = service.ReplaceSnapshot(t.Context(), document.ID, projectID, SnapshotReplacement{DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: document.Revision}, Content: "draft\n", EOL: "lf"})
	testutil.FailErr(t, "replace draft", err)
	reopened, err := service.Open(t.Context(), p, "a.txt", rootID, "", "another-window", nil)
	testutil.FailErr(t, "reopen source", err)
	if reopened.BaseContent != "saved\n" || reopened.Draft != "draft\n" || reopened.ID != document.ID {
		t.Fatalf("reopened document %+v", reopened)
	}
	// A replica of another epoch gets the full snapshot.
	for epoch, narrowed := range map[int64]bool{reopened.Epoch: true, reopened.Epoch + 1: false} {
		again, err := service.Open(t.Context(), p, "a.txt", rootID, "", "window", &Retained{DocumentID: document.ID, Epoch: epoch, Vector: reopened.StateVector})
		testutil.FailErr(t, "reopen with a retained replica", err)
		if (len(again.CRDTUpdate) < len(reopened.CRDTUpdate)) != narrowed {
			t.Fatalf("epoch %d of %d received %d bytes, the full snapshot has %d", epoch, reopened.Epoch, len(again.CRDTUpdate), len(reopened.CRDTUpdate))
		}
	}
}

func TestOpeningABinaryFileLeavesNoDocument(t *testing.T) {
	db := testdbfixture.Open(t, "store.db")
	root := t.TempDir()
	projectID, rootID := testdbseed.DefaultProjectID, uuid.NewString()
	testdbseed.InsertProjectRootWithID(t, db, projectID, rootID, root)
	testutil.FailErr(t, "write binary", os.WriteFile(filepath.Join(root, "data.bin"), []byte{0, 1, 2, 3}, 0o644))
	p := &project.Project{ID: projectID, Roots: []project.Root{{ID: rootID, ProjectID: projectID, Path: root, IsPrimary: true}}}
	sourceHistory10 := sourceledger.New(db, t.TempDir(), sourceledger.Timing{})
	service := New(NewStore(db), sourceHistory10, sourceHistory10.History, fixedRoots{p: p}, documentcore.New)
	closeServiceAtCleanup(t, service)
	if _, err := service.Open(t.Context(), p, "data.bin", rootID, "", "window", nil); !errors.Is(err, projectsource.ErrSourceBinary) {
		t.Fatalf("opening a binary file: %v", err)
	}
	var documents int
	testutil.FailErr(t, "count documents", db.QueryRowContext(t.Context(), `SELECT count(*) FROM editor_documents`).Scan(&documents))
	if documents != 0 {
		t.Fatalf("a binary file left %d documents", documents)
	}
}

func TestOpenRejectsDirectoryPath(t *testing.T) {
	db := testdbfixture.Open(t, "store.db")
	root := t.TempDir()
	testutil.FailErr(t, "mkdir", os.Mkdir(filepath.Join(root, "src"), 0o755))
	projectID, rootID := testdbseed.DefaultProjectID, uuid.NewString()
	testdbseed.InsertProjectRootWithID(t, db, projectID, rootID, root)
	p := &project.Project{ID: projectID, Roots: []project.Root{{ID: rootID, ProjectID: projectID, Path: root, IsPrimary: true}}}
	sourceHistory := sourceledger.New(db, t.TempDir(), sourceledger.Timing{})
	service := New(NewStore(db), sourceHistory, sourceHistory.History, fixedRoots{p: p}, documentcore.New)
	closeServiceAtCleanup(t, service)

	for _, dirPath := range []string{".", "src"} {
		_, err := service.Open(t.Context(), p, dirPath, rootID, "", "window", nil)
		if !errors.Is(err, projectsource.ErrSourceIsDirectory) {
			t.Fatalf("Open(%q) err = %v, want ErrSourceIsDirectory", dirPath, err)
		}
		_, ok, err := service.OpenText(t.Context(), projectID, "", rootID, dirPath)
		if ok || !errors.Is(err, projectsource.ErrSourceIsDirectory) {
			t.Fatalf("OpenText(%q) ok = %v, err = %v, want ok=false and ErrSourceIsDirectory", dirPath, ok, err)
		}
	}
}
