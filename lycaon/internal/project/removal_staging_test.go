package project

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The host deletes what it moved there, so no project may come to have a folder in it.
func TestNoProjectGetsAFolderAmongRemovedProjects(t *testing.T) {
	base := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", base)
	staging := enginepaths.ProjectRemovalsRootUnder(base)
	inside := filepath.Join(staging, "operation", "sub")
	testutil.FailErr(t, "create the removed folder", os.MkdirAll(inside, 0o700))
	links := t.TempDir()
	link := filepath.Join(links, "link")
	testutil.FailErr(t, "link into it", symlinkOrSkip(t, staging, link))

	reg := newProjectRegistry(t)
	ctx := t.Context()
	saved, err := reg.Create(ctx, CreateParams{Name: "saved", Roots: []AttachRootParams{{Path: t.TempDir()}}})
	testutil.FailErr(t, "create a project", err)
	draft, err := reg.Create(ctx, CreateParams{Name: "draft", Draft: true})
	testutil.FailErr(t, "create a draft", err)

	for name, path := range map[string]string{
		"the area":           staging,
		"a folder in it":     inside,
		"through a link":     filepath.Join(link, "operation", "sub"),
		"a link to the area": link,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := reg.AttachRoot(ctx, saved.ID, AttachRootParams{Path: path}); !errors.Is(err, ErrInvalidPath) {
				t.Errorf("attach: %v, want ErrInvalidPath", err)
			}
			if _, err := reg.Create(ctx, CreateParams{Name: "new", Roots: []AttachRootParams{{Path: path}}}); !errors.Is(err, ErrInvalidPath) {
				t.Errorf("create: %v, want ErrInvalidPath", err)
			}
			if _, err := reg.CreatePromotion(ctx, draft.ID, path, false); !errors.Is(err, ErrInvalidPath) {
				t.Errorf("save: %v, want ErrInvalidPath", err)
			}
		})
	}
	beside := filepath.Join(base, enginepaths.ProjectRemovalsDirName+"-not")
	testutil.FailErr(t, "create a folder beside it", os.MkdirAll(beside, 0o700))
	if _, err := reg.AttachRoot(ctx, saved.ID, AttachRootParams{Path: beside}); err != nil {
		t.Errorf("attach a folder beside the area: %v", err)
	}
}
