package pythonruntime

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
)

// Every operation that alters the folder is reported, and no operation that
// only reads it or is refused.
func TestConfinedTempFSReportsChanges(t *testing.T) {
	t.Parallel()
	open := func(name string, flag experimentalsys.Oflag, use func(experimentalsys.File) experimentalsys.Errno) func(*ConfinedTempFS) experimentalsys.Errno {
		return func(fs *ConfinedTempFS) experimentalsys.Errno {
			f, errno := fs.OpenFile(name, flag, 0)
			if errno != 0 {
				return errno
			}
			defer f.Close()
			if use == nil {
				return 0
			}
			return use(f)
		}
	}
	const rw, create = experimentalsys.O_RDWR, experimentalsys.O_RDWR | experimentalsys.O_CREAT
	for _, tc := range []struct {
		name    string
		op      func(*ConfinedTempFS) experimentalsys.Errno
		changed bool
	}{
		{"open for reading", open("kept", experimentalsys.O_RDONLY, nil), false},
		{"open for writing", open("kept", rw, nil), false},
		{"create an existing file", open("kept", create, nil), false},
		{"write nothing", open("kept", rw, func(f experimentalsys.File) experimentalsys.Errno { _, e := f.Write(nil); return e }), false},
		{"create an existing folder", func(fs *ConfinedTempFS) experimentalsys.Errno {
			if _, e := fs.OpenFile("folder", experimentalsys.O_RDONLY|experimentalsys.O_CREAT, 0); e != experimentalsys.EISDIR {
				return experimentalsys.EINVAL
			}
			return 0
		}, false},
		{"remove a missing file", func(fs *ConfinedTempFS) experimentalsys.Errno { fs.Unlink("missing"); return 0 }, false},
		{"stat", func(fs *ConfinedTempFS) experimentalsys.Errno { _, e := fs.Stat("kept"); return e }, false},
		{"create", open("new", create, nil), true},
		{"create through a link", open("dangling", create, nil), true},
		{"empty on open", open("kept", rw|experimentalsys.O_TRUNC, nil), true},
		{"write", open("kept", rw, func(f experimentalsys.File) experimentalsys.Errno { _, e := f.Write([]byte("x")); return e }), true},
		{"write at", open("kept", rw, func(f experimentalsys.File) experimentalsys.Errno { _, e := f.Pwrite([]byte("x"), 0); return e }), true},
		{"truncate", open("kept", rw, func(f experimentalsys.File) experimentalsys.Errno { return f.Truncate(0) }), true},
		{"set times of a file", open("kept", rw, func(f experimentalsys.File) experimentalsys.Errno { return f.Utimens(1e9, 1e9) }), true},
		{"set times of a path", func(fs *ConfinedTempFS) experimentalsys.Errno { return fs.Utimens("kept", 1e9, 1e9) }, true},
		{"make a folder", func(fs *ConfinedTempFS) experimentalsys.Errno { return fs.Mkdir("dir", 0) }, true},
		{"rename", func(fs *ConfinedTempFS) experimentalsys.Errno { return fs.Rename("kept", "moved") }, true},
		{"link", func(fs *ConfinedTempFS) experimentalsys.Errno { return fs.Symlink("kept", "link") }, true},
		{"remove", func(fs *ConfinedTempFS) experimentalsys.Errno { return fs.Unlink("kept") }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(dir, "kept"), []byte("kept"), 0o600))
			testutil.FailErr(t, "seed folder", os.Mkdir(filepath.Join(dir, "folder"), 0o700))
			testutil.FailErr(t, "seed link", os.Symlink("absent", filepath.Join(dir, "dangling")))
			fs, err := NewConfinedTempFS(dir, false, nil)
			testutil.FailErr(t, "open folder", err)
			defer fs.Close()
			if errno := tc.op(fs); errno != 0 {
				t.Fatalf("operation: %v", errno)
			}
			if fs.Changed() != tc.changed {
				t.Fatalf("changed = %t, want %t", fs.Changed(), tc.changed)
			}
		})
	}
}
