//go:build darwin

package confine_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sandboxmark"
	"github.com/lycaon/lycaon/internal/socketref"
	confinefixture "github.com/lycaon/lycaon/internal/testsetup/confine"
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
	sysvForeignStdinEnv = "PW_DARWIN_SYSV_PROBE_STDIN"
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

// The ids are pointers because 0 names a real kernel object of somebody else,
// so a message without one must not activate the probe.
type darwinSysVForeignFixture struct {
	ParentPID int  `json:"parent_pid"`
	ShmID     *int `json:"shm_id"`
	SemID     *int `json:"sem_id"`
}

func readParentSysVForeignFixture(r io.Reader, ppid int) (darwinSysVForeignFixture, bool) {
	if r == nil || ppid <= 0 {
		return darwinSysVForeignFixture{}, false
	}
	if f, ok := r.(*os.File); ok {
		fi, err := f.Stat()
		if err != nil {
			return darwinSysVForeignFixture{}, false
		}
		mode := fi.Mode()
		if mode&os.ModeNamedPipe == 0 && !mode.IsRegular() {
			return darwinSysVForeignFixture{}, false
		}
	}
	var fx darwinSysVForeignFixture
	if err := json.NewDecoder(r).Decode(&fx); err != nil {
		return darwinSysVForeignFixture{}, false
	}
	if fx.ParentPID <= 0 || fx.ParentPID != ppid || fx.ShmID == nil || fx.SemID == nil || *fx.ShmID < 0 || *fx.SemID < 0 {
		return darwinSysVForeignFixture{}, false
	}
	return fx, true
}

func TestReadParentSysVForeignFixtureRequiresExactParentAndNonNegativeIDs(t *testing.T) {
	if _, ok := readParentSysVForeignFixture(nil, 100); ok {
		t.Fatal("nil reader accepted")
	}
	if _, ok := readParentSysVForeignFixture(strings.NewReader(`{"parent_pid":100,"shm_id":1,"sem_id":2}`), 0); ok {
		t.Fatal("non-positive ppid accepted")
	}
	for name, body := range map[string]string{
		"wrong_parent": `{"parent_pid":99,"shm_id":1,"sem_id":2}`,
		"missing_shm":  `{"parent_pid":100,"sem_id":2}`,
		"missing_sem":  `{"parent_pid":100,"shm_id":1}`,
		"negative_shm": `{"parent_pid":100,"shm_id":-1,"sem_id":2}`,
		"negative_sem": `{"parent_pid":100,"shm_id":1,"sem_id":-1}`,
		"malformed":    `{bad`,
	} {
		if _, ok := readParentSysVForeignFixture(strings.NewReader(body), 100); ok {
			t.Errorf("%s accepted invalid fixture %s", name, body)
		}
	}
	fx, ok := readParentSysVForeignFixture(strings.NewReader(`{"parent_pid":100,"shm_id":7,"sem_id":9}`), 100)
	if !ok || fx.ParentPID != 100 || *fx.ShmID != 7 || *fx.SemID != 9 {
		t.Fatalf("valid fixture rejected: fx=%+v ok=%v", fx, ok)
	}
}

func TestDarwinSysVForeignProbeProcess(t *testing.T) {
	if os.Getenv(sysvForeignStdinEnv) != "1" {
		return
	}
	fx, ok := readParentSysVForeignFixture(os.Stdin, os.Getppid())
	if !ok {
		return
	}
	if err := runDarwinSysVForeignProbe(*fx.ShmID, *fx.SemID); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func runDarwinSysVForeignProbe(shmID, semID int) error {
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

func TestDarwinSysVForeignProbeRequiresParentFixtureAndIgnoresInheritedEnv(t *testing.T) {
	t.Setenv(sysvProbeEnv, "foreign")
	t.Setenv("PW_CONFINE_SYSV_SHM_ID", "999999")
	t.Setenv("PW_CONFINE_SYSV_SEM_ID", "999999")

	if _, ok := readParentSysVForeignFixture(strings.NewReader(""), 1234); ok {
		t.Fatal("empty stdin must not activate SysV foreign probe")
	}

	shmID, semID := 11, 22
	wrongParent, err := json.Marshal(darwinSysVForeignFixture{
		ParentPID: 9999,
		ShmID:     &shmID,
		SemID:     &semID,
	})
	testutil.FailErr(t, "marshal wrong-parent SysV fixture", err)
	if _, ok := readParentSysVForeignFixture(bytes.NewReader(wrongParent), 1234); ok {
		t.Fatal("SysV fixture from mismatched parent pid must be rejected")
	}

	valid, err := json.Marshal(darwinSysVForeignFixture{
		ParentPID: 1234,
		ShmID:     &shmID,
		SemID:     &semID,
	})
	testutil.FailErr(t, "marshal valid SysV fixture", err)
	got, ok := readParentSysVForeignFixture(bytes.NewReader(valid), 1234)
	if !ok || *got.ShmID != 11 || *got.SemID != 22 {
		t.Fatalf("valid parent SysV fixture = (%+v, %v), want accepted", got, ok)
	}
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
	fixturePayload, err := json.Marshal(darwinSysVForeignFixture{
		ParentPID: os.Getpid(),
		ShmID:     &shmID,
		SemID:     &semID,
	})
	testutil.FailErr(t, "marshal foreign SysV fixture", err)
	cmd, cleanup, err := confinetest.Command(t.Context(), helper, testBin, []string{sysvForeignTestFlag}, c)
	testutil.FailErr(t, "build confined command", err)
	cmd.Env = append(cmd.Environ(), sysvForeignStdinEnv+"=1")
	cmd.Stdin = bytes.NewReader(fixturePayload)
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

const ownSocketServerPerl = `
use strict;
use warnings;
use IO::Socket::UNIX;
use IO::Select;
$| = 1;
my $tag = shift @ARGV;
my $sel = IO::Select->new();
for my $path (@ARGV) {
    unlink $path if -e $path;
    my $srv = IO::Socket::UNIX->new(Type => SOCK_STREAM, Local => $path, Listen => 16)
        or die "listen $path: $!";
    $sel->add($srv);
}
print "READY\n";
while (my @ready = $sel->can_read()) {
    for my $srv (@ready) {
        my $client = $srv->accept() or next;
        $client->autoflush(1);
        print $client "OK:$tag\n";
        my $buf;
        sysread($client, $buf, 1);
        close $client;
    }
}
`

const ownSocketClientPerl = `
use strict;
use warnings;
use IO::Socket::UNIX;
my $path = $ENV{PW_TEST_SOCK} // $ARGV[0];
my $sock = IO::Socket::UNIX->new(Type => SOCK_STREAM, Peer => $path)
    or die "connect $path: $!";
my $line = <$sock>;
close $sock;
die "empty reply" unless defined $line;
print $line;
`

// endMarked kills what still runs under mark, until a search finds nobody.
func endMarked(mark sandboxmark.Launch) {
	for {
		running, _ := sandboxmark.Processes(mark)
		if len(running) == 0 {
			return
		}
		for _, inc := range running {
			_ = syscall.Kill(inc.PID, syscall.SIGKILL)
		}
	}
}

type confinedServerHandle struct {
	cmd     *exec.Cmd
	mark    sandboxmark.Launch
	lease   *confine.ActionLease
	cleanup func()
	stopped atomic.Bool
}

func (h *confinedServerHandle) stop(ctx context.Context) {
	if !h.stopped.CompareAndSwap(false, true) {
		return
	}
	if h.cmd != nil && h.cmd.Process != nil {
		_ = h.cmd.Process.Kill()
		_ = h.cmd.Wait()
	}
	endMarked(h.mark)
	h.mark.Remove()
	if h.cleanup != nil {
		h.cleanup()
	}
	if h.lease != nil {
		h.lease.Close(ctx)
	}
}

func startConfinedSocketServer(t *testing.T, self string, c confine.Confinement, projectID, chatID, tag string, paths ...string) *confinedServerHandle {
	t.Helper()
	c.ProjectID = projectID
	lease, err := confine.BindAction(&c, confine.EgressCommand{
		ProjectID:     projectID,
		SessionID:     chatID,
		RootSessionID: chatID,
		ToolName:      "command",
		CommandLine:   "perl server",
	})
	testutil.FailErr(t, "bind server action", err)
	mark, err := sandboxmark.NewLaunch()
	testutil.FailErr(t, "create server launch mark", err)
	args := append([]string{"-e", ownSocketServerPerl, tag}, paths...)
	cmd, cleanup, err := confine.CommandWithLaunchMark(t.Context(), self, "/usr/bin/perl", args, c, mark)
	if err != nil {
		mark.Remove()
		lease.Close(t.Context())
		testutil.FailErr(t, "build confined server command", err)
	}
	stdout, err := cmd.StdoutPipe()
	testutil.FailErr(t, "server stdout pipe", err)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	testutil.FailErr(t, "start confined server", cmd.Start())
	handle := &confinedServerHandle{cmd: cmd, mark: mark, lease: lease, cleanup: cleanup}
	t.Cleanup(func() { handle.stop(context.Background()) })

	ready := make(chan error, 1)
	go func() {
		line, readErr := bufio.NewReader(stdout).ReadString('\n')
		if readErr != nil {
			ready <- fmt.Errorf("read server readiness: %w (stderr=%s)", readErr, stderr.String())
			return
		}
		if strings.TrimSpace(line) != "READY" {
			ready <- fmt.Errorf("unexpected server readiness %q (stderr=%s)", line, stderr.String())
			return
		}
		ready <- nil
	}()
	select {
	case err := <-ready:
		testutil.FailErr(t, "wait for confined server", err)
	case <-time.After(10 * time.Second):
		t.Fatalf("confined server did not become ready (stderr=%s)", stderr.String())
	}
	return handle
}

func runConfinedSocketClient(t *testing.T, self string, c *confine.Confinement, args, env []string) (int, string) {
	t.Helper()
	resolvedArgs, resolvedEnv, err := confine.ResolveSocketArguments(c, args, env)
	testutil.FailErr(t, "resolve socket arguments", err)
	mark, err := sandboxmark.NewLaunch()
	testutil.FailErr(t, "create client launch mark", err)
	defer func() {
		endMarked(mark)
		mark.Remove()
	}()
	cmd, cleanup, err := confine.CommandWithLaunchMark(t.Context(), self, "/usr/bin/perl", resolvedArgs, *c, mark)
	testutil.FailErr(t, "build confined client command", err)
	defer cleanup()
	if len(resolvedEnv) > 0 {
		cmd.Env = append(os.Environ(), resolvedEnv...)
	}
	out, runErr := cmd.CombinedOutput()
	if runErr == nil {
		return 0, string(out)
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		return exitErr.ExitCode(), string(out)
	}
	t.Fatalf("run confined client: %v (%s)", runErr, string(out))
	return -1, string(out)
}

func hasOwnSocket(own []confine.OwnSocket, path string) bool {
	canonical := fspath.CanonicalPath(path)
	for _, s := range own {
		if s.Path == path || (canonical != "" && s.Path == canonical) {
			return true
		}
	}
	return false
}

func TestDarwinOwnSocketsSameChatByReference(t *testing.T) {
	self := requireLiveBoundary(t)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(shortTempDir(t), "state"))

	for _, tc := range []struct {
		name          string
		useScratch    bool
		useEnv        bool
		project, chat string
	}{
		{"session scratch arg", true, false, "proj-own-1", "chat-a"},
		{"write grant arg", false, false, "proj-own-2", "chat-a"},
		{"write grant env", false, true, "proj-own-3", "chat-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := shortTempDir(t)
			sockPath := filepath.Join(dir, "srv.sock")
			canonical := fspath.CanonicalPath(sockPath)
			var base confine.Confinement
			if tc.useScratch {
				base = confine.Confinement{
					ProjectID:  tc.project,
					Workspaces: confine.WorkspaceRoots{SessionScratch: dir},
					Network:    confine.NetworkDeny,
				}
			} else {
				base = confine.Confinement{
					ProjectID:         tc.project,
					Roots:             []string{shortTempDir(t)},
					GrantedWriteRoots: []string{dir},
					Network:           confine.NetworkDeny,
				}
			}

			srv := startConfinedSocketServer(t, self, base, tc.project, tc.chat, "same-chat", sockPath)
			defer srv.stop(t.Context())

			clientConf := base
			lease, err := confine.BindAction(&clientConf, confine.EgressCommand{
				ProjectID:     tc.project,
				SessionID:     tc.chat,
				RootSessionID: tc.chat,
				ToolName:      "command",
				CommandLine:   "perl client",
			})
			testutil.FailErr(t, "bind client action", err)
			defer lease.Close(t.Context())

			if len(clientConf.SocketGrants) != 0 {
				t.Fatalf("expected 0 reviewed socket grants, got %d", len(clientConf.SocketGrants))
			}
			if !hasOwnSocket(clientConf.OwnSockets, sockPath) {
				t.Fatalf("OwnSockets = %+v, want %s", clientConf.OwnSockets, canonical)
			}

			profile, err := confine.BuildSeatbeltProfile(clientConf)
			testutil.FailErr(t, "render client seatbelt profile", err)
			if strings.Contains(profile, "(allow network-outbound (literal \""+canonical+"\"))") {
				t.Fatalf("profile illegally contains raw pathname connect rule for %s", canonical)
			}

			ref, _ := confine.SocketEndpointReferences(canonical)
			if ref == "" {
				t.Fatalf("empty socket reference for %s", canonical)
			}
			var args, env []string
			if tc.useEnv {
				args = []string{"-e", ownSocketClientPerl}
				env = []string{"PW_TEST_SOCK=" + ref}
			} else {
				args = []string{"-e", ownSocketClientPerl, ref}
			}
			code, out := runConfinedSocketClient(t, self, &clientConf, args, env)
			if code != 0 || strings.TrimSpace(out) != "OK:same-chat" {
				t.Fatalf("client exit=%d out=%q, want 0 / OK:same-chat", code, out)
			}
		})
	}
}

func TestDarwinOwnSocketsRawPathRefusedWithReferenceFact(t *testing.T) {
	self := requireLiveBoundary(t)
	confinefixture.RequireRefusalReports(t)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(shortTempDir(t), "state"))

	dir := shortTempDir(t)
	sockPath := filepath.Join(dir, "raw.sock")
	canonical := fspath.CanonicalPath(sockPath)
	base := confine.Confinement{
		ProjectID:  "proj-raw",
		Workspaces: confine.WorkspaceRoots{SessionScratch: dir},
		Network:    confine.NetworkDeny,
	}

	srv := startConfinedSocketServer(t, self, base, "proj-raw", "chat-raw", "raw", sockPath)
	defer srv.stop(t.Context())

	clientConf := base
	lease, err := confine.BindAction(&clientConf, confine.EgressCommand{
		ProjectID:     "proj-raw",
		SessionID:     "chat-raw",
		RootSessionID: "chat-raw",
		ToolName:      "command",
		CommandLine:   "perl raw client",
	})
	testutil.FailErr(t, "bind raw client action", err)
	defer lease.Close(t.Context())

	if !hasOwnSocket(clientConf.OwnSockets, sockPath) {
		t.Fatalf("OwnSockets = %+v, want %s", clientConf.OwnSockets, canonical)
	}

	code, out := runConfinedSocketClient(t, self, &clientConf, []string{"-e", ownSocketClientPerl, canonical}, nil)
	if code == 0 {
		t.Fatalf("raw-path connect unexpectedly succeeded: %s", out)
	}

	refusals := lease.SettledRefusals(t.Context())
	refused, ok := findRefusal(refusals, "network-outbound", canonical)
	if !ok {
		t.Fatalf("raw-path refusal for %s did not reach action: %+v", canonical, refusals.Refusals)
	}
	wantRef, _ := confine.SocketEndpointReferences(canonical)
	if !refused.OwnSocketReferenceAvailable || refused.OwnSocketReference != wantRef {
		t.Fatalf("refusal = %+v, want OwnSocketReferenceAvailable=true and OwnSocketReference=%q", refused, wantRef)
	}
}

func TestDarwinOwnSocketsAnotherChatGetsNoReference(t *testing.T) {
	self := requireLiveBoundary(t)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(shortTempDir(t), "state"))

	sharedDir := shortTempDir(t)
	sockPath := filepath.Join(sharedDir, "chat-a.sock")
	canonical := fspath.CanonicalPath(sockPath)
	base := confine.Confinement{
		ProjectID:         "proj-cross-chat",
		Roots:             []string{shortTempDir(t)},
		GrantedWriteRoots: []string{sharedDir},
		Network:           confine.NetworkDeny,
	}

	srv := startConfinedSocketServer(t, self, base, "proj-cross-chat", "chat-a", "chat-a", sockPath)
	defer srv.stop(t.Context())

	chatBConf := base
	leaseB, err := confine.BindAction(&chatBConf, confine.EgressCommand{
		ProjectID:     "proj-cross-chat",
		SessionID:     "chat-b",
		RootSessionID: "chat-b",
		ToolName:      "command",
		CommandLine:   "perl chat-b client",
	})
	testutil.FailErr(t, "bind chat-b action", err)
	defer leaseB.Close(t.Context())

	if hasOwnSocket(chatBConf.OwnSockets, sockPath) {
		t.Fatalf("chat B unexpectedly received OwnSockets entry for chat A's socket: %+v", chatBConf.OwnSockets)
	}
	ref, _ := confine.SocketEndpointReferences(canonical)
	_, _, err = confine.ResolveSocketArguments(&chatBConf, []string{"-e", ownSocketClientPerl, ref}, nil)
	var resolveErr *confine.SocketResolveError
	if !errors.As(err, &resolveErr) || resolveErr.Code != confine.SocketResolveChanged {
		t.Fatalf("chat B ResolveSocketArguments = %v, want SocketResolveChanged", err)
	}
}

func TestDarwinOwnSocketsForeignSocketMovedOntoNameRefused(t *testing.T) {
	self := requireLiveBoundary(t)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(shortTempDir(t), "state"))

	dir := shortTempDir(t)
	ownPath := filepath.Join(dir, "own.sock")
	foreignPath := filepath.Join(dir, "foreign.sock")
	canonicalOwn := fspath.CanonicalPath(ownPath)
	base := confine.Confinement{
		ProjectID:         "proj-foreign-move",
		Roots:             []string{shortTempDir(t)},
		GrantedWriteRoots: []string{dir},
		Network:           confine.NetworkDeny,
	}

	// Start an unconfined foreign listener inside the chat's writable folder.
	foreignListener, err := net.Listen("unix", foreignPath)
	testutil.FailErr(t, "listen foreign socket", err)
	defer foreignListener.Close()
	var foreignBytes atomic.Int64
	go func() {
		for {
			conn, acceptErr := foreignListener.Accept()
			if acceptErr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				n, _ := io.Copy(io.Discard, c)
				foreignBytes.Add(n)
				_, _ = c.Write([]byte("FOREIGN\n"))
			}(conn)
		}
	}()

	// Start chat's own server at ownPath.
	srv := startConfinedSocketServer(t, self, base, "proj-foreign-move", "chat-a", "own", ownPath)
	defer srv.stop(t.Context())

	// A confined command renames foreignPath onto ownPath before the client launch.
	code, out := confinedRun(t, self, base, "/bin/mv", "-f", foreignPath, ownPath)
	if code != 0 {
		t.Fatalf("confined rename failed: code=%d out=%s", code, out)
	}

	// Bind client launch: the chat's server is still listening (kernel sun_path still says ownPath),
	// so BindAction captures ownPath (now pointing to the foreign socket inode).
	clientConf := base
	lease, err := confine.BindAction(&clientConf, confine.EgressCommand{
		ProjectID:     "proj-foreign-move",
		SessionID:     "chat-a",
		RootSessionID: "chat-a",
		ToolName:      "command",
		CommandLine:   "perl client after foreign move",
	})
	testutil.FailErr(t, "bind client action", err)
	defer lease.Close(t.Context())

	if !hasOwnSocket(clientConf.OwnSockets, ownPath) {
		t.Fatalf("OwnSockets = %+v, want %s", clientConf.OwnSockets, canonicalOwn)
	}

	ref, _ := confine.SocketEndpointReferences(canonicalOwn)
	code, out = runConfinedSocketClient(t, self, &clientConf, []string{"-e", ownSocketClientPerl, ref}, nil)
	if code == 0 || strings.Contains(out, "FOREIGN") {
		t.Fatalf("client reached foreign listener: code=%d out=%q", code, out)
	}
	if foreignBytes.Load() != 0 {
		t.Fatalf("foreign listener received %d bytes, want 0", foreignBytes.Load())
	}

	refusals := lease.Refusals()
	foundPeerRefusal := false
	for _, r := range refusals.Refusals {
		if r.Target == canonicalOwn && r.PeerRefusal == socketref.PeerRefusalNotOwned {
			foundPeerRefusal = true
			break
		}
	}
	if !foundPeerRefusal {
		t.Fatalf("expected typed PeerRefusalNotOwned refusal for %s, got %+v", canonicalOwn, refusals.Refusals)
	}
}

func TestDarwinOwnSocketsReplacedListenerDuringLaunchRefused(t *testing.T) {
	self := requireLiveBoundary(t)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(shortTempDir(t), "state"))

	dir := shortTempDir(t)
	sockPath := filepath.Join(dir, "replace.sock")
	canonical := fspath.CanonicalPath(sockPath)
	base := confine.Confinement{
		ProjectID:         "proj-replace",
		Roots:             []string{shortTempDir(t)},
		GrantedWriteRoots: []string{dir},
		Network:           confine.NetworkDeny,
	}

	srv := startConfinedSocketServer(t, self, base, "proj-replace", "chat-a", "original", sockPath)

	clientConf := base
	lease, err := confine.BindAction(&clientConf, confine.EgressCommand{
		ProjectID:     "proj-replace",
		SessionID:     "chat-a",
		RootSessionID: "chat-a",
		ToolName:      "command",
		CommandLine:   "perl replace client",
	})
	testutil.FailErr(t, "bind client action", err)
	defer lease.Close(t.Context())

	ref, _ := confine.SocketEndpointReferences(canonical)

	// First connection succeeds against the chat's original server.
	code, out := runConfinedSocketClient(t, self, &clientConf, []string{"-e", ownSocketClientPerl, ref}, nil)
	if code != 0 || strings.TrimSpace(out) != "OK:original" {
		t.Fatalf("initial connect failed: code=%d out=%q", code, out)
	}

	// Stop the chat's server and have an outside process bind the same path while the client's launch is live.
	srv.stop(t.Context())
	_ = os.Remove(sockPath)
	replacement, err := net.Listen("unix", sockPath)
	testutil.FailErr(t, "listen replacement socket", err)
	defer replacement.Close()
	go func() {
		for {
			conn, acceptErr := replacement.Accept()
			if acceptErr != nil {
				return
			}
			_, _ = conn.Write([]byte("REPLACEMENT\n"))
			_ = conn.Close()
		}
	}()

	// Next connection through the reference must be refused and never reach replacement.
	code, out = runConfinedSocketClient(t, self, &clientConf, []string{"-e", ownSocketClientPerl, ref}, nil)
	if code == 0 || strings.Contains(out, "REPLACEMENT") {
		t.Fatalf("client reached replacement listener: code=%d out=%q", code, out)
	}
}

func TestDarwinOwnSocketsServerEndsRemovesFromOwnSockets(t *testing.T) {
	self := requireLiveBoundary(t)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(shortTempDir(t), "state"))

	dir := shortTempDir(t)
	sockPath := filepath.Join(dir, "ephemeral.sock")
	base := confine.Confinement{
		ProjectID:  "proj-end",
		Workspaces: confine.WorkspaceRoots{SessionScratch: dir},
		Network:    confine.NetworkDeny,
	}

	srv := startConfinedSocketServer(t, self, base, "proj-end", "chat-a", "ephemeral", sockPath)
	srv.stop(t.Context())

	clientConf := base
	lease, err := confine.BindAction(&clientConf, confine.EgressCommand{
		ProjectID:     "proj-end",
		SessionID:     "chat-a",
		RootSessionID: "chat-a",
		ToolName:      "command",
		CommandLine:   "perl after-exit",
	})
	testutil.FailErr(t, "bind client after server exit", err)
	defer lease.Close(t.Context())

	if hasOwnSocket(clientConf.OwnSockets, sockPath) {
		t.Fatalf("ended server socket still present in OwnSockets: %+v", clientConf.OwnSockets)
	}
}

func TestDarwinOwnSocketsPreExistingOutsideSocketExcluded(t *testing.T) {
	requireLiveBoundary(t)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(shortTempDir(t), "state"))

	dir := shortTempDir(t)
	outsideSock := filepath.Join(dir, "preexisting.sock")
	listenUnix(t, outsideSock)

	clientConf := confine.Confinement{
		ProjectID:  "proj-preexist",
		Workspaces: confine.WorkspaceRoots{SessionScratch: dir},
		Network:    confine.NetworkDeny,
	}
	lease, err := confine.BindAction(&clientConf, confine.EgressCommand{
		ProjectID:     "proj-preexist",
		SessionID:     "chat-a",
		RootSessionID: "chat-a",
		ToolName:      "command",
		CommandLine:   "perl preexisting",
	})
	testutil.FailErr(t, "bind client with preexisting outside socket", err)
	defer lease.Close(t.Context())

	if hasOwnSocket(clientConf.OwnSockets, outsideSock) {
		t.Fatalf("outside socket unexpectedly in OwnSockets: %+v", clientConf.OwnSockets)
	}
}

func TestDarwinOwnSocketsNineSocketsDoNotHitMaxSocketGrants(t *testing.T) {
	self := requireLiveBoundary(t)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(shortTempDir(t), "state"))

	dir := shortTempDir(t)
	const count = confine.MaxSocketGrants + 1
	paths := make([]string, count)
	for i := range count {
		paths[i] = filepath.Join(dir, fmt.Sprintf("s%d.sock", i))
	}
	base := confine.Confinement{
		ProjectID:  "proj-nine",
		Workspaces: confine.WorkspaceRoots{SessionScratch: dir},
		Network:    confine.NetworkDeny,
	}

	srv := startConfinedSocketServer(t, self, base, "proj-nine", "chat-nine", "nine", paths...)
	defer srv.stop(t.Context())

	clientConf := base
	lease, err := confine.BindAction(&clientConf, confine.EgressCommand{
		ProjectID:     "proj-nine",
		SessionID:     "chat-nine",
		RootSessionID: "chat-nine",
		ToolName:      "command",
		CommandLine:   "perl nine client",
	})
	testutil.FailErr(t, "bind client with nine own sockets", err)
	defer lease.Close(t.Context())

	if len(clientConf.SocketGrants) != 0 {
		t.Fatalf("SocketGrants = %d, want 0", len(clientConf.SocketGrants))
	}
	if len(clientConf.OwnSockets) != count {
		t.Fatalf("OwnSockets = %d, want %d (%+v)", len(clientConf.OwnSockets), count, clientConf.OwnSockets)
	}

	for _, p := range paths {
		ref, _ := confine.SocketEndpointReferences(fspath.CanonicalPath(p))
		code, out := runConfinedSocketClient(t, self, &clientConf, []string{"-e", ownSocketClientPerl, ref}, nil)
		if code != 0 || strings.TrimSpace(out) != "OK:nine" {
			t.Fatalf("socket %s failed: code=%d out=%q", p, code, out)
		}
	}
}

type darwinHostCapProbeResult struct {
	PowerdDenied       bool `json:"powerd_denied"`
	PowerMgmtDenied    bool `json:"power_mgmt_denied"`
	MountDenied        bool `json:"mount_denied"`
	UnmountDenied      bool `json:"unmount_denied"`
	OutsideWriteDenied bool `json:"outside_write_denied"`
}

func TestHostCapabilityProbeProcess(t *testing.T) {
	req, ok := readParentHostCapProbeRequest(os.Stdin)
	if !ok {
		return
	}
	if req.Probe != "seatbelt-capabilities" {
		fmt.Fprintf(os.Stderr, "unknown probe %q\n", req.Probe)
		os.Exit(2)
	}
	res, err := collectDarwinHostCapProbe(req.OutsidePath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := json.NewEncoder(os.Stdout).Encode(res); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func collectDarwinHostCapProbe(outsidePath string) (darwinHostCapProbeResult, error) {
	var res darwinHostCapProbeResult
	var err error
	if res.PowerdDenied, err = confinetest.SandboxCheckGlobalNameDenied("mach-lookup", "com.apple.system.powerd"); err != nil {
		return res, err
	}
	if res.PowerMgmtDenied, err = confinetest.SandboxCheckGlobalNameDenied("mach-lookup", "com.apple.PowerManagement.control"); err != nil {
		return res, err
	}
	if res.MountDenied, err = confinetest.SandboxCheckDenied("file-mount"); err != nil {
		return res, err
	}
	if res.UnmountDenied, err = confinetest.SandboxCheckDenied("file-unmount"); err != nil {
		return res, err
	}
	if res.OutsideWriteDenied, err = confinetest.SandboxCheckPathDenied("file-write-data", outsidePath); err != nil {
		return res, err
	}
	return res, nil
}

func runDarwinHostCapProbe(t *testing.T, self string, c confine.Confinement, confined bool, outsidePath string) darwinHostCapProbeResult {
	t.Helper()
	testBin, err := os.Executable()
	testutil.FailErr(t, "locate test executable", err)
	payload := encodeHostCapProbeRequest(t, hostCapProbeRequest{
		Probe:       "seatbelt-capabilities",
		OutsidePath: outsidePath,
	})

	var cmd *exec.Cmd
	var cleanup func()
	if !confined {
		cmd = exec.CommandContext(t.Context(), testBin, hostCapProbeTestFlag)
		cleanup = func() {}
	} else {
		c.Roots = liveBoundaryRoots(c.Roots...)
		cmd, cleanup, err = confinetest.Command(t.Context(), self, testBin, []string{hostCapProbeTestFlag}, c)
		testutil.FailErr(t, "build confined host capability probe", err)
	}
	defer cleanup()
	cmd.Env = append(cmd.Environ(), hostCapProbeStdinEnv+"=1")
	cmd.Stdin = bytes.NewReader(payload)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, runErr := cmd.Output()
	if runErr != nil {
		t.Fatalf("darwin host capability probe (confined=%v) failed: %v\nstdout: %s\nstderr: %s", confined, runErr, stdout, stderr.String())
	}
	var res darwinHostCapProbeResult
	testutil.FailErr(t, "decode darwin host capability probe result", json.Unmarshal(stdout, &res))
	return res
}

func verifyPlatformHostCapabilities(t *testing.T, self string, c confine.Confinement, outsidePath string) {
	t.Helper()
	unconfined := runDarwinHostCapProbe(t, self, c, false, outsidePath)
	confined := runDarwinHostCapProbe(t, self, c, true, outsidePath)

	checks := []struct {
		name       string
		unconfined bool
		confined   bool
	}{
		{"powerd", unconfined.PowerdDenied, confined.PowerdDenied},
		{"power-management", unconfined.PowerMgmtDenied, confined.PowerMgmtDenied},
		{"file-mount", unconfined.MountDenied, confined.MountDenied},
		{"file-unmount", unconfined.UnmountDenied, confined.UnmountDenied},
		{"outside-write", unconfined.OutsideWriteDenied, confined.OutsideWriteDenied},
	}
	for _, tc := range checks {
		t.Run("seatbelt/"+tc.name, func(t *testing.T) {
			if tc.unconfined {
				t.Fatalf("%s reported sandbox-denied while unconfined", tc.name)
			}
			if !tc.confined {
				t.Fatalf("%s was not denied by the Seatbelt sandbox", tc.name)
			}
		})
	}

	t.Run("privilege-escalation/sudo-version", func(t *testing.T) {
		const sudoBin = "/usr/bin/sudo"
		if _, err := os.Stat(sudoBin); err != nil {
			t.Skipf("%s absent: %v", sudoBin, err)
		}
		unconfinedOut, err := exec.CommandContext(t.Context(), sudoBin, "-V").CombinedOutput()
		if err != nil {
			t.Fatalf("unconfined %s -V must succeed as OS control: %v (%q)", sudoBin, err, string(unconfinedOut))
		}
		if code, out := confinedRun(t, self, c, sudoBin, "-V"); code == 0 {
			t.Fatalf("confined %s -V must be refused by the Seatbelt sandbox; exit=0 out=%q", sudoBin, out)
		}
	})
}
