package scratch_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The copy refuses on its own what appeared after the start was checked.
func TestFailedHandoverLeavesNothingStaged(t *testing.T) {
	state := t.TempDir()
	folders := scratch.New(state)
	folders.BindNames(sessionNames{sessions: map[string]string{"giver": "id"}})
	dirs, err := folders.Ensure("giver")
	testutil.FailErr(t, "prepare scratch", err)
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dirs.Scratch, "first"), []byte("text"), 0o600))
	testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(dirs.Scratch, "folder"), 0o700))
	testutil.FailErr(t, "link", os.Symlink("../first", filepath.Join(dirs.Scratch, "folder", "out")))
	for second, refused := range map[string]func(error) bool{
		"absent": func(err error) bool { return errors.Is(err, fs.ErrNotExist) },
		"folder": func(err error) bool {
			var link *scratch.HandoverLinkError
			return errors.As(err, &link) && link.Link == "folder/out"
		},
	} {
		err = folders.StageHandover(t.Context(), "id", "job", []scratch.HandoverEntry{{Name: "first", Source: "first"}, {Name: second, Source: second}})
		if !refused(err) {
			t.Fatalf("stage %s = %v", second, err)
		}
		if _, err := os.Lstat(filepath.Join(state, enginepaths.ScratchHandoverDirName, "job")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("partial copy remains: %v", err)
		}
	}
}
