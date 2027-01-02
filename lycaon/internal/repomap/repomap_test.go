package repomap

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Only the host's own metadata is passed over: dependencies and hidden folders
// hold source like any other.
func TestWalkSourceFilesVisitsProjectSourceAtAnyPath(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"top.go", "node_modules/pkg/dep.go", ".project/generated/schema.go", settingsoverlay.DirName() + "/rules/config.go"} {
		file := filepath.Join(root, filepath.FromSlash(name))
		testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(file), 0o755))
		testutil.FailErr(t, "write source", os.WriteFile(file, []byte("package p\n"), 0o644))
	}
	walk := func(limit int) (visited []string, stats SourceWalkStats) {
		stats, err := WalkSourceFiles(t.Context(), SourceWalkOptions{Root: root, Recursive: true, MaxFiles: limit}, func(rel, _ string) error {
			visited = append(visited, rel)
			return nil
		})
		testutil.FailErr(t, "walk source files", err)
		return visited, stats
	}
	visited, stats := walk(0)
	slices.Sort(visited)
	if want := []string{".project/generated/schema.go", "node_modules/pkg/dep.go", "top.go"}; !slices.Equal(visited, want) || stats.FilesCapHit {
		t.Fatalf("visited %v (stats %+v), want %v", visited, stats, want)
	}
	if visited, stats = walk(2); len(visited) != 2 || !stats.FilesCapHit {
		t.Fatalf("visited %v (stats %+v), want the limit of 2 reported", visited, stats)
	}
}
