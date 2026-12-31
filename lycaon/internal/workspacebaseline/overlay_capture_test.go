package workspacebaseline

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
)

// beforeRead runs edit when the content store first checks the context, which
// is after the entry was looked up and before its body is read.
type beforeRead struct {
	context.Context
	edit func()
}

func (c *beforeRead) Err() error {
	if c.edit != nil {
		edit := c.edit
		c.edit = nil
		edit()
	}
	return c.Context.Err()
}

func TestOverlayCaptureRefusesAFileChangedAfterItsLookup(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(t *testing.T, path string)
		want error
	}{
		{name: "unchanged", edit: func(*testing.T, string) {}},
		{name: "made executable", want: sourceblob.ErrFileChanged, edit: func(t *testing.T, path string) {
			testutil.FailErr(t, "chmod", os.Chmod(path, 0o755))
		}},
		{name: "grown", want: sourceblob.ErrFileChanged, edit: func(t *testing.T, path string) {
			testutil.FailErr(t, "write", os.WriteFile(path, []byte("longer body\n"), 0o644))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			branch := t.TempDir()
			path := filepath.Join(branch, "tool.sh")
			testutil.FailErr(t, "seed", os.WriteFile(path, []byte("body\n"), 0o644))
			roots := []projectroot.RootRef{{ID: "root", Path: "/project", IsPrimary: true}}
			store := New(nil, sourceblob.New(t.TempDir()), t.TempDir())
			tree := branchTree{branch: branch}
			defer tree.close()

			ctx := &beforeRead{Context: t.Context(), edit: func() { tc.edit(t, path) }}
			item := store.captureOneFile(ctx, roots, &tree, Change{RootID: "root", ScopeRel: "tool.sh", Path: "tool.sh", Kind: ChangeCreated})
			if ctx.edit != nil {
				t.Fatal("the capture never reached the content store")
			}
			if !errors.Is(item.err, tc.want) {
				t.Fatalf("capture error = %v, want %v", item.err, tc.want)
			}
		})
	}
}
