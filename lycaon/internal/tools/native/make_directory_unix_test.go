//go:build darwin || linux

package native

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A second call finds the folder and changes nothing, so the first one has to
// give it its mode even when it could not confirm that the folder is stored.
func TestAFolderMadeWithoutConfirmationHasItsMode(t *testing.T) {
	root := t.TempDir()
	unconfirmed := errors.New("folder above was not stored")
	mkdir := func(loc fseffect.Location, mode os.FileMode) (int, error) {
		made, err := fseffect.MkdirAll(loc, mode)
		if made > 0 {
			err = errors.Join(err, unconfirmed)
		}
		return made, err
	}
	mode := os.FileMode(0o777)
	if made, err := makeDirectory(mkdir, fseffect.Location{Root: root, Rel: "shared"}, &mode, true); made != 1 || !errors.Is(err, unconfirmed) {
		t.Fatalf("made %d folders: %v", made, err)
	}
	info, err := os.Stat(filepath.Join(root, "shared"))
	testutil.FailErr(t, "stat folder", err)
	if info.Mode().Perm() != mode {
		t.Fatalf("folder has mode %o, want %o", info.Mode().Perm(), mode)
	}
}
