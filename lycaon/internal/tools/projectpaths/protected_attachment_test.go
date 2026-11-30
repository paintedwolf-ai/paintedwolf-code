package projectpaths_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/rootfacts"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestResolveProtectedAttachmentPathAcceptsOnlyExactEntries(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", "")
	facts := rootfacts.Install(t)
	roots := []projectroot.RootRef{
		{ID: "state-root", Path: facts.InsideState, Label: "state"},
		{ID: "home-root", Path: facts.Home, Label: "home"},
	}
	note := filepath.Join(facts.InsideState, "notes.txt")
	testutil.FailErr(t, "write protected fixture", os.WriteFile(note, []byte("fixture"), 0o600))
	testutil.FailErr(t, "write ordinary fixture", os.WriteFile(filepath.Join(facts.Home, "ordinary.txt"), nil, 0o600))
	testutil.FailErr(t, "create protected folder", os.Mkdir(filepath.Join(facts.InsideState, "folder"), 0o700))
	testutil.FailErr(t, "create contained alias", os.Symlink(note, filepath.Join(facts.InsideState, "alias.txt")))
	testutil.FailErr(t, "create parent alias", os.Symlink(facts.InsideState, filepath.Join(facts.InsideState, "alias")))
	stateRelative, err := filepath.Rel(facts.Home, note)
	testutil.FailErr(t, "find relative protected entry", err)
	missing := filepath.Join(facts.InsideState, "new.txt")

	for _, tc := range []struct {
		name         string
		allowMissing bool
		path         string
		root         string
	}{
		{name: "@state/notes.txt", path: note, root: "state-root"},
		{name: "@home/" + filepath.ToSlash(stateRelative), path: note, root: "home-root"},
		{name: "@state/new.txt", allowMissing: true, path: missing, root: "state-root"},
		{name: "@state/new.txt"},
		{name: "@state"},
		{name: "@state/."},
		{name: "@state/folder"},
		{name: "@state/alias"},
		{name: "@state/alias/notes.txt"},
		{name: "@state/alias.txt"},
		{name: "@state/**", allowMissing: true},
		{name: "@state/notes?.txt", allowMissing: true},
		{name: "@state/../notes.txt", allowMissing: true},
		{name: "@state/missing-parent/notes.txt", allowMissing: true},
		{name: "@home/ordinary.txt"},
		{name: "@detached/notes.txt"},
		{name: note},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, root, err := projectpaths.ResolveProtectedAttachmentPath(roots, tc.name, tc.allowMissing)
			if tc.path == "" {
				if !errors.Is(err, projectpaths.ErrProtectedAttachmentPath) || got != "" || root.ID != "" {
					t.Fatalf("invalid entry returned %q, %+v, %v", got, root, err)
				}
				return
			}
			if err != nil || got != tc.path || root.ID != tc.root {
				t.Fatalf("entry = %q, %q, %v; want %q and root %q", got, root.ID, err, tc.path, tc.root)
			}
		})
	}
}
