//go:build linux

package confine_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// floorsScriptEnv carries the operations the floors probe runs, one per line:
// an operation and its paths, relative to the probe's working directory.
const floorsScriptEnv = "PW_CONFINE_FLOORS_SCRIPT"

// floorsProbe runs each scripted operation inside the sandbox and prints
// "<line>: <result>".
func floorsProbe() int {
	scanner := bufio.NewScanner(strings.NewReader(os.Getenv(floorsScriptEnv)))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		fmt.Printf("%s: %s\n", line, floorsResult(floorsOp(fields[0], fields[1:])))
	}
	return 0
}

func floorsResult(err error) string {
	if err == nil {
		return "ok"
	}
	var errno unix.Errno
	if errors.As(err, &errno) {
		return unix.ErrnoName(errno)
	}
	return err.Error()
}

func floorsOp(op string, args []string) error {
	arg := func(i int) string {
		if i < len(args) {
			return args[i]
		}
		return ""
	}
	openClose := func(path string, flags int) error {
		fd, err := unix.Open(path, flags|unix.O_CLOEXEC, 0o644)
		if err == nil {
			_ = unix.Close(fd)
		}
		return err
	}
	if handled, err := floorsDescriptorOp(op, arg); handled {
		return err
	}
	switch op {
	case "create":
		fd, err := unix.Open(arg(0), unix.O_CREAT|unix.O_WRONLY|unix.O_CLOEXEC, 0o644)
		if err == nil {
			_, err = unix.Write(fd, []byte("written inside\n"))
			_ = unix.Close(fd)
		}
		return err
	case "write":
		return openClose(arg(0), unix.O_WRONLY|unix.O_TRUNC)
	case "openat2":
		fd, err := unix.Openat2(unix.AT_FDCWD, arg(0), &unix.OpenHow{Flags: unix.O_CREAT | unix.O_WRONLY | unix.O_CLOEXEC, Mode: 0o644})
		if err == nil {
			_ = unix.Close(fd)
		}
		return err
	case "openat2write":
		fd, err := unix.Openat2(unix.AT_FDCWD, arg(0), &unix.OpenHow{Flags: unix.O_WRONLY | unix.O_CLOEXEC})
		if err == nil {
			_ = unix.Close(fd)
		}
		return err
	case "rdtrunc":
		return openClose(arg(0), unix.O_RDONLY|unix.O_TRUNC)
	case "truncate":
		return unix.Truncate(arg(0), 0)
	case "unlink":
		return unix.Unlink(arg(0))
	case "linkfollow":
		return unix.Linkat(unix.AT_FDCWD, arg(0), unix.AT_FDCWD, arg(1), unix.AT_SYMLINK_FOLLOW)
	case "linkempty":
		fd, err := unix.Open(arg(0), unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		defer func() { _ = unix.Close(fd) }()
		return unix.Linkat(fd, "", unix.AT_FDCWD, arg(1), unix.AT_EMPTY_PATH)
	case "procfd-write":
		fd, err := unix.Open(arg(0), unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		defer func() { _ = unix.Close(fd) }()
		return openClose("/proc/self/fd/"+strconv.Itoa(fd), unix.O_WRONLY)
	case "chdir":
		return unix.Chdir(arg(0))
	case "descend":
		// Enter every folder that deepFolder made below this one.
		for {
			if err := unix.Chdir(deepSegment); errors.Is(err, unix.ENOENT) {
				return nil
			} else if err != nil {
				return err
			}
		}
	case "mkdir":
		return unix.Mkdir(arg(0), 0o755)
	case "mkfifo":
		return unix.Mkfifo(arg(0), 0o644)
	case "symlink":
		return unix.Symlink(arg(0), arg(1))
	case "link":
		return unix.Link(arg(0), arg(1))
	case "rename":
		return unix.Rename(arg(0), arg(1))
	case "exchange":
		return unix.Renameat2(unix.AT_FDCWD, arg(0), unix.AT_FDCWD, arg(1), unix.RENAME_EXCHANGE)
	case "tmpfile":
		// An unnamed file gets its name only when it is linked in.
		fd, err := unix.Open(arg(0), unix.O_TMPFILE|unix.O_WRONLY|unix.O_CLOEXEC, 0o644)
		if err != nil {
			return err
		}
		defer func() { _ = unix.Close(fd) }()
		return unix.Linkat(unix.AT_FDCWD, "/proc/self/fd/"+strconv.Itoa(fd), unix.AT_FDCWD, arg(1), unix.AT_SYMLINK_FOLLOW)
	case "read":
		raw, err := os.ReadFile(arg(0))
		if err == nil && !strings.Contains(string(raw), arg(1)) {
			return fmt.Errorf("content %q", raw)
		}
		return unwrapErrno(err)
	case "bulk":
		// Create many files, as a build or package install does.
		count, err := strconv.Atoi(arg(1))
		for i := 0; err == nil && i < count; i++ {
			err = openClose(filepath.Join(arg(0), "f"+strconv.Itoa(i)), unix.O_CREAT|unix.O_WRONLY|unix.O_TRUNC)
		}
		return err
	case "ready":
		// The boundary is applied; the test may now change the host.
		return nil
	case "waitfor":
		// Wait for a path another process creates after launch.
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if _, err := os.Lstat(arg(0)); err == nil {
				return nil
			}
		}
		return fmt.Errorf("never appeared")
	case "waitread":
		// Wait for a path another process creates after launch, then read it.
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if _, err := os.Lstat(arg(0)); err == nil {
				_, err := os.ReadFile(arg(0))
				return unwrapErrno(err)
			}
		}
		return fmt.Errorf("never appeared")
	}
	if handled, err := floorsProcessOp(op, arg); handled {
		return err
	}
	return metadataOperation(op, arg(0))
}

// floorsDescriptorOp runs the operations that reach a path through a descriptor the floor already
// let open, and reports whether op was one of them.
func floorsDescriptorOp(op string, arg func(int) string) (bool, error) {
	run := func() error {
		switch op {
		case "mmap-write":
			fd, err := unix.Open(arg(0), unix.O_RDONLY|unix.O_CLOEXEC, 0)
			if err != nil {
				return err
			}
			defer func() { _ = unix.Close(fd) }()
			data, err := unix.Mmap(fd, 0, 4, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
			if err == nil {
				_ = unix.Munmap(data)
			}
			return err
		case "dirfd-write":
			dfd, err := unix.Open(arg(0), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
			if err != nil {
				return err
			}
			defer func() { _ = unix.Close(dfd) }()
			fd, err := unix.Openat(dfd, arg(1), unix.O_WRONLY|unix.O_CLOEXEC, 0)
			if err == nil {
				_ = unix.Close(fd)
			}
			return err
		case "dirfd-unlink":
			dfd, err := unix.Open(arg(0), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
			if err != nil {
				return err
			}
			defer func() { _ = unix.Close(dfd) }()
			return unix.Unlinkat(dfd, arg(1), 0)
		case "dirfd-rename":
			dfd, err := unix.Open(arg(0), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
			if err != nil {
				return err
			}
			defer func() { _ = unix.Close(dfd) }()
			return unix.Renameat2(dfd, arg(1), dfd, arg(2), 0)
		case "dirfd-link":
			dfd, err := unix.Open(arg(0), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
			if err != nil {
				return err
			}
			defer func() { _ = unix.Close(dfd) }()
			return unix.Linkat(dfd, arg(1), dfd, arg(2), 0)
		}
		return nil
	}
	switch op {
	case "mmap-write", "dirfd-write", "dirfd-unlink", "dirfd-rename", "dirfd-link":
		return true, run()
	default:
		return false, nil
	}
}

// floorsProcessOp runs a change from another process, or through a call the
// boundary does not perform.
func floorsProcessOp(op string, arg func(int) string) (bool, error) {
	switch op {
	case "child":
		return true, exec.Command("/bin/sh", "-c", arg(0)+` "$1" 2>/dev/null`, "sh", arg(1)).Run()
	case "io_uring":
		var params [120]byte
		_, _, errno := unix.Syscall(unix.SYS_IO_URING_SETUP, 1, uintptr(unsafe.Pointer(&params[0])), 0)
		return true, errno
	case "setxattrat", "file_setattr":
		path, err := unix.BytePtrFromString(arg(0))
		if err != nil {
			return true, err
		}
		nr := map[string]uintptr{"setxattrat": unix.SYS_SETXATTRAT, "file_setattr": unix.SYS_FILE_SETATTR}[op]
		cwd := unix.AT_FDCWD
		_, _, errno := unix.Syscall6(nr, uintptr(cwd), uintptr(unsafe.Pointer(path)), 0, 0, 0, 0)
		return true, errno
	}
	return false, nil
}

func unwrapErrno(err error) error {
	var errno unix.Errno
	if err != nil && errors.As(err, &errno) {
		return errno
	}
	return err
}

// floorsRun runs script under c from dir and returns each line's result.
func floorsRun(t *testing.T, c confine.Confinement, dir string, script ...string) map[string]string {
	t.Helper()
	return floorsRunDuring(t, c, dir, nil, script...)
}

// floorsRunDuring also calls onReady, to change the host, once the "ready" line
// reports that the boundary stands.
func floorsRunDuring(t *testing.T, c confine.Confinement, dir string, onReady func(), script ...string) map[string]string {
	t.Helper()
	self := requireLinuxSandbox(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd, cleanup, err := confinetest.Command(ctx, helperBinary(t, self), self, []string{probeTestFlag}, c)
	testutil.FailErr(t, "confine.Command", err)
	defer cleanup()
	cmd.Env = append(probeEnv("floors"), floorsScriptEnv+"="+strings.Join(script, "\n"))
	cmd.Dir = dir
	stdout, err := cmd.StdoutPipe()
	testutil.FailErr(t, "floors probe output", err)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	testutil.FailErr(t, "start floors probe", cmd.Start())
	results := map[string]string{}
	for lines := bufio.NewScanner(stdout); lines.Scan(); {
		line := lines.Text()
		if i := strings.LastIndex(line, ": "); i > 0 {
			results[line[:i]] = line[i+2:]
		}
		if line == "ready: ok" && onReady != nil {
			onReady()
		}
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("floors probe: %v\n%v\n%s", err, results, stderr.String())
	}
	return results
}

// floorStep is one scripted operation and the result it must give.
type floorStep struct{ line, want string }

// expectFloorTable runs the steps in order under c from dir and checks each.
func expectFloorTable(t *testing.T, c confine.Confinement, dir string, steps []floorStep) {
	t.Helper()
	expectFloorTableDuring(t, c, dir, nil, steps)
}

// expectFloorTableDuring also changes the host when the "ready" step is reached.
func expectFloorTableDuring(t *testing.T, c confine.Confinement, dir string, onReady func(), steps []floorStep) {
	t.Helper()
	script := make([]string, len(steps))
	for i, step := range steps {
		script[i] = step.line
	}
	results := floorsRunDuring(t, c, dir, onReady, script...)
	for _, step := range steps {
		if results[step.line] != step.want {
			t.Errorf("%s: got %q, want %q", step.line, results[step.line], step.want)
		}
	}
}

// A protected location that does not exist at launch stays protected: no
// spelling of a create, link, symlink, or move produces it, while ordinary
// writes beside it keep working.
func TestLinuxAbsentProtectedPathsCannotBeCreated(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "fixture tree", os.MkdirAll(filepath.Join(root, "deep", "er"), 0o755))
	expectFloorTable(t, denyConfinement(root), root, []floorStep{
		{"mkdir .paintedwolf", "ok"},
		{"create .paintedwolf/approvals.yaml", "EACCES"},
		{"create .paintedwolf/mcp.yaml", "EACCES"},
		{"openat2 .paintedwolf/mcp.yaml", "EACCES"},
		{"mkdir .paintedwolf/rules", "EACCES"},
		{"mkdir .paintedwolf/skills", "EACCES"},
		{"create .paintedwolf/notes.txt", "ok"},
		{"mkdir .agents", "ok"},
		{"mkdir .agents/skills", "EACCES"},
		{"create AGENTS.md", "EACCES"},
		{"create deep/er/AGENTS.md", "EACCES"},
		{"create deep/er/agents.md", "EACCES"},
		{"openat2 deep/AGENTS.md", "EACCES"},
		{"mkfifo deep/AGENTS.md", "EACCES"},
		{"mkdir deep/AGENTS.md", "EACCES"},
		{"symlink elsewhere deep/AGENTS.md", "EACCES"},
		{"symlink AGENTS.md deep/pointer", "ok"},
		{"create deep/pointer", "EACCES"},
		{"create notes.txt", "ok"},
		{"link notes.txt deep/er/AGENTS.md", "EACCES"},
		{"create staged.yaml", "ok"},
		{"rename staged.yaml .paintedwolf/mcp.yaml", "EACCES"},
		{"mkdir stage", "ok"},
		{"create stage/mcp.yaml", "ok"},
		{"rename stage .agents", "EACCES"},
		{"tmpfile deep deep/AGENTS.md", "EACCES"},
		{"mkdir .PaintedWolf", "ok"},
		{"create .PaintedWolf/MCP.yaml", "EACCES"},
		{"create src.go", "ok"},
		{"read src.go inside", "ok"},
		{"mkdir newdir", "ok"},
		{"create newdir/file.txt", "ok"},
		{"rename src.go renamed.go", "ok"},
		{"symlink renamed.go alias.go", "ok"},
		{"link renamed.go hard.go", "ok"},
		{"tmpfile deep deep/linked.txt", "ok"},
		{"rename stage stage2", "ok"},
	})
	for _, absent := range []string{".paintedwolf/mcp.yaml", ".paintedwolf/approvals.yaml", ".agents/skills", "AGENTS.md", "deep/er/AGENTS.md", "deep/AGENTS.md", ".PaintedWolf/MCP.yaml"} {
		if _, err := os.Lstat(filepath.Join(root, absent)); err == nil {
			t.Errorf("%s exists on the host after the command", absent)
		}
	}
	if raw, err := os.ReadFile(filepath.Join(root, "deep", "linked.txt")); err != nil || len(raw) != 0 {
		t.Errorf("linked temporary file: %q, %v", raw, err)
	}
}

// An existing protected location keeps its mount, and a protected name is held
// wherever it stands: moving a directory that holds one carries the protection
// along, and the vacated path cannot be recreated.
func TestLinuxExistingProtectedPathsSurviveParentRename(t *testing.T) {
	root := t.TempDir()
	for path, content := range map[string]string{
		"AGENTS.md":             "root instructions",
		"sub/AGENTS.md":         "sub instructions",
		".paintedwolf/mcp.yaml": "servers: {}",
	} {
		full := filepath.Join(root, path)
		testutil.FailErr(t, "fixture dir", os.MkdirAll(filepath.Dir(full), 0o755))
		testutil.FailErr(t, "fixture "+path, os.WriteFile(full, []byte(content), 0o644))
	}
	expectFloorTable(t, denyConfinement(root), root, []floorStep{
		{"write AGENTS.md", "EACCES"},
		{"create AGENTS.md", "EACCES"},
		{"rename AGENTS.md moved.md", "EACCES"},
		{"rename .paintedwolf/mcp.yaml mcp.yaml", "EROFS"},
		{"rename sub sub2", "ok"},
		{"write sub2/AGENTS.md", "EACCES"},
		{"read sub2/AGENTS.md sub", "ok"},
		{"mkdir sub", "ok"},
		{"create sub/AGENTS.md", "EACCES"},
		{"rename .paintedwolf pw-moved", "ok"},
		{"mkdir .paintedwolf", "ok"},
		{"create .paintedwolf/mcp.yaml", "EACCES"},
		{"exchange sub2 sub", "EACCES"},
	})
	for path, content := range map[string]string{"AGENTS.md": "root instructions", "sub2/AGENTS.md": "sub instructions", "pw-moved/mcp.yaml": "servers: {}"} {
		if raw, err := os.ReadFile(filepath.Join(root, path)); err != nil || string(raw) != content {
			t.Errorf("%s after the command: %q, %v", path, raw, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(root, "sub", "AGENTS.md")); err == nil {
		t.Error("the vacated instruction path was recreated")
	}
}

// Approved protected writes still create their exact paths, and a directory
// grant admits files inside it; the rest of the floor holds.
func TestLinuxApprovedProtectedWritesCreateAbsentPaths(t *testing.T) {
	root := t.TempDir()
	c := denyConfinement(root)
	grants, err := confine.ValidatePolicyWriteGrants([]confine.ProtectedPathGrant{
		confine.NewProtectedPathGrant(filepath.Join(root, "AGENTS.md")),
		confine.NewProtectedPathGrant(filepath.Join(root, ".paintedwolf", "rules")),
	}, []string{root})
	testutil.FailErr(t, "validate grants", err)
	c.PolicyWriteGrants = grants
	expectFloorTable(t, c, root, []floorStep{
		{"create AGENTS.md", "ok"},
		{"mkdir .paintedwolf", "ok"},
		{"mkdir .paintedwolf/rules", "ok"},
		{"create .paintedwolf/rules/team.yaml", "ok"},
		{"create .paintedwolf/mcp.yaml", "EACCES"},
		{"mkdir deep", "ok"},
		{"create deep/AGENTS.md", "EACCES"},
	})
}

// A protected folder that another process creates while the command runs holds
// every name in it, also for a command that works from inside the folder.
func TestLinuxProtectedFolderCreatedDuringTheCommandStaysClosed(t *testing.T) {
	for name, folder := range map[string]string{
		"written by nobody": filepath.Join(".paintedwolf", "rules"),
		"read by nobody":    "store",
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			staged := filepath.Join(t.TempDir(), "staged")
			testutil.FailErr(t, "prepare the folder", os.MkdirAll(filepath.Join(staged, "nested"), 0o755))
			testutil.FailErr(t, "prepare its file", os.WriteFile(filepath.Join(staged, "present"), []byte("outside"), 0o644))
			late := filepath.Join(root, folder)
			testutil.FailErr(t, "make its parent", os.MkdirAll(filepath.Dir(late), 0o755))
			c := denyConfinement(root)
			c.ReadDenyPaths = []string{filepath.Join(root, "store")}
			var steps []floorStep
			for _, dir := range []string{folder, "nested"} {
				steps = append(steps, []floorStep{
					{"chdir " + dir, "ok"},
					{"create made-in-" + filepath.Base(dir), "EACCES"},
					{"openat2 opened-in-" + filepath.Base(dir), "EACCES"},
					{"mkdir dir-in-" + filepath.Base(dir), "EACCES"},
					{"mkfifo fifo-in-" + filepath.Base(dir), "EACCES"},
					{"symlink present link-in-" + filepath.Base(dir), "EACCES"},
				}...)
			}
			steps = append([]floorStep{{"ready", "ok"}, {"waitfor " + folder, "ok"}}, steps...)
			steps = append(steps, []floorStep{
				{"chdir ..", "ok"},
				{"write present", "EACCES"},
				{"unlink present", "EACCES"},
				{"chdir " + root, "ok"},
				{"create ordinary.txt", "ok"},
			}...)
			expectFloorTableDuring(t, c, root, func() {
				testutil.FailErr(t, "create the folder after launch", os.Rename(staged, late))
			}, steps)
			var held []string
			testutil.FailErr(t, "list the folder", filepath.WalkDir(late, func(path string, _ fs.DirEntry, err error) error {
				held = append(held, strings.TrimPrefix(path, late))
				return err
			}))
			if want := []string{"", "/nested", "/present"}; !slices.Equal(held, want) {
				t.Errorf("the folder holds %q after the command, want %q", held, want)
			}
		})
	}
}

// deepSegment is the name of each folder that deepFolder makes.
var deepSegment = strings.Repeat("d", 200)

// deepFolder makes folders below dir until the kernel can no longer spell the
// path of the last one, which holds a file with a protected name.
func deepFolder(t *testing.T, dir string) {
	t.Helper()
	testutil.FailErr(t, "make "+dir, os.MkdirAll(dir, 0o755))
	at, err := unix.Open(dir, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	testutil.FailErr(t, "open "+dir, err)
	for range unix.PathMax/len(deepSegment) + 2 {
		testutil.FailErr(t, "make a deep folder", unix.Mkdirat(at, deepSegment, 0o755))
		below, err := unix.Openat(at, deepSegment, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		testutil.FailErr(t, "open a deep folder", err)
		_ = unix.Close(at)
		at = below
	}
	file, err := unix.Openat(at, "AGENTS.md", unix.O_CREAT|unix.O_WRONLY|unix.O_CLOEXEC, 0o644)
	testutil.FailErr(t, "make the protected file", err)
	_ = unix.Close(file)
	_ = unix.Close(at)
}

// A folder too deep for the kernel to spell its path is decided like any other.
func TestLinuxFoldersTooDeepToSpellAreDecided(t *testing.T) {
	root := t.TempDir()
	staged := filepath.Join(t.TempDir(), "staged")
	deepFolder(t, filepath.Join(root, "build"))
	deepFolder(t, staged)
	c := denyConfinement(root)
	c.ReadDenyPaths = []string{filepath.Join(root, "store")}
	expectFloorTableDuring(t, c, root, func() {
		testutil.FailErr(t, "create the folder after launch", os.Rename(staged, filepath.Join(root, "store")))
	}, []floorStep{
		{"ready", "ok"},
		{"waitfor store", "ok"},
		{"chdir build", "ok"},
		{"descend", "ok"},
		{"create plain", "ok"},
		{"mkdir folder", "ok"},
		{"create folder/below", "ok"},
		{"chmod plain", "ok"},
		{"chmod folder", "ok"},
		{"symlink AGENTS.md pointer", "ok"},
		{"create AGENTS.md", "EACCES"},
		{"chmod AGENTS.md", "EACCES"},
		{"chmod pointer", "EACCES"},
		{"fchmod AGENTS.md", "EACCES"},
		{"chdir " + root + "/store", "ok"},
		{"descend", "ok"},
		{"create held", "EACCES"},
		{"chmod AGENTS.md", "EACCES"},
		{"chmod .", "EACCES"},
		{"mkdir held-folder", "EACCES"},
		{"create ../held-beside", "EACCES"},
	})
}

// A read-denied path that does not exist at launch, created by another
// process while the command runs, is unreadable inside the sandbox.
func TestLinuxAbsentReadDeniedPathCreatedDuringTheCommandIsUnreadable(t *testing.T) {
	self := requireLinuxSandbox(t)
	// The account's own home directory lies outside every write root, so only
	// the read floor stands in the way; the test environment's HOME may not.
	account, err := user.Current()
	testutil.FailErr(t, "account", err)
	base, err := os.MkdirTemp(account.HomeDir, ".pw-confine-absent-read-") //nolint:usetesting // The probe needs a path outside machine temp.
	testutil.FailErr(t, "fixture base", err)
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	store := filepath.Join(base, "store")
	secret := filepath.Join(store, "credentials")
	beside := filepath.Join(base, "beside.txt")
	testutil.FailErr(t, "fixture beside", os.WriteFile(beside, []byte("readable"), 0o600))
	c := denyConfinement(t.TempDir())
	c.ReadDenyPaths = []string{store}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd, cleanup, err := confinetest.Command(ctx, helperBinary(t, self), self, []string{probeTestFlag}, c)
	testutil.FailErr(t, "confine.Command", err)
	defer cleanup()
	cmd.Env = append(probeEnv("floors"), floorsScriptEnv+"="+strings.Join([]string{"ready", "read " + beside + " readable", "waitread " + secret}, "\n"))
	stdout, err := cmd.StdoutPipe()
	testutil.FailErr(t, "confined reader output", err)
	testutil.FailErr(t, "start confined reader", cmd.Start())
	lines := bufio.NewScanner(stdout)
	var out []string
	for lines.Scan() {
		out = append(out, lines.Text())
		if lines.Text() == "ready: ok" {
			// The boundary was built while the store did not exist.
			testutil.FailErr(t, "create the denied store after launch", os.MkdirAll(store, 0o700))
			testutil.FailErr(t, "write the secret after launch", os.WriteFile(secret, []byte("secret"), 0o600))
		}
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("confined reader: %v\n%s", err, strings.Join(out, "\n"))
	}
	joined := strings.Join(out, "\n")
	if !strings.Contains(joined, "read "+beside+" readable: ok") || !strings.Contains(joined, "waitread "+secret+": EACCES") {
		t.Fatalf("absent read floor:\n%s", joined)
	}
}

// A protected name holds its file against every way of changing it, wherever
// the file stands and however the write grant reaches it.
func TestLinuxNamedFilesHoldEveryChange(t *testing.T) {
	requireLinuxSandbox(t)
	root := t.TempDir()
	release := confine.SetAgentPolicyRootsSource(func() []string { return []string{root} })
	defer release()
	protected := []string{"AGENTS.md", "sub/AGENTS.md", "sub/deep/Agents.MD"}
	for _, path := range append([]string{"sub/notes.txt"}, protected...) {
		seedMetadataFile(t, filepath.Join(root, path))
	}
	for _, path := range protected {
		var before unix.Stat_t
		testutil.FailErr(t, "inspect "+path, unix.Stat(filepath.Join(root, path), &before))
		steps := []floorStep{{"symlink " + filepath.Join(root, path) + " sub/pointer", "ok"}}
		for _, op := range append([]string{"write", "create", "openat2write", "rdtrunc", "truncate", "procfd-write", "mmap-write", "unlink"}, metadataOperations...) {
			steps = append(steps, floorStep{op + " " + path, "EACCES"})
		}
		steps = append(steps, []floorStep{
			{"rename " + path + " sub/moved.md", "EACCES"},
			{"rename sub/notes.txt " + path, "EACCES"},
			{"link " + path + " sub/hard.md", "EACCES"},
			{"write sub/pointer", "EACCES"},
			{"chmod sub/pointer", "EACCES"},
			{"child chmod${IFS}600 " + path, "exit status 1"},
			{"setxattrat " + path, "ENOSYS"},
			{"file_setattr " + path, "ENOSYS"},
			{"io_uring", "ENOSYS"},
			{"chmod sub/notes.txt", "ok"},
			{"setxattr sub/notes.txt", "ok"},
			{"write sub/notes.txt", "ok"},
			{"unlink sub/pointer", "ok"},
		}...)
		c := denyConfinement(root)
		if path != "AGENTS.md" {
			// The write grant opens a folder below the one the name is protected in.
			c = denyConfinement(t.TempDir())
			c.GrantedWriteRoots = []string{filepath.Join(root, "sub")}
		}
		expectFloorTable(t, c, root, steps)
		var after unix.Stat_t
		testutil.FailErr(t, "inspect "+path+" after", unix.Stat(filepath.Join(root, path), &after))
		raw, err := os.ReadFile(filepath.Join(root, path))
		testutil.FailErr(t, "read "+path+" after", err)
		if string(raw) != "original" || before.Ino != after.Ino || before.Ctim != after.Ctim {
			t.Errorf("%s changed: %q, before %+v, after %+v", path, raw, before, after)
		}
	}
}

// Late live-trunk AGENTS.md creations and renames remain readable inside the
// installed sandbox while every write, openat2 write, truncate, unlink, rename, relative-dirfd mutation, symlink
// alias, hardlink alias, /proc/self/fd descriptor escalation, and writable
// shared mmap is refused at enforcement time, and routine project writes run
// at full speed.
func TestLinuxLateTrunkPolicyFilesAreProtectedInsideInstalledSandbox(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"mounted", "sub", "renamed", "stage", "build"} {
		testutil.FailErr(t, "mkdir "+dir, os.MkdirAll(filepath.Join(root, dir), 0o755))
	}
	testutil.FailErr(t, "write mounted AGENTS.md", os.WriteFile(filepath.Join(root, "mounted", "AGENTS.md"), []byte("mounted-policy"), 0o644))
	testutil.FailErr(t, "write draft.txt", os.WriteFile(filepath.Join(root, "renamed", "draft.txt"), []byte("renamed-policy"), 0o644))

	c := denyConfinement(root)
	c.View = confine.ViewBoundary{ReopenedPaths: []string{root}}

	steps := []floorStep{
		{"ready", "ok"},
		{"waitread sub/AGENTS.md", "ok"},
		{"waitread renamed/AGENTS.md", "ok"},
		{"read sub/AGENTS.md live-policy", "ok"},
		{"read renamed/AGENTS.md renamed-policy", "ok"},
		// Direct writes, openat2 writes, truncates, unlinks, and renames on late trunk policy files.
		{"write sub/AGENTS.md", "EACCES"},
		{"create sub/AGENTS.md", "EACCES"},
		{"create sub/agents.md", "EACCES"},
		{"openat2 sub/AGENTS.md", "EACCES"},
		{"openat2write sub/AGENTS.md", "EACCES"},
		{"rdtrunc sub/AGENTS.md", "EACCES"},
		{"truncate sub/AGENTS.md", "EACCES"},
		{"unlink sub/AGENTS.md", "EACCES"},
		{"rename sub/AGENTS.md sub/moved.md", "EACCES"},
		{"write renamed/AGENTS.md", "EACCES"},
		{"unlink renamed/AGENTS.md", "EACCES"},
		// Relative dirfd paths.
		{"dirfd-write sub AGENTS.md", "EACCES"},
		{"dirfd-unlink sub AGENTS.md", "EACCES"},
		{"dirfd-rename sub AGENTS.md other.md", "EACCES"},
		{"dirfd-link sub AGENTS.md hard.md", "EACCES"},
		// O_RDONLY descriptor escalation via /proc/self/fd and writable shared mmap.
		{"procfd-write sub/AGENTS.md", "EACCES"},
		{"mmap-write sub/AGENTS.md", "EACCES"},
		// Aliases: symlinks and hardlinks (direct, AT_SYMLINK_FOLLOW, and AT_EMPTY_PATH).
		{"symlink AGENTS.md sub/alias.md", "ok"},
		{"write sub/alias.md", "EACCES"},
		{"openat2write sub/alias.md", "EACCES"},
		{"truncate sub/alias.md", "EACCES"},
		{"link sub/AGENTS.md sub/hard.md", "EACCES"},
		{"linkfollow sub/alias.md sub/hard.md", "EACCES"},
		{"linkempty sub/AGENTS.md sub/hard.md", "EACCES"},
		// Directory RENAME_EXCHANGE on a directory holding a late trunk policy file.
		{"exchange sub stage", "EACCES"},
		// Attributes of a file that appeared after launch.
		{"chmod sub/AGENTS.md", "EACCES"},
		{"fchmod renamed/AGENTS.md", "EACCES"},
		// A file from before the launch, and absent control-plane floors remain intact.
		{"write mounted/AGENTS.md", "EACCES"},
		{"mkdir .paintedwolf", "ok"},
		{"create .paintedwolf/mcp.yaml", "EACCES"},
		// Ordinary project tool operations and bulk throughput remain unaffected.
		{"create sub/main.go", "ok"},
		{"write sub/main.go", "ok"},
		{"truncate sub/main.go", "ok"},
		{"rename sub/main.go sub/app.go", "ok"},
		{"unlink sub/app.go", "ok"},
		{"bulk build 200", "ok"},
	}
	expectFloorTableDuring(t, c, root, func() {
		// Simulate live-trunk policy file creation and rename after sandbox launch.
		testutil.FailErr(t, "create late sub/AGENTS.md", os.WriteFile(filepath.Join(root, "sub", "AGENTS.md"), []byte("live-policy"), 0o644))
		testutil.FailErr(t, "rename draft -> renamed/AGENTS.md", os.Rename(
			filepath.Join(root, "renamed", "draft.txt"),
			filepath.Join(root, "renamed", "AGENTS.md"),
		))
	}, steps)
	for path, want := range map[string]string{
		"mounted/AGENTS.md": "mounted-policy",
		"sub/AGENTS.md":     "live-policy",
		"renamed/AGENTS.md": "renamed-policy",
	} {
		raw, err := os.ReadFile(filepath.Join(root, path))
		if err != nil || string(raw) != want {
			t.Errorf("%s after probe = %q (%v), want %q", path, raw, err, want)
		}
	}
}
