//go:build darwin || linux

package privategit

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestWorkerRootAttributes(t *testing.T) {
	for _, provider := range []string{"ordinary", "private Git"} {
		t.Run(provider, func(t *testing.T) {
			primary, other := t.TempDir(), t.TempDir()
			roots := []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: primary, IsPrimary: true}, {ID: "other", Label: "other", TrunkPath: other}}
			var fault error
			core, err := layeredfs.New(layeredfs.Config{ViewID: "test", BackingDir: t.TempDir(), Roots: roots, FaultHooks: &layeredfs.FaultHooks{LowerXattrHook: func(layeredfs.QualifiedPath) error { return fault }}})
			testutil.FailErr(t, "prepare", err)
			t.Cleanup(func() { _ = core.ReleaseView() })
			for _, root := range roots {
				if provider == "private Git" {
					testutil.FailErr(t, "register", core.RegisterLowerProvider(root.ID, &gitAwareLowerProvider{rootID: root.ID, trunkDir: root.TrunkPath}))
				}
				folder := filepath.Join(root.TrunkPath, "dir")
				file := filepath.Join(folder, "file")
				testutil.FailErr(t, "mkdir", os.Mkdir(folder, 0755))
				testutil.FailErr(t, "write", os.WriteFile(file, []byte("bytes"), 0644))
				testutil.FailErr(t, "link", os.Symlink("file", filepath.Join(folder, "link")))
				for _, rel := range []string{"dir", "dir/file"} {
					want := root.ID + "/" + rel
					testutil.FailErr(t, "set", unix.Lsetxattr(filepath.Join(root.TrunkPath, rel), "user.test", []byte(want), 0))
					got, err := core.GetXattr(layeredfs.QualifiedPath{RootID: root.ID, Rel: rel}, "user.test", true)
					if err != nil || string(got) != want {
						t.Errorf("%s: got %q, %v", want, got, err)
					}
				}
				link := layeredfs.QualifiedPath{RootID: root.ID, Rel: "dir/link"}
				names, err := core.ListXattr(link, true)
				testutil.FailErr(t, "list link", err)
				for _, name := range names {
					if name == "user.test" {
						t.Errorf("followed link in %s", root.ID)
					}
				}
			}
			path := layeredfs.QualifiedPath{RootID: "other", Rel: "dir/file"}
			fault = unix.ENOTSUP
			names, err := core.ListXattr(path, true)
			if err != nil || len(names) != 0 {
				t.Errorf("volume without attributes: %v, %v", names, err)
			}
			fault = unix.EIO
			if _, err := core.ListXattr(path, true); !errors.Is(err, unix.EIO) {
				t.Errorf("unreadable attributes: %v", err)
			}
			if _, err := core.LstatAttrs(path); err != nil {
				t.Errorf("lookup: %v", err)
			}
			if _, err := core.ReadDir(layeredfs.QualifiedPath{RootID: "other", Rel: "dir"}); err != nil {
				t.Errorf("list folder: %v", err)
			}
			if body, err := core.ReadFile(path); err != nil || string(body) != "bytes" {
				t.Errorf("read: %q, %v", body, err)
			}
			if _, err := core.WriteFile(path, []byte("worker"), 0644); !errors.Is(err, unix.EIO) {
				t.Errorf("copy up with unreadable attributes: %v", err)
			}
		})
	}
}
