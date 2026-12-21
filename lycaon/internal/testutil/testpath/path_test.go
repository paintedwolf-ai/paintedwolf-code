package testpath_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil/testpath"
)

func TestSourceIdentitySurvivesDirectoryChanges(t *testing.T) {
	t.Chdir(t.TempDir())
	root := testpath.ModuleRoot()
	file := testpath.CallerFile()
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("locate fixture source: %v", err)
	}
	const name = "internal/testutil/testpath/path_test.go"
	for _, frame := range []string{file, "github.com/lycaon/lycaon/" + name} {
		if got, ok := testpath.ModuleRelative(root, frame); !ok || got != name {
			t.Fatalf("frame %q resolved to %q, local=%v", frame, got, ok)
		}
	}
	for _, frame := range []string{
		filepath.Join(filepath.Dir(root), "internal", "other.go"),
		"internal/other.go",
		"github.com/lycaon/lycaon-other/internal/other.go",
		"github.com/lycaon/lycaon/internal/../other.go",
	} {
		if got, ok := testpath.ModuleRelative(root, frame); ok {
			t.Fatalf("accepted unrelated frame %q as %q", frame, got)
		}
	}
}
