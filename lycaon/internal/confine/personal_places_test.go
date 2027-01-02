package confine_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Preparing and describing a boundary reads no closed folder. Its file rules do,
// once, and hold what was read from then on.
func TestClosedFoldersAreReadWithTheFileRules(t *testing.T) {
	admissiontest.Require(t)
	home, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve the home folder", err)
	t.Setenv("HOME", home)
	letters, project := filepath.Join(home, "Documents"), filepath.Join(home, "project")
	for _, dir := range []string{letters, project} {
		testutil.FailErr(t, "create folder", os.MkdirAll(dir, 0o700))
	}
	readings, closed := 0, []string(nil)
	request := confine.Request{Roots: []string{project}, PersonalPlaces: confine.ReadPersonalPlaces(func() ([]string, []string) {
		readings++
		return closed, nil
	})}
	for _, caller := range []string{"policy", "launch"} {
		if _, ok := confine.ConfinementFor(request, caller); !ok || readings != 0 {
			t.Fatalf("boundary for %s prepared = %v after %d readings", caller, ok, readings)
		}
	}
	box, _ := confine.DefaultConfinement(request)
	closed = []string{letters}
	letter := filepath.Join(letters, "letter.txt")
	for range 2 {
		if verdict := confine.BoundaryOf(box).Filesystem.Verdict(confine.AccessRead, letter); verdict.Allowed || verdict.Layer != confine.FloorPersonalPlace {
			t.Fatalf("the boundary decided %+v for a file in a closed folder", verdict)
		}
		closed = nil
	}
	if readings != 1 {
		t.Fatalf("the closed folders were read %d times", readings)
	}
}
