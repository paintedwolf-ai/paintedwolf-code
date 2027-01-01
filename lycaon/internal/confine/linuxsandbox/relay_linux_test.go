//go:build linux

package linuxsandbox

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReadReport(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		written         []byte
		wantReady       bool
		want            syscall.Signal
		wantSettled     osprocess.Ended
		wantUnavailable bool
	}{
		{"ready then signal", []byte{reportReady, byte(syscall.SIGSYS)}, true, syscall.SIGSYS, osprocess.Ended{}, false},
		{"ready then settled count", []byte{reportReady, reportSettled, 3, 0, 0, 0, 8, 0, 'n', 'o', 'd', 'e', '\n', 'v', 'i', 'm'}, true, 0, osprocess.Ended{Count: 3, Names: []string{"node", "vim"}}, false},
		{"ready then settled then signal", []byte{reportReady, reportSettled, 1, 0, 0, 0, 0, 0, byte(syscall.SIGTERM)}, true, syscall.SIGTERM, osprocess.Ended{Count: 1}, false},
		{"ready then settled unavailable", []byte{reportReady, reportSettledUnavailable}, true, 0, osprocess.Ended{}, true},
		{"ready only", []byte{reportReady}, true, 0, osprocess.Ended{}, false},
		{"nothing written", nil, false, 0, osprocess.Ended{}, false},
		{"zero and out of range", []byte{0, 200}, false, 0, osprocess.Ended{}, false},
	} {
		ready := make(chan struct{})
		got, settled, unavailable := readReport(bytes.NewReader(tc.written), ready)
		closed := false
		select {
		case <-ready:
			closed = true
		default:
		}
		if got != tc.want || closed != tc.wantReady || !reflect.DeepEqual(settled, tc.wantSettled) || unavailable != tc.wantUnavailable {
			t.Fatalf("%s: signal %v ready %v settled %v unavailable %v, want %v ready %v settled %v unavailable %v",
				tc.name, got, closed, settled, unavailable, tc.want, tc.wantReady, tc.wantSettled, tc.wantUnavailable)
		}
	}
}

func startSleeper(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("/bin/sleep", "30")
	if err := cmd.Start(); err != nil {
		testutil.FailErr(t, "cmd.Start failed", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	return cmd
}

func TestRelayHoldsSignalsUntilReady(t *testing.T) {
	t.Parallel()
	child := startSleeper(t)
	events := make(chan os.Signal)
	ready := make(chan struct{})
	done := make(chan struct{})
	var code int
	var sig syscall.Signal
	var held []syscall.Signal
	go func() {
		code, sig, held = relay(child.Process.Pid, child.Wait, events, ready)
		close(done)
	}()
	events <- syscall.SIGTERM
	events <- nil
	select {
	case <-done:
		t.Fatal("the held signal reached the child before ready")
	default:
	}
	close(ready)
	select {
	case <-done:
	case <-t.Context().Done():
		t.Fatal("the signal was not forwarded once ready")
	}
	if sig != syscall.SIGTERM || code != 128+int(syscall.SIGTERM) || len(held) != 0 {
		t.Fatalf("code %d sig %v held %v", code, sig, held)
	}
}

func TestRelayReturnsSignalsTheChildNeverTook(t *testing.T) {
	t.Parallel()
	child := startSleeper(t)
	events := make(chan os.Signal)
	go func() {
		events <- syscall.SIGTERM
		events <- nil
		_ = child.Process.Kill()
	}()
	_, sig, held := relay(child.Process.Pid, child.Wait, events, make(chan struct{}))
	if sig != syscall.SIGKILL || len(held) != 1 || held[0] != syscall.SIGTERM {
		t.Fatalf("sig %v held %v", sig, held)
	}
}

func TestLiveNamespaceProcesses(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeStat := func(pid, line string) {
		t.Helper()
		dir := root + "/" + pid
		testutil.FailErr(t, "mkdir proc entry", os.MkdirAll(dir, 0o700))
		testutil.FailErr(t, "write proc stat", os.WriteFile(dir+"/stat", []byte(line), 0o600))
	}
	writeStat("1", "1 (init) S 0 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 1 0 0\n")
	writeStat("2", "2 (pw-confine-perf) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 2 0 0\n")
	writeStat("4", "4 (exited) Z 1 4 4 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 4 0 0\n")
	writeStat("5", "5 (worker (bg)) S 1 5 5 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 5 0 0\n")
	writeStat("6", "6 (dead) X 1 6 6 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 6 0 0\n")
	// Benign disappearing process: PID directory exists, stat file vanished (ENOENT).
	testutil.FailErr(t, "mkdir vanishing proc entry", os.MkdirAll(root+"/7", 0o700))

	got, err := liveNamespaceProcesses(root, 2)
	testutil.FailErr(t, "count live namespace processes", err)
	if got.Count != 1 {
		t.Fatalf("liveNamespaceProcesses = %v, want 1", got)
	}
	got, err = liveNamespaceProcesses(root, 0)
	testutil.FailErr(t, "count live namespace processes without performer exclusion", err)
	if got.Count != 2 {
		t.Fatalf("liveNamespaceProcesses without performer exclusion = %v, want 2", got)
	}

	// Unreadable/missing proc root must report an error rather than an observed zero.
	if n, err := liveNamespaceProcesses(root+"/missing-proc", 2); err == nil || n.Count != 0 {
		t.Fatalf("missing proc root = (%v, %v), want (none, non-nil error)", n, err)
	}

	// Non-ENOENT stat error (directory at stat -> EISDIR) must report an error.
	badRoot := t.TempDir()
	testutil.FailErr(t, "mkdir bad stat dir", os.MkdirAll(badRoot+"/9/stat", 0o700))
	if n, err := liveNamespaceProcesses(badRoot, 2); err == nil || n.Count != 0 {
		t.Fatalf("unreadable stat entry = (%v, %v), want (none, non-nil error)", n, err)
	}
}

func runRelaunchErrorMarkerHelper() int {
	r, w, err := os.Pipe()
	if err != nil {
		return 11
	}
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }()

	dupFD, err := unix.FcntlInt(w.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return 12
	}
	marker := os.NewFile(uintptr(dupFD), "lineage-marker-child")

	var openBeforeClose bool
	relaunchErr := func() error {
		defer func() { _ = marker.Close() }()
		_, _, _, err := Relaunch("/nonexistent/lycaon-helper", nil, []byte("{}"), Network{Mode: NetworkDeny}, Channels{Marker: marker})
		runtime.GC()
		runtime.GC()
		_, fdErr := unix.FcntlInt(uintptr(dupFD), unix.F_GETFD, 0)
		openBeforeClose = fdErr == nil
		return err
	}()
	if relaunchErr == nil {
		return 13
	}
	if !openBeforeClose {
		return 14
	}
	if _, err := unix.FcntlInt(uintptr(dupFD), unix.F_GETFD, 0); !errors.Is(err, syscall.EBADF) {
		return 15
	}
	if _, err := unix.FcntlInt(w.Fd(), unix.F_GETFD, 0); err != nil {
		return 16
	}
	return 0
}

func TestRelaunchErrorPreservesAndCallerClosesTemporaryMarker(t *testing.T) {
	if os.Getenv("PW_TEST_RELAUNCH_MARKER_HELPER") != "1" {
		cmd := exec.Command(os.Args[0], "-test.v", "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), "PW_TEST_RELAUNCH_MARKER_HELPER=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("relaunch error helper failed: %v\n%s", err, out)
		}
		// A run that matches no test also exits with 0.
		if !strings.Contains(string(out), "=== RUN   "+t.Name()) {
			t.Fatalf("relaunch error helper did not run:\n%s", out)
		}
		return
	}

	os.Exit(runRelaunchErrorMarkerHelper())
}

func TestRelaunchRejectsMalformedPlan(t *testing.T) {
	t.Parallel()
	_, _, _, err := Relaunch("/nonexistent/lycaon-helper", nil, []byte("{not-json"), Network{Mode: NetworkDeny}, Channels{})
	if err == nil {
		t.Fatal("Relaunch accepted malformed plan JSON")
	}
}
