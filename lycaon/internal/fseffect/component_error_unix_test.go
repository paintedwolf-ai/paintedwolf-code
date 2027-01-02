//go:build darwin || linux

package fseffect_test

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A path component that is no directory is named for what it is: only a link is
// refused as one.
func TestPathComponentErrorTellsALinkFromAFile(t *testing.T) {
	effects := map[string]func(fseffect.Location) error{
		"open for writing": func(loc fseffect.Location) error {
			file, err := fseffect.OpenWrite(loc, false, 0o600)
			if err == nil {
				_ = file.Close()
			}
			return err
		},
		"replace": func(loc fseffect.Location) error {
			_, err := fseffect.Replace(fseffect.ReplaceRequest{Location: loc, Source: bytes.NewReader(nil),
				BeforeCommit: func(fseffect.Target, fseffect.Result) error { return nil }})
			return err
		},
		"remove": func(loc fseffect.Location) error {
			_, err := fseffect.Remove(fseffect.RemoveRequest{Kind: fseffect.RemoveFile, Location: loc})
			return err
		},
		"make directories": func(loc fseffect.Location) error {
			_, err := fseffect.MkdirAll(loc, 0o755)
			return err
		},
		"change mode": func(loc fseffect.Location) error {
			_, err := fseffect.UpdateMode(fseffect.ModeUpdateRequest{Location: loc,
				Update: func(mode os.FileMode) os.FileMode { return mode }})
			return err
		},
	}
	for name, effect := range effects {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(root, "file"), []byte("keep"), 0o600))
			testutil.FailErr(t, "seed link", os.Symlink(t.TempDir(), filepath.Join(root, "link")))
			if err := effect(fseffect.Location{Root: root, Rel: "link/child"}); !errors.Is(err, fseffect.ErrSymlink) {
				t.Errorf("below a link = %v, want ErrSymlink", err)
			}
			below := map[string]fseffect.Location{
				"a file":        {Root: root, Rel: "file/child"},
				"a file's root": {Root: filepath.Join(root, "file"), Rel: "child"},
			}
			for what, loc := range below {
				err := effect(loc)
				if !errors.Is(err, syscall.ENOTDIR) || errors.Is(err, fseffect.ErrSymlink) || errors.Is(err, fs.ErrNotExist) {
					t.Errorf("below %s = %v, want ENOTDIR alone", what, err)
				}
			}
			kept, err := os.ReadFile(filepath.Join(root, "file"))
			testutil.FailErr(t, "read kept file", err)
			if string(kept) != "keep" {
				t.Errorf("file = %q, want it unchanged", kept)
			}
		})
	}
}
