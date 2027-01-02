//go:build darwin || linux

package exec

import (
	"context"
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestConfinedLaunchReportsSettledProcessesEqually(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvConfigDir, t.TempDir())

	python, err := osexec.LookPath("python3")
	testutil.FailErr(t, "find python3", err)

	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	t.Run("ordinary command reports zero", func(t *testing.T) {
		c := &confine.Confinement{Roots: []string{dir}, Network: confine.NetworkDeny}
		plan := AgentLaunch(LaunchAgentCommand, "ordinary command", c).WithPathAuthority(confine.NativeLaunchPaths(dir))
		res, err := RunPipeline(ctx, []Stage{{Name: python, Args: []string{"-c", "pass"}}}, ExecOpts{Launch: plan, Dir: dir})
		testutil.FailErr(t, "run ordinary command", err)
		if res.ExitCode != 0 || res.SettledProcesses.Count != 0 || len(res.Stages) != 1 || res.Stages[0].SettledProcesses.Count != 0 {
			t.Fatalf("ordinary outcome = (exit=%d settled=%+v stages=%+v), want (0, 0)", res.ExitCode, res.SettledProcesses, res.Stages)
		}
	})

	t.Run("double-fork setsid daemon reports one and child is gone", func(t *testing.T) {
		lockPath := filepath.Join(dir, "daemon.lock")
		script := fmt.Sprintf(`
import fcntl, os, time
r, w = os.pipe()
pid = os.fork()
if pid > 0:
    os.close(w)
    os.waitpid(pid, 0)
    os.read(r, 1)
    os.close(r)
    os._exit(0)
os.close(r)
os.setsid()
pid2 = os.fork()
if pid2 > 0:
    os.close(w)
    os._exit(0)
fd = os.open(%q, os.O_CREAT | os.O_RDWR, 0o600)
fcntl.flock(fd, fcntl.LOCK_EX)
os.write(w, b"1")
os.close(w)
time.sleep(60)
`, lockPath)
		c := &confine.Confinement{Roots: []string{dir}, Network: confine.NetworkDeny}
		plan := AgentLaunch(LaunchAgentCommand, "double-fork daemon", c).WithPathAuthority(confine.NativeLaunchPaths(dir))
		res, err := RunPipeline(ctx, []Stage{{Name: python, Args: []string{"-c", script}}}, ExecOpts{Launch: plan, Dir: dir})
		testutil.FailErr(t, "run double-fork daemon", err)
		if res.ExitCode != 0 || res.SettledProcesses.Count != 1 || len(res.Stages) != 1 || res.Stages[0].SettledProcesses.Count != 1 {
			t.Fatalf("daemon outcome = (exit=%d settled=%+v stages=%+v), want (0, 1)", res.ExitCode, res.SettledProcesses, res.Stages)
		}
		// The grandchild held an exclusive flock; once the host ends it, the kernel releases the lock.
		testutil.WaitFor(t, "detached child lock is released after settlement", func() bool {
			f, err := os.OpenFile(lockPath, os.O_RDWR, 0o600) // #nosec G304 -- temp test file
			if err != nil {
				return false
			}
			defer func() { _ = f.Close() }()
			if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				return false
			}
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			return true
		})
	})

	t.Run("foreground server as background job reports zero and stays listening for later command", func(t *testing.T) {
		portPath := filepath.Join(dir, "server.port")
		serverScript := fmt.Sprintf(`
import os, socket
s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
s.bind(("127.0.0.1", 0))
s.listen(8)
port = s.getsockname()[1]
tmp = %q + ".tmp"
with open(tmp, "w") as f:
    f.write(str(port))
os.replace(tmp, %q)
while True:
    conn, _ = s.accept()
    conn.sendall(b"ok")
    conn.close()
`, portPath, portPath)
		serverConfine := &confine.Confinement{
			Roots:       []string{dir},
			Network:     confine.NetworkDeny,
			LocalListen: true,
		}
		serverPlan := AgentLaunch(LaunchAgentCommand, "foreground server", serverConfine).WithPathAuthority(confine.NativeLaunchPaths(dir))
		async, err := StartPipelineAsync(ctx, []Stage{{Name: python, Args: []string{"-c", serverScript}}}, ExecOpts{
			Launch:    serverPlan,
			Dir:       dir,
			NoTimeout: true,
		}, nil, nil)
		testutil.FailErr(t, "start background server", err)
		defer func() {
			async.Kill()
			_, _ = async.Wait()
		}()

		var port int
		testutil.WaitFor(t, "server writes listening port", func() bool {
			raw, err := os.ReadFile(portPath) // #nosec G304 -- temp test file
			if err != nil {
				return false
			}
			p, err := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err != nil || p <= 0 {
				return false
			}
			port = p
			return true
		})

		select {
		case <-async.Done():
			t.Fatal("background server exited while it should still be running")
		default:
		}

		clientScript := fmt.Sprintf(`
import socket, sys
s = socket.create_connection(("127.0.0.1", %d), timeout=5)
data = s.recv(16)
s.close()
sys.exit(0 if data == b"ok" else 1)
`, port)
		clientConfine := &confine.Confinement{
			Roots:           []string{dir},
			Network:         confine.NetworkDeny,
			LoopbackConnect: true,
		}
		clientPlan := AgentLaunch(LaunchAgentCommand, "connect to background server", clientConfine).WithPathAuthority(confine.NativeLaunchPaths(dir))
		clientRes, err := RunPipeline(ctx, []Stage{{Name: python, Args: []string{"-c", clientScript}}}, ExecOpts{Launch: clientPlan, Dir: dir})
		testutil.FailErr(t, "connect from later command", err)
		if clientRes.ExitCode != 0 || clientRes.SettledProcesses.Count != 0 {
			t.Fatalf("client outcome = (exit=%d settled=%+v), want (0, 0)", clientRes.ExitCode, clientRes.SettledProcesses)
		}

		async.Kill()
		serverRes, _ := async.Wait()
		if serverRes == nil || serverRes.SettledProcesses.Count != 0 {
			t.Fatalf("stopped foreground server settled = %+v, want 0", serverRes)
		}
	})
}
