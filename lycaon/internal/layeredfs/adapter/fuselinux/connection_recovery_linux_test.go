//go:build linux

package fuselinux_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/fuselinux"
	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

const wedgedEngineHelperEnv = "LYCAON_FUSELINUX_WEDGED_ENGINE"

// TestProvenDeadServerWedgedOnItsOwnMountAbortsOnlyItsConnection reproduces F9 with a real engine
// [process-crash evidence, not physical power-loss proof]: a thread of the server waits on the
// server's own mount through a request the kernel will not interrupt, so SIGKILL leaves a zombie
// that holds the connection open. Only the recorded connection is aborted, and only once dead.
func TestProvenDeadServerWedgedOnItsOwnMountAbortsOnlyItsConnection(t *testing.T) {
	if os.Getenv(wedgedEngineHelperEnv) != "" {
		runWedgedEngine(t)
		return
	}
	tmp := t.TempDir()
	runtimeRoot := filepath.Join(tmp, "runtime")
	trunk := filepath.Join(tmp, "trunk")
	testutil.FailErr(t, "mkdir trunk", os.MkdirAll(trunk, 0o755))
	testutil.FailErr(t, "seed trunk", os.WriteFile(filepath.Join(trunk, "f"), []byte("x"), 0o644))
	exe, err := os.Executable()
	testutil.FailErr(t, "executable", err)
	engine := exec.Command(exe, "-test.run=^TestProvenDeadServerWedgedOnItsOwnMountAbortsOnlyItsConnection$")
	engine.Env = append(os.Environ(), wedgedEngineHelperEnv+"="+tmp)
	engine.Stderr = os.Stderr
	stdout, err := engine.StdoutPipe()
	testutil.FailErr(t, "stdout", err)
	stdin, err := engine.StdinPipe()
	testutil.FailErr(t, "stdin", err)
	defer func() { _ = stdin.Close() }()
	testutil.FailErr(t, "start engine", engine.Start())
	var mountPath string
	_, scanErr := fmt.Fscanf(stdout, "%s\n", &mountPath)
	waited := make(chan struct{})
	go func() {
		_ = engine.Wait()
		close(waited)
	}()
	var abort *os.File
	t.Cleanup(func() {
		_ = engine.Process.Kill()
		if abort != nil {
			// The connection number may already identify a different mount.
			_, _ = abort.WriteString("1")
			_ = abort.Close()
		}
		if mountPath != "" {
			_ = exec.Command("fusermount3", "-u", "-z", "--", mountPath).Run()
		}
		select {
		case <-waited:
		case <-time.After(time.Minute):
			t.Error("wedged engine did not exit during cleanup")
		}
	})
	testutil.FailErr(t, "read engine mount", scanErr)

	recorded, err := adapter.LoadRecordedConnections(filepath.Join(runtimeRoot, "view-wedged"))
	if err != nil || len(recorded) != 1 || recorded[0].DevMajorMinor == "" {
		t.Fatalf("recorded connections: %+v err=%v", recorded, err)
	}
	// Pin the control file before the helper can wedge. A failure before this
	// point can still stop the helper without aborting any connection.
	_, connection, _ := strings.Cut(recorded[0].DevMajorMinor, ":")
	abort, err = os.OpenFile(filepath.Join("/sys/fs/fuse/connections", connection, "abort"), os.O_WRONLY, 0)
	testutil.FailErr(t, "pin connection abort file", err)
	_, err = stdin.Write([]byte{1})
	testutil.FailErr(t, "start wedged requests", err)
	waitFor(t, "two parked requests", func() bool { return waitingRequests(recorded[0].DevMajorMinor) >= 2 })

	adp := fuselinux.New(fuselinux.Config{})
	testutil.FailErr(t, "kill engine", engine.Process.Kill())
	procDir := filepath.Join("/proc", strconv.Itoa(engine.Process.Pid))
	waitFor(t, "the killed engine to be dying", func() bool { return fuselinux.ThreadGroupDyingForTest(procDir) })
	if mounted, err := adapter.MountBoundaryPresent(mountPath); err != nil || !mounted {
		t.Fatalf("a wedged mount must read as present without hanging: mounted=%t err=%v", mounted, err)
	}
	settled, err := adp.SettleRecordedConnection(t.Context(), recorded[0])
	if err != nil || settled.Disposition != adapter.ConnectionDetached || !settled.ConnectionAborted {
		t.Fatalf("settle wedged engine: %+v err=%v", settled, err)
	}
	_ = abort.Close()
	abort = nil
	select {
	case <-waited:
	case <-time.After(time.Minute):
		t.Fatal("aborting the connection did not release the wedged engine")
	}
	var st unix.Statfs_t
	if err := unix.Statfs(mountPath, &st); errors.Is(err, unix.ENOTCONN) {
		t.Fatal("dead mount still attached")
	}
	again, err := adp.SettleRecordedConnection(t.Context(), recorded[0])
	if err != nil || again.Disposition != adapter.ConnectionAbsent {
		t.Fatalf("retry must be idempotent: %+v err=%v", again, err)
	}
}

// runWedgedEngine parks a write in the single request worker, then an fsync, which FUSE waits on
// uninterruptibly, behind it.
func runWedgedEngine(t *testing.T) {
	tmp := os.Getenv(wedgedEngineHelperEnv)
	hold, parked := make(chan struct{}), make(chan struct{})
	var parkOnce sync.Once
	adp := fuselinux.New(fuselinux.Config{
		MaxConcurrentRequests: 1,
		OnMutationHook: func(uint32, string) {
			parkOnce.Do(func() { close(parked) })
			<-hold
		},
	})
	view, err := adp.Prepare(context.Background(), adapter.PrepareRequest{
		ViewID: "view-wedged", BackingDir: filepath.Join(tmp, "backing"), RuntimeDir: filepath.Join(tmp, "runtime"),
		Grants: []adapter.RootGrant{{RootID: "primary", Label: "primary", SourcePath: filepath.Join(tmp, "trunk"), IsPrimary: true}},
	})
	testutil.FailErr(t, "prepare", err)
	file, err := os.Open(filepath.Join(view.PrimaryWorkPath, "f"))
	testutil.FailErr(t, "open", err)
	fmt.Println(view.PrimaryWorkPath)
	var start [1]byte
	if _, err := io.ReadFull(os.Stdin, start[:]); err != nil {
		os.Exit(0)
	}
	go func() { _ = os.WriteFile(filepath.Join(view.PrimaryWorkPath, "other"), []byte("x"), 0o644) }()
	// The write must hold the only worker first, or the fsync is simply answered.
	<-parked
	go func() { _ = file.Sync() }()
	// A test that dies first must not strand a wedged process: unblocking lets this one exit.
	_, _ = io.Copy(io.Discard, os.Stdin)
	close(hold)
	os.Exit(0)
}

func waitingRequests(dev string) int {
	_, minor, _ := strings.Cut(dev, ":")
	raw, err := os.ReadFile(filepath.Join("/sys/fs/fuse/connections", minor, "waiting"))
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	return n
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for range 6000 {
		if done() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestThreadGroupDyingRequiresEveryThreadUnderSIGKILL(t *testing.T) {
	stat := func(state string) string { return "1 (x) " + state + " 0\n" }
	status := func(pending string) string { return "Name:\tx\nSigPnd:\t" + pending + "\n" }
	cases := []struct {
		name   string
		leader string
		tasks  map[string][2]string
		want   bool
	}{
		{"running, nothing pending", "R", map[string][2]string{"1": {stat("R"), status("0")}}, false},
		{"zombie leader, stuck thread under SIGKILL", "Z", map[string][2]string{"1": {stat("Z"), status("0")}, "2": {stat("D"), status("0000000000000100")}}, true},
		{"stuck leader under SIGKILL", "D", map[string][2]string{"1": {stat("D"), status("0000000000000100")}, "2": {stat("D"), status("0000000000000100")}}, true},
		{"leader exited, another thread still running", "Z", map[string][2]string{"1": {stat("Z"), status("0")}, "2": {stat("S"), status("0")}}, false},
		{"unreadable pending mask", "Z", map[string][2]string{"1": {stat("Z"), status("0")}, "2": {stat("D"), ""}}, false},
		{"no threads readable", "Z", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			testutil.FailErr(t, "stat", os.WriteFile(filepath.Join(dir, "stat"), []byte(stat(tc.leader)), 0o600))
			for tid, files := range tc.tasks {
				taskDir := filepath.Join(dir, "task", tid)
				testutil.FailErr(t, "task dir", os.MkdirAll(taskDir, 0o700))
				testutil.FailErr(t, "task stat", os.WriteFile(filepath.Join(taskDir, "stat"), []byte(files[0]), 0o600))
				testutil.FailErr(t, "task status", os.WriteFile(filepath.Join(taskDir, "status"), []byte(files[1]), 0o600))
			}
			if got := fuselinux.ThreadGroupDyingForTest(dir); got != tc.want {
				t.Fatalf("dying = %t want %t", got, tc.want)
			}
		})
	}
}

// TestMountHelperThatAttachedAndThenFailedLeavesNoMount: a helper can fail or be killed after the kernel
// attached the mount, and no server ever takes the connection, so what it left would be a dead mount.
func TestMountHelperThatAttachedAndThenFailedLeavesNoMount(t *testing.T) {
	tmp := t.TempDir()
	trunk, helper := filepath.Join(tmp, "trunk"), filepath.Join(tmp, "attach-then-fail")
	testutil.FailErr(t, "create trunk", os.MkdirAll(trunk, 0o755))
	python, err := exec.LookPath("python3")
	testutil.FailErr(t, "find python3", err)
	fusermount, err := exec.LookPath("fusermount3")
	testutil.FailErr(t, "find fusermount3", err)
	attached := filepath.Join(tmp, "attached")
	script := "#!" + python + `
import os, socket, subprocess, sys
keep, send = socket.socketpair(socket.AF_UNIX, socket.SOCK_SEQPACKET)
os.set_inheritable(send.fileno(), True)
subprocess.run(["` + fusermount + `", *sys.argv[1:]], env=dict(os.environ, _FUSE_COMMFD=str(send.fileno())), close_fds=False)
if any(line.split()[4] == sys.argv[-1] for line in open("/proc/self/mountinfo")):
    open("` + attached + `", "w").close()
sys.exit(1)
`
	testutil.FailErr(t, "write helper", os.WriteFile(helper, []byte(script), 0o755))
	runtimeDir := filepath.Join(tmp, "runtime")
	mountPath := filepath.Join(runtimeDir, "view-attached", "mounts", "primary")
	t.Cleanup(func() { _ = exec.Command(fusermount, "-u", "-z", "--", mountPath).Run() })

	_, err = fuselinux.New(fuselinux.Config{FusermountBin: helper}).Prepare(t.Context(), adapter.PrepareRequest{
		ViewID: "view-attached", BackingDir: filepath.Join(tmp, "backing"), RuntimeDir: runtimeDir,
		Grants: []adapter.RootGrant{{RootID: "primary", Label: "primary", SourcePath: trunk, IsPrimary: true}},
	})
	if err == nil {
		t.Fatal("expected Prepare to report the failed helper")
	}
	_, err = os.Stat(attached)
	testutil.FailErr(t, "helper attached the mount", err)
	table, err := os.ReadFile("/proc/self/mountinfo")
	testutil.FailErr(t, "read mount table", err)
	for line := range strings.Lines(string(table)) {
		if strings.Fields(line)[4] == mountPath {
			t.Fatalf("mount remains after failed prepare: %s", line)
		}
	}
}

func TestRollbackKeepsConnectionRecordWhenExternalMountFailsToDetach(t *testing.T) {
	tmp := t.TempDir()
	trunk1, trunk2 := filepath.Join(tmp, "trunk1"), filepath.Join(tmp, "trunk2")
	ext1, ext2 := filepath.Join(tmp, "ext-first"), filepath.Join(tmp, "ext-second")
	for _, d := range []string{trunk1, trunk2, ext1, ext2} {
		testutil.FailErr(t, "mkdir "+d, os.MkdirAll(d, 0o755))
	}
	fusermount, err := exec.LookPath("fusermount3")
	testutil.FailErr(t, "find fusermount3", err)
	t.Cleanup(func() {
		_ = exec.Command(fusermount, "-u", "-z", "--", ext1).Run()
		_ = exec.Command(fusermount, "-u", "-z", "--", ext2).Run()
	})
	helper := filepath.Join(tmp, "fusermount-refuse-detach")
	script := "#!/bin/sh\n" +
		"for arg in \"$@\"; do\n" +
		"  case \"$arg\" in\n" +
		"    -u) exit 1 ;;\n" +
		"  esac\n" +
		"done\n" +
		"for arg in \"$@\"; do\n" +
		"  if [ \"$arg\" = \"" + ext2 + "\" ]; then\n" +
		"    exit 1\n" +
		"  fi\n" +
		"done\n" +
		"exec \"" + fusermount + "\" \"$@\"\n"
	testutil.FailErr(t, "write helper", os.WriteFile(helper, []byte(script), 0o755))

	runtimeDir := filepath.Join(tmp, "runtime")
	const viewID = "view-ext-rollback"
	_, err = fuselinux.New(fuselinux.Config{FusermountBin: helper}).Prepare(t.Context(), adapter.PrepareRequest{
		ViewID: viewID, BackingDir: filepath.Join(tmp, "backing"), RuntimeDir: runtimeDir,
		Grants: []adapter.RootGrant{
			{RootID: "first", Label: "first", SourcePath: trunk1, IsPrimary: true},
			{RootID: "second", Label: "second", SourcePath: trunk2},
		},
		TargetRootDirs: map[string]string{"first": ext1, "second": ext2},
	})
	if err == nil {
		t.Fatal("expected Prepare to fail when second external root fails to mount")
	}
	var adpErr *adapter.AdapterError
	if !errors.As(err, &adpErr) || adpErr.ReasonCode != adapter.ReasonFUSEMountDenied {
		t.Fatalf("Prepare err = %v, want *adapter.AdapterError with ReasonFUSEMountDenied", err)
	}

	runtimeViewDir := filepath.Join(runtimeDir, viewID)
	recorded, loadErr := adapter.LoadRecordedConnections(runtimeViewDir)
	testutil.FailErr(t, "load retained connection records", loadErr)
	var firstRec *adapter.RecordedConnection
	for i := range recorded {
		if recorded[i].RootID == "first" {
			firstRec = &recorded[i]
			break
		}
	}
	if firstRec == nil {
		t.Fatalf("expected connection record for still-mounted external root 'first' to remain after failed detach, got %+v", recorded)
	}

	settled, settleErr := fuselinux.New(fuselinux.Config{}).SettleRecordedConnection(t.Context(), *firstRec)
	testutil.FailErr(t, "settle orphaned external mount", settleErr)
	if settled.Disposition != adapter.ConnectionDetached {
		t.Fatalf("expected recovery to detach orphaned external mount %+v, got %+v", *firstRec, settled)
	}
	table, err := os.ReadFile("/proc/self/mountinfo")
	testutil.FailErr(t, "read mountinfo", err)
	for line := range strings.Lines(string(table)) {
		if fields := strings.Fields(line); len(fields) > 4 && fields[4] == ext1 {
			t.Fatalf("external mount still active after recovery: %s", line)
		}
	}
}

func TestRollbackKeepsRuntimeDirWhenLastRootAttachesAndFailsToDetach(t *testing.T) {
	for _, parent := range []string{"real", "link"} {
		t.Run(parent, func(t *testing.T) { assertRollbackKeepsAttachedLastRoot(t, parent) })
	}
}

// parent is how the request names the folder of both roots: directly, or through a symbolic link
// the kernel's mount table does not show.
func assertRollbackKeepsAttachedLastRoot(t *testing.T, parent string) {
	t.Helper()
	tmp := t.TempDir()
	trunk1, trunk2 := filepath.Join(tmp, "trunk1"), filepath.Join(tmp, "trunk2")
	ext1, ext2 := filepath.Join(tmp, "real", "ext-first"), filepath.Join(tmp, "real", "ext-second")
	for _, d := range []string{trunk1, trunk2, ext1, ext2} {
		testutil.FailErr(t, "mkdir "+d, os.MkdirAll(d, 0o755))
	}
	testutil.FailErr(t, "link the mount folder", os.Symlink(filepath.Join(tmp, "real"), filepath.Join(tmp, "link")))
	python, err := exec.LookPath("python3")
	testutil.FailErr(t, "find python3", err)
	fusermount, err := exec.LookPath("fusermount3")
	testutil.FailErr(t, "find fusermount3", err)
	t.Cleanup(func() {
		_ = exec.Command(fusermount, "-u", "-z", "--", ext1).Run()
		_ = exec.Command(fusermount, "-u", "-z", "--", ext2).Run()
	})
	attached := filepath.Join(tmp, "ext2-attached")
	helper := filepath.Join(tmp, "fusermount-last-attaches-refuse-detach")
	script := "#!" + python + `
import os, socket, subprocess, sys
args = sys.argv[1:]
target = args[-1] if args else ""
if "-u" in args:
    if target == "` + ext2 + `":
        sys.exit(1)
    sys.exit(subprocess.run(["` + fusermount + `", *args]).returncode)
if target == "` + ext2 + `":
    keep, send = socket.socketpair(socket.AF_UNIX, socket.SOCK_SEQPACKET)
    os.set_inheritable(send.fileno(), True)
    subprocess.run(["` + fusermount + `", *args], env=dict(os.environ, _FUSE_COMMFD=str(send.fileno())), close_fds=False)
    if any(line.split()[4] == target for line in open("/proc/self/mountinfo")):
        open("` + attached + `", "w").close()
    sys.exit(1)
os.execv("` + fusermount + `", ["` + fusermount + `", *args])
`
	testutil.FailErr(t, "write helper", os.WriteFile(helper, []byte(script), 0o755))

	runtimeDir := filepath.Join(tmp, "runtime")
	const viewID = "view-last-root-stuck"
	_, err = fuselinux.New(fuselinux.Config{FusermountBin: helper}).Prepare(t.Context(), adapter.PrepareRequest{
		ViewID: viewID, BackingDir: filepath.Join(tmp, "backing"), RuntimeDir: runtimeDir,
		Grants: []adapter.RootGrant{
			{RootID: "first", Label: "first", SourcePath: trunk1, IsPrimary: true},
			{RootID: "second", Label: "second", SourcePath: trunk2},
		},
		TargetRootDirs: map[string]string{
			"first": filepath.Join(tmp, parent, "ext-first"), "second": filepath.Join(tmp, parent, "ext-second"),
		},
	})
	var adpErr *adapter.AdapterError
	if !errors.As(err, &adpErr) || adpErr.ReasonCode != adapter.ReasonFUSEMountDenied {
		t.Fatalf("Prepare err = %v, want *adapter.AdapterError with ReasonFUSEMountDenied", err)
	}
	if _, statErr := os.Stat(attached); statErr != nil {
		t.Fatalf("expected last root to have attached before failing: %v", statErr)
	}
	runtimeViewDir := filepath.Join(runtimeDir, viewID)
	if _, statErr := os.Stat(runtimeViewDir); statErr != nil {
		t.Fatalf("expected runtimeViewDir preserved while last root %s remains attached: %v", ext2, statErr)
	}
	table, err := os.ReadFile("/proc/self/mountinfo")
	testutil.FailErr(t, "read mountinfo", err)
	var firstActive, secondActive bool
	for line := range strings.Lines(string(table)) {
		if fields := strings.Fields(line); len(fields) > 4 {
			switch fields[4] {
			case ext1:
				firstActive = true
			case ext2:
				secondActive = true
			}
		}
	}
	if firstActive {
		t.Fatalf("expected earlier root %s to have detached during rollback", ext1)
	}
	if !secondActive {
		t.Fatalf("expected last root %s to still be attached after helper refused detach", ext2)
	}
}
