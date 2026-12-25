package fspath

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFollowLinksResolvesALinkBeforeParentComponents(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	var err error
	outside, err = filepath.EvalSymlinks(outside)
	testutil.FailErr(t, "filepath.EvalSymlinks failed", err)
	inside := filepath.Join(outside, "inside")
	if err := os.Mkdir(inside, 0o755); err != nil {
		testutil.FailErr(t, "os.Mkdir failed", err)
	}
	if err := os.Symlink(inside, filepath.Join(root, "alias")); err != nil {
		testutil.FailErr(t, "os.Symlink failed", err)
	}
	var visited []string
	got, err := FollowLinks(root+string(filepath.Separator)+"alias/../missing", func(link string) { visited = append(visited, link) })
	testutil.FailErr(t, "FollowLinks failed", err)
	if want := filepath.Join(outside, "missing"); got != want {
		t.Fatalf("resolved %q, want %q", got, want)
	}
	if !slices.ContainsFunc(visited, func(link string) bool { return filepath.Base(link) == "alias" }) {
		t.Fatalf("visited %q, want the link on the way", visited)
	}
}
