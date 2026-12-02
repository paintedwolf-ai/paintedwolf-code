//go:build darwin

package confine_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Only macOS references a socket through a private hard link. Linux retains a
// descriptor, which leaves no name to mutate.
func TestSocketReferenceAliasCannotBeMutatedFromBroadWriteRoot(t *testing.T) {
	self := requireLiveBoundary(t)
	for _, mutation := range []string{"unlink-alias", "rename-alias", "rename-private-directory", "rename-alias-root", "rename-config-root", "rename-ancestor"} {
		t.Run(mutation, func(t *testing.T) {
			broad := shortTempDir(t)
			ancestor := filepath.Join(broad, "ancestor")
			state := filepath.Join(ancestor, "state")
			t.Setenv("LYCAON_CONFIG_DIR", state)
			path := filepath.Join(broad, "service.sock")
			listener, err := net.Listen("unix", path)
			testutil.FailErr(t, "listen on fixture socket", err)
			defer listener.Close()
			lease, err := socketref.Capture(path)
			testutil.FailErr(t, "capture socket reference", err)
			defer lease.Close()
			aliases, err := filepath.Glob(filepath.Join(state, "socket-references", "service-*", "socket"))
			if err != nil || len(aliases) != 1 {
				t.Fatalf("alias fixture: %v, %v", aliases, err)
			}
			alias := aliases[0]
			source := alias
			switch mutation {
			case "rename-private-directory":
				source = filepath.Dir(alias)
			case "rename-alias-root":
				source = filepath.Dir(filepath.Dir(alias))
			case "rename-config-root":
				source = state
			case "rename-ancestor":
				source = ancestor
			}
			c := confine.Confinement{Roots: []string{broad}, Network: confine.NetworkDeny}
			escapeAssertWriteLands(t, self, c, filepath.Join(broad, "ordinary.txt"))
			var code int
			var output string
			if mutation == "unlink-alias" {
				code, output = confinedRun(t, self, c, "/bin/rm", alias)
			} else {
				destination := filepath.Join(broad, "relocated")
				code, output = confinedRun(t, self, c, "/bin/mv", source, destination)
				if code == 0 {
					if err := os.Rename(destination, source); err != nil {
						t.Fatalf("restore owned fixture: %v", err)
					}
				}
			}
			if code == 0 {
				t.Fatalf("confined alias mutation succeeded: %s", output)
			}
			client, err := lease.DialContext(t.Context())
			if err != nil {
				t.Fatalf("retained original after refused mutation: %v", err)
			}
			defer client.Close()
			accepted, err := listener.Accept()
			testutil.FailErr(t, "accept fixture socket connection", err)
			_ = accepted.Close()
		})
	}
}

func TestShortSocketNamespaceIsProtectedWithoutAnySocketGrant(t *testing.T) {
	self := requireLiveBoundary(t)
	root := shortTempDir(t)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(root, "state"))
	path := filepath.Join(root, "service")
	listener, err := net.Listen("unix", path)
	testutil.FailErr(t, "listen for protected address fixture", err)
	defer listener.Close()
	owner, err := socketref.Capture(path)
	testutil.FailErr(t, "capture protected address fixture", err)
	defer owner.Close()
	endpoint, err := owner.Endpoint("unix")
	testutil.FailErr(t, "create protected short address", err)
	shortRoot := filepath.Dir(filepath.Dir(endpoint))
	workspace := filepath.Join(root, "workspace")
	testutil.FailErr(t, "create namespace probe workspace", os.Mkdir(workspace, 0700))
	future := shortRoot + "-future"
	c := confine.Confinement{Roots: []string{workspace}, GrantedWriteRoots: []string{shortRoot, future}, Network: confine.NetworkDeny}
	for _, target := range []string{endpoint, filepath.Join(shortRoot, "d"), shortRoot} {
		before, err := os.Lstat(target)
		testutil.FailErr(t, "inspect protected namespace before mutation", err)
		_, output := confinedRun(t, self, c, "/bin/rm", "-rf", target)
		after, err := os.Lstat(target)
		if err != nil || before.Sys().(*syscall.Stat_t).Ino != after.Sys().(*syscall.Stat_t).Ino {
			t.Fatalf("unreviewed command changed service namespace %q: error=%v, output=%s", target, err, output)
		}
	}
	// Namespace protection exists before a particular reference is created.
	code, output := confinedRun(t, self, c, "/bin/mkdir", future)
	if _, err := os.Lstat(future); !os.IsNotExist(err) {
		_ = os.Remove(future)
		t.Fatalf("unreviewed command precreated service namespace: code=%d, error=%v, output=%s", code, err, output)
	}
	profile, err := confine.BuildSeatbeltProfile(c)
	testutil.FailErr(t, "render protected namespace floor", err)
	if !strings.Contains(profile, "paintedwolf-socket-") {
		t.Fatal("short namespace has no compiled control-plane floor")
	}
}

func TestRetainedNativeGrantCannotBecomeSeatbeltPathnameAuthority(t *testing.T) {
	root := shortTempDir(t)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(root, "state"))
	path := filepath.Join(root, "service")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("native listener: %v", err)
	}
	defer listener.Close()
	lease, err := socketref.Capture(path)
	if err != nil {
		t.Fatalf("native reference: %v", err)
	}
	defer lease.Close()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatalf("native resolved label: %v", err)
	}
	workspace := filepath.Join(root, "workspace")
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatalf("workspace: %v", err)
	}
	c := confine.Confinement{Roots: []string{workspace}, Network: confine.NetworkDeny, SocketGrants: []confine.SocketGrant{{ApprovedPath: path, ResolvedPath: resolved, Binding: lease.Binding()}}}
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("executable: %v", err)
	}
	command, cleanup, err := confinetest.Command(t.Context(), self, "/usr/bin/true", nil, c)
	defer cleanup()
	var refused *confine.SocketResolveError
	if command != nil || !errors.As(err, &refused) || refused.Code != confine.SocketResolveChanged {
		t.Fatalf("native grant became pathname command: command=%v, err=%v", command, err)
	}
}

func TestDarwinSessionScratchAllowsSocketBindWithIndependentConnectAuthority(t *testing.T) {
	self := requireLiveBoundary(t)
	own, reviewed, outside := shortTempDir(t), shortTempDir(t), shortTempDir(t)
	c := confine.Confinement{Workspaces: confine.WorkspaceRoots{SessionScratch: own}, GrantedWriteRoots: []string{reviewed}, Network: confine.NetworkDeny}
	const bind = `IO::Socket::UNIX->new(Type => SOCK_STREAM, Local => $ARGV[0], Listen => 1) or die "bind: $!";`
	const rejectedBind = `my $sock = IO::Socket::UNIX->new(Type => SOCK_STREAM, Local => $ARGV[0], Listen => 1); exit(!$sock && ($!{EPERM} || $!{EACCES}) ? 0 : 1);`
	const rejectedConnect = `my $sock = IO::Socket::UNIX->new(Type => SOCK_STREAM, Peer => $ARGV[0]); exit(!$sock && ($!{EPERM} || $!{EACCES}) ? 0 : 1);`
	for _, test := range []struct{ name, program, path string }{
		{"private bind", bind, filepath.Join(own, "published")},
		{"reviewed write grant", bind, filepath.Join(reviewed, "published")},
		{"unreviewed bind", rejectedBind, filepath.Join(outside, "published")},
		{"scratch service connection", rejectedConnect, filepath.Join(own, "host")},
		{"reviewed folder service connection", rejectedConnect, filepath.Join(reviewed, "host")},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.program == rejectedConnect {
				listenUnix(t, test.path)
			}
			if code, out := confinedRun(t, self, c, "/usr/bin/perl", "-MIO::Socket::UNIX", "-MSocket", "-e", test.program, test.path); code != 0 {
				t.Fatalf("socket operation exit %d: %s", code, out)
			}
		})
	}
}

const (
	sysvForeignTestFlag = "-test.run=^TestDarwinSysVForeignProbeProcess$"
	sysvForeignSeed     = "host-seed"
	sysvForeignWritten  = "confined!"
)

type sysvForeignResult struct {
	ShmRead        string `json:"shm_read"`
	ShmReadErrno   int    `json:"shm_read_errno"`
	ShmWriteOK     bool   `json:"shm_write_ok"`
	ShmWriteErrno  int    `json:"shm_write_errno"`
	SemBefore      int    `json:"sem_before"`
	SemBeforeErrno int    `json:"sem_before_errno"`
	SemRaiseOK     bool   `json:"sem_raise_ok"`
	SemRaiseErrno  int    `json:"sem_raise_errno"`
	SemAfter       int    `json:"sem_after"`
	SemAfterErrno  int    `json:"sem_after_errno"`
	SemRemoveOK    bool   `json:"sem_remove_ok"`
	SemRemoveErrno int    `json:"sem_remove_errno"`
}

func errnoInt(err error) int {
	var e syscall.Errno
	if errors.As(err, &e) {
		return int(e)
	}
	return 0
}

func TestDarwinSysVForeignProbeProcess(t *testing.T) {
	if os.Getenv(sysvProbeEnv) != "foreign" {
		return
	}
	if err := runDarwinSysVForeignProbe(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func runDarwinSysVForeignProbe() error {
	shmID, err := strconv.Atoi(os.Getenv(sysvShmIDEnv))
	if err != nil {
		return fmt.Errorf("parse %s: %w", sysvShmIDEnv, err)
	}
	semID, err := strconv.Atoi(os.Getenv(sysvSemIDEnv))
	if err != nil {
		return fmt.Errorf("parse %s: %w", sysvSemIDEnv, err)
	}

	var res sysvForeignResult
	if data, err := confinetest.SysVShmRead(shmID, len(sysvForeignSeed)); err != nil {
		res.ShmReadErrno = errnoInt(err)
	} else {
		res.ShmRead = string(data)
	}
	if err := confinetest.SysVShmWrite(shmID, []byte(sysvForeignWritten)); err != nil {
		res.ShmWriteErrno = errnoInt(err)
	} else {
		res.ShmWriteOK = true
	}
	if val, err := confinetest.SysVSemGetVal(semID); err != nil {
		res.SemBeforeErrno = errnoInt(err)
	} else {
		res.SemBefore = val
	}
	if err := confinetest.SysVSemAdd(semID, 1); err != nil {
		res.SemRaiseErrno = errnoInt(err)
	} else {
		res.SemRaiseOK = true
	}
	if val, err := confinetest.SysVSemGetVal(semID); err != nil {
		res.SemAfterErrno = errnoInt(err)
	} else {
		res.SemAfter = val
	}
	if err := confinetest.SysVSemRemove(semID); err != nil {
		res.SemRemoveErrno = errnoInt(err)
	} else {
		res.SemRemoveOK = true
	}
	return json.NewEncoder(os.Stdout).Encode(res)
}

// TestDarwinConfinedSysVIPCReachesSameUserObjects pins the documented macOS
// SysV IPC cost so docs/security.md cannot drift from the applied profile.
func TestDarwinConfinedSysVIPCReachesSameUserObjects(t *testing.T) {
	helper := requireLiveBoundary(t)
	testBin, err := os.Executable()
	testutil.FailErr(t, "locate test executable", err)

	shmID, err := confinetest.SysVShmCreate(4096)
	testutil.FailErr(t, "create host SysV segment", err)
	shmRemoved := false
	t.Cleanup(func() {
		if !shmRemoved {
			_ = confinetest.SysVShmRemove(shmID)
		}
	})
	testutil.FailErr(t, "seed host SysV segment", confinetest.SysVShmWrite(shmID, []byte(sysvForeignSeed)))

	semID, err := confinetest.SysVSemCreate()
	testutil.FailErr(t, "create host SysV semaphore", err)
	t.Cleanup(func() { _ = confinetest.SysVSemRemove(semID) })
	testutil.FailErr(t, "initialize host SysV semaphore", confinetest.SysVSemSetVal(semID, 0))

	c := confine.Confinement{
		Roots:   liveBoundaryRoots(t.TempDir()),
		Network: confine.NetworkDeny,
	}
	cmd, cleanup, err := confinetest.Command(t.Context(), helper, testBin, []string{sysvForeignTestFlag}, c)
	testutil.FailErr(t, "build confined command", err)
	cmd.Env = append(os.Environ(),
		sysvProbeEnv+"=foreign",
		sysvShmIDEnv+"="+strconv.Itoa(shmID),
		sysvSemIDEnv+"="+strconv.Itoa(semID),
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, runErr := cmd.Output()
	cleanup()
	if runErr != nil {
		t.Fatalf("confined foreign SysV probe failed: %v\nstdout: %s\nstderr: %s", runErr, stdout, stderr.String())
	}

	var got sysvForeignResult
	testutil.FailErr(t, "decode foreign SysV result", json.Unmarshal(stdout, &got))

	outsideAfter, err := confinetest.SysVShmRead(shmID, len(sysvForeignWritten))
	testutil.FailErr(t, "read host SysV segment after confined write", err)
	testutil.FailErr(t, "remove host SysV segment", confinetest.SysVShmRemove(shmID))
	shmRemoved = true

	_, outsideSemErr := confinetest.SysVSemGetVal(semID)

	if got.ShmReadErrno != 0 || got.ShmRead != sysvForeignSeed {
		t.Fatalf("foreign shm read = (%q, errno=%d), want (%q, 0)", got.ShmRead, got.ShmReadErrno, sysvForeignSeed)
	}
	if got.ShmWriteErrno != 0 || !got.ShmWriteOK {
		t.Fatalf("foreign shm write = (ok=%v, errno=%d), want (true, 0)", got.ShmWriteOK, got.ShmWriteErrno)
	}
	if string(outsideAfter) != sysvForeignWritten {
		t.Fatalf("host segment after confined write = %q, want %q", string(outsideAfter), sysvForeignWritten)
	}
	if got.SemBeforeErrno != 0 || got.SemBefore != 0 {
		t.Fatalf("foreign sem before = (%d, errno=%d), want (0, 0)", got.SemBefore, got.SemBeforeErrno)
	}
	if got.SemRaiseErrno != 0 || !got.SemRaiseOK {
		t.Fatalf("foreign sem raise = (ok=%v, errno=%d), want (true, 0)", got.SemRaiseOK, got.SemRaiseErrno)
	}
	if got.SemAfterErrno != 0 || got.SemAfter != 1 {
		t.Fatalf("foreign sem after = (%d, errno=%d), want (1, 0)", got.SemAfter, got.SemAfterErrno)
	}
	if got.SemRemoveErrno != 0 || !got.SemRemoveOK {
		t.Fatalf("foreign sem remove = (ok=%v, errno=%d), want (true, 0)", got.SemRemoveOK, got.SemRemoveErrno)
	}
	if !errors.Is(outsideSemErr, syscall.EINVAL) && !errors.Is(outsideSemErr, syscall.EIDRM) {
		t.Fatalf("host sem getval after confined removal = %v, want EINVAL or EIDRM", outsideSemErr)
	}
}
