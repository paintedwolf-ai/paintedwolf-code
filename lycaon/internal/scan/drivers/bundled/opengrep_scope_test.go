package bundleddriver

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestOpenGrepTargetsDoNotExposeExcludedAncestorNames(t *testing.T) {
	root := filepath.Join(t.TempDir(), "build", "project")
	projection := filepath.Join(filepath.Dir(root), "private-output", "embedded")
	for _, dir := range []string{root, projection} {
		testutil.FailErr(t, "create scan directory", os.MkdirAll(dir, 0o700))
	}
	paths := []string{root, filepath.Join(root, "src", "main.rs"), filepath.Join("src", "main.rs"), projection}
	got, err := opengrepRelativeTargets(root, paths)
	testutil.FailErr(t, "scope scanner arguments to its project working directory", err)
	want := []string{".", filepath.Join("src", "main.rs"), filepath.Join("src", "main.rs"), filepath.Join("..", "private-output", "embedded")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("scanner target scope = %#v, want %#v", got, want)
	}
	if paths[0] != root || paths[3] != projection {
		t.Fatal("scanner invocation changed its caller's authorized target identities")
	}
}

// A temporary folder may be reached through a link, as on macOS, and then lies
// at another depth than its name says.
func TestOpenGrepTargetOutsideALinkedProjectIsReachable(t *testing.T) {
	base := t.TempDir()
	physical := filepath.Join(base, "volume", "deep", "er", "project")
	projection := filepath.Join(base, "state", "run", "embedded")
	for _, dir := range []string{physical, projection} {
		testutil.FailErr(t, "create scan directory", os.MkdirAll(dir, 0o700))
	}
	link := filepath.Join(base, "link")
	testutil.FailErr(t, "link to the project's parent", os.Symlink(filepath.Dir(physical), link))

	got, err := opengrepRelativeTargets(filepath.Join(link, "project"), []string{projection})
	testutil.FailErr(t, "relate the target", err)
	if filepath.IsAbs(got[0]) {
		t.Fatalf("target %q names the project's ancestors", got[0])
	}
	want, err := os.Stat(projection)
	testutil.FailErr(t, "stat target", err)
	reached, err := os.Stat(filepath.Join(physical, got[0]))
	testutil.FailErr(t, "follow the target from the working directory", err)
	if !os.SameFile(want, reached) {
		t.Fatalf("target %q leads elsewhere", got[0])
	}
}

func TestOpenGrepRejectsMissingTargetScope(t *testing.T) {
	if _, err := opengrepRelativeTargets("", []string{"."}); err == nil {
		t.Fatal("missing project working directory accepted")
	}
	if _, err := opengrepRelativeTargets(t.TempDir(), []string{""}); err == nil {
		t.Fatal("empty target expanded into project-wide coverage")
	}
}
