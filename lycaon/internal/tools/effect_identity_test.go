package tools

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestExactControlPlaneReadPathResolvesAncestorSymlinksWithoutFollowingLeaf(t *testing.T) {
	base := fspath.CanonicalPath(t.TempDir())
	realDir := filepath.Join(base, "real-state")
	testutil.FailErr(t, "create state dir", os.Mkdir(realDir, 0o700))
	realFile := filepath.Join(realDir, "fixture")
	testutil.FailErr(t, "write fixture", os.WriteFile(realFile, []byte("ok"), 0o600))

	otherFile := filepath.Join(base, "other")
	testutil.FailErr(t, "write other file", os.WriteFile(otherFile, []byte("secret"), 0o600))
	leafLink := filepath.Join(realDir, "leaf-link")
	testutil.FailErr(t, "create leaf symlink", os.Symlink(otherFile, leafLink))

	dirLink := filepath.Join(base, "dir-link")
	testutil.FailErr(t, "create ancestor symlink", os.Symlink(realDir, dirLink))
	chainedLink := filepath.Join(base, "chained-link")
	testutil.FailErr(t, "create chained ancestor symlink", os.Symlink(dirLink, chainedLink))

	tc := ToolContext{}
	tc.Files.ResolveProtectedAttachment = func(_ context.Context, operand string) (string, error) {
		if operand == "@state/fixture" {
			return realFile, nil
		}
		return "", os.ErrNotExist
	}

	for _, tcCase := range []struct {
		name    string
		operand string
		want    string
	}{
		{name: "canonical regular file", operand: realFile, want: realFile},
		{name: "symlinked ancestor directory", operand: filepath.Join(dirLink, "fixture"), want: realFile},
		{name: "chained symlinked ancestor", operand: filepath.Join(chainedLink, "fixture"), want: realFile},
		{name: "missing file under symlinked ancestor", operand: filepath.Join(dirLink, "absent"), want: filepath.Join(realDir, "absent")},
		{name: "leaf symlink is not followed", operand: leafLink, want: leafLink},
		{name: "leaf symlink under symlinked ancestor", operand: filepath.Join(dirLink, "leaf-link"), want: leafLink},
		{name: "relative path ignored", operand: "relative/fixture", want: ""},
		{name: "unclean absolute path ignored", operand: realDir + "/../real-state/fixture", want: ""},
		{name: "qualified attachment resolved", operand: "@state/fixture", want: realFile},
		{name: "unknown qualified attachment ignored", operand: "@state/missing", want: ""},
	} {
		t.Run(tcCase.name, func(t *testing.T) {
			got := tc.ExactControlPlaneReadPath(t.Context(), tcCase.operand)
			if got != tcCase.want {
				t.Fatalf("ExactControlPlaneReadPath(%q) = %q, want %q", tcCase.operand, got, tcCase.want)
			}
		})
	}
}
