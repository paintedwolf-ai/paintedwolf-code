//go:build linux

package linuxsandbox

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Every call the supervisor performs is decided by where its folder is, so a
// name spelled from inside a protected folder is refused as its path is, with
// the same record.
func TestEveryPathCallIsDecidedWhereItsFolderIs(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve the fixture folder", err)
	held, open := filepath.Join(root, "held"), filepath.Join(root, "open")
	for _, dir := range []string{filepath.Join(held, "below"), filepath.Join(open, "below")} {
		testutil.FailErr(t, "make "+dir, os.MkdirAll(dir, 0o700))
	}
	f := newCreationFloors(Filesystem{WriteRoots: []string{root}, ReadOnly: []string{held}})
	refill := func() {
		for _, dir := range []string{held, filepath.Join(held, "below"), open, filepath.Join(open, "below")} {
			for _, name := range []string{"new", "taken"} {
				_ = os.Remove(filepath.Join(dir, name))
			}
			testutil.FailErr(t, "fill "+dir, os.WriteFile(filepath.Join(dir, "present"), []byte("present"), 0o600))
		}
	}
	refill()
	before := treeOf(t, held)

	numbers := slices.Concat([]uint32{unix.SYS_OPENAT}, pathCreators, legacyPathCreators)
	if legacyOpen != 0 {
		numbers = append(numbers, legacyOpen)
	}
	for _, nr := range numbers {
		args, ok := pathArgsOf(nr)
		if !ok {
			t.Errorf("call %d is supervised, but not understood", nr)
			continue
		}
		for _, spelling := range []string{"", "./"} {
			for _, dir := range []string{open, filepath.Join(open, "below"), held, filepath.Join(held, "below")} {
				protected := dir == held || filepath.Dir(dir) == held
				for _, call := range callsNaming(t, args.op, spelling) {
					refill()
					names, folders := []string{call.Path}, []string{dir}
					if args.newPath != noArg {
						names, folders = append(names, call.NewPath), append(folders, open)
						if filepath.Base(call.NewPath) == "new" {
							slices.Reverse(folders)
						}
					}
					target := filepath.Join(dir, filepath.Base(names[slices.Index(folders, dir)]))
					var dirs []int
					for _, folder := range folders {
						dirs = append(dirs, openFolder(t, folder))
					}
					result, opened := f.perform(call, dirs)
					if opened >= 0 {
						_ = unix.Close(opened)
					}
					for _, fd := range dirs {
						_ = unix.Close(fd)
					}
					switch {
					case !protected && result.Errno != 0:
						t.Errorf("call %d %+v in %s: %v", nr, call, dir, unix.Errno(result.Errno))
					case protected && (result.Errno != int(unix.EACCES) || result.Refusal == nil || result.Refusal.Target != target):
						t.Errorf("call %d %+v in %s: %+v, refusal %+v; want %s refused", nr, call, dir, result, result.Refusal, target)
					}
				}
			}
		}
	}
	refill()
	if after := treeOf(t, held); !slices.Equal(after, before) {
		t.Errorf("the protected folder holds %q, want %q", after, before)
	}
}

// callsNaming are the uses of one operation on a name in the first directory.
func callsNaming(t *testing.T, op, spelling string) []pathCall {
	t.Helper()
	fresh, present := spelling+"new", spelling+"present"
	switch op {
	case callOpen:
		return []pathCall{
			{Op: op, Path: fresh, Flags: unix.O_CREAT | unix.O_WRONLY, Mode: 0o600},
			{Op: op, Path: present, Flags: unix.O_WRONLY},
			{Op: op, Path: present, Flags: unix.O_RDONLY | unix.O_TRUNC},
		}
	case callMkdir:
		return []pathCall{{Op: op, Path: fresh, Mode: 0o700}}
	case callMknod:
		return []pathCall{{Op: op, Path: fresh, Mode: unix.S_IFIFO | 0o600}}
	case callSymlink:
		return []pathCall{{Op: op, Path: fresh, Content: "present"}}
	case callUnlink, callTruncate:
		return []pathCall{{Op: op, Path: present}}
	case callLink, callRename:
		// Out of the folder to "taken", and into it as "new".
		return []pathCall{{Op: op, Path: present, NewPath: spelling + "taken"}, {Op: op, Path: present, NewPath: fresh}}
	}
	t.Fatalf("operation %q has no case", op)
	return nil
}

func openFolder(t *testing.T, dir string) int {
	t.Helper()
	fd, err := unix.Open(dir, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	testutil.FailErr(t, "open "+dir, err)
	return fd
}

func TestCreatePlainNameWithPipeDirfdReturnsENOTDIR(t *testing.T) {
	r, w, err := os.Pipe()
	testutil.FailErr(t, "create pipe", err)
	defer func() {
		_ = r.Close()
		_ = w.Close()
	}()
	f := newCreationFloors(Filesystem{ReadOnly: []string{"/held"}})
	result, opened := f.perform(pathCall{
		Op:    callOpen,
		Path:  "x",
		Flags: unix.O_CREAT | unix.O_WRONLY,
		Mode:  0o600,
	}, []int{int(r.Fd())})
	if opened >= 0 {
		_ = unix.Close(opened)
	}
	if result.Errno != int(unix.ENOTDIR) {
		t.Fatalf("perform(openat on pipe) errno = %v, want ENOTDIR", unix.Errno(result.Errno))
	}
}

func treeOf(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	testutil.FailErr(t, "list "+dir, filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
		out = append(out, path)
		return err
	}))
	return out
}
