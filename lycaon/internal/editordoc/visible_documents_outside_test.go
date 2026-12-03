//go:build darwin || linux

package editordoc

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestVisibleDocumentsIncludeFilesBeyondEveryRoot(t *testing.T) {
	f := newExternalFixture(t, nil)
	folder, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve outside folder", err)
	name := filepath.Join(folder, "outside.txt")
	testutil.FailErr(t, "write outside file", os.WriteFile(name, []byte("text\n"), 0o600))
	rel, ok := projectroot.OutsideRel(name)
	if !ok {
		t.Fatal("fixture lacks an outside address")
	}
	rootID, err := db.New(f.store.db).GetProjectOutsideRootID(t.Context(), f.project.ID)
	testutil.FailErr(t, "resolve outside namespace", err)
	f.project.Outside = project.Root{ID: rootID, Path: projectroot.OutsidePath, Kind: project.RootKindOutside}
	d, err := f.service.Open(t.Context(), project.WithOutside(f.project), rel, rootID, "", "window:main", nil)
	testutil.FailErr(t, "open outside file", err)

	got := visible(t, f, uuid.NewString(), EditorShown{ClientID: "window:main", DocumentID: d.ID})
	if len(got) != 1 || got[0].RootID != rootID || got[0].FileID != d.FileID || got[0].Path != rel {
		t.Fatalf("visible documents = %+v; want %s in the outside namespace", got, rel)
	}
}
