//go:build integration

package git

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestOperationPathsNameExactlyOneFolder(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T) string {
		dir := operationFixture(t)
		for _, folder := range []string{"sub*", "sub-other"} {
			operationWrite(t, dir, folder+"/f.txt", "committed\n")
		}
		gittest.Run(t, dir, "add", "--all")
		gittest.Run(t, dir, "commit", "-m", "Folders")
		for _, folder := range []string{"sub*", "sub-other"} {
			operationWrite(t, dir, folder+"/f.txt", "edited\n")
			operationWrite(t, dir, folder+"/new.txt", "new\n")
		}
		return dir
	}
	body := func(t *testing.T, dir, path string) string {
		raw, err := os.ReadFile(filepath.Join(dir, path))
		if errors.Is(err, os.ErrNotExist) {
			return "absent"
		}
		testutil.FailErr(t, "read "+path, err)
		return string(raw)
	}
	staged := func(t *testing.T, dir string) []string {
		return strings.Fields(gittest.Run(t, dir, "diff", "--cached", "--name-only"))
	}
	paths := []string{"sub*"}

	t.Run("checkout", func(t *testing.T) {
		t.Parallel()
		dir := setup(t)
		_, err := NewManager().Restore(t.Context(), dir, GitRestoreOpts{Paths: paths, Worktree: true, Checkout: true})
		testutil.FailErr(t, "checkout", err)
		if named, other := body(t, dir, "sub*/f.txt"), body(t, dir, "sub-other/f.txt"); named != "committed\n" || other != "edited\n" {
			t.Fatalf("named = %q, other = %q", named, other)
		}
	})
	t.Run("clean", func(t *testing.T) {
		t.Parallel()
		dir := setup(t)
		operateOK(t, dir, OperationRequest{Kind: "clean", Paths: paths})
		if named, other := body(t, dir, "sub*/new.txt"), body(t, dir, "sub-other/new.txt"); named != "absent" || other != "new\n" {
			t.Fatalf("named = %q, other = %q", named, other)
		}
	})
	t.Run("add and reset", func(t *testing.T) {
		t.Parallel()
		dir := setup(t)
		operateOK(t, dir, OperationRequest{Kind: "add", Paths: paths})
		if got := staged(t, dir); !slices.Equal(got, []string{"sub*/f.txt", "sub*/new.txt"}) {
			t.Fatalf("added = %q", got)
		}
		gittest.Run(t, dir, "add", "--all")
		operateOK(t, dir, OperationRequest{Kind: "reset", Paths: paths})
		if got := staged(t, dir); !slices.Equal(got, []string{"sub-other/f.txt", "sub-other/new.txt"}) {
			t.Fatalf("still staged = %q", got)
		}
	})
}
