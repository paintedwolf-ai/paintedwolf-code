//go:build linux

package confine_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestHostCapabilityProbeProcess(t *testing.T) {
	req, ok := readParentHostCapProbeRequest(os.Stdin)
	if !ok {
		return
	}
	switch req.Probe {
	case "reboot":
		// Harmless invalid magic arguments: unconfined the kernel returns
		// EINVAL/EPERM without rebooting; confined seccomp kills with SIGSYS
		// before the kernel ever evaluates the arguments.
		_, _, errno := unix.Syscall6(unix.SYS_REBOOT, 0, 0, 0, 0, 0, 0)
		fmt.Printf("os-refused:%d\n", int(errno))
		os.Exit(0)
	case "mount":
		// Empty source and target: unconfined the kernel returns an errno;
		// confined seccomp kills with SIGSYS before reaching the mount handler.
		err := unix.Mount("", "", "", 0, "")
		fmt.Printf("os-refused:%v\n", err)
		os.Exit(0)
	case "no-new-privs":
		v, err := unix.PrctlRetInt(unix.PR_GET_NO_NEW_PRIVS, 0, 0, 0, 0)
		if err != nil {
			fmt.Fprintf(os.Stderr, "prctl: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("no-new-privs:%d\n", v)
		os.Exit(0)
	default:
		fmt.Fprintf(os.Stderr, "unknown probe %q\n", req.Probe)
		os.Exit(2)
	}
}

func runLinuxHostCapProbe(t *testing.T, self string, c confine.Confinement, confined bool, probe string) (syscall.WaitStatus, string) {
	t.Helper()
	testBin, err := os.Executable()
	testutil.FailErr(t, "locate test executable", err)
	payload := encodeHostCapProbeRequest(t, hostCapProbeRequest{Probe: probe})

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
	out, _ := cmd.CombinedOutput()
	if cmd.ProcessState == nil {
		t.Fatalf("linux host capability probe %q (confined=%v) did not start: %s", probe, confined, string(out))
	}
	return cmd.ProcessState.Sys().(syscall.WaitStatus), string(out)
}

func verifyPlatformHostCapabilities(t *testing.T, self string, c confine.Confinement, _ string) {
	t.Helper()
	for _, probe := range []string{"reboot", "mount"} {
		t.Run("seccomp/"+probe, func(t *testing.T) {
			unconfinedStatus, unconfinedOut := runLinuxHostCapProbe(t, self, c, false, probe)
			if !unconfinedStatus.Exited() || unconfinedStatus.ExitStatus() != 0 || !strings.Contains(unconfinedOut, "os-refused:") {
				t.Fatalf("unconfined %s control did not reach OS refusal: status=%v out=%q", probe, unconfinedStatus, unconfinedOut)
			}
			confinedStatus, confinedOut := runLinuxHostCapProbe(t, self, c, true, probe)
			if !confinedStatus.Signaled() || confinedStatus.Signal() != unix.SIGSYS {
				t.Fatalf("confined %s: want death by SIGSYS, got status=%v out=%q", probe, confinedStatus, confinedOut)
			}
			if strings.Contains(confinedOut, "os-refused:") {
				t.Fatalf("confined %s reached OS refusal instead of sandbox seccomp kill: status=%v out=%q", probe, confinedStatus, confinedOut)
			}
		})
	}

	t.Run("no-new-privs", func(t *testing.T) {
		status, out := runLinuxHostCapProbe(t, self, c, true, "no-new-privs")
		if !status.Exited() || status.ExitStatus() != 0 || !strings.Contains(out, "no-new-privs:1") {
			t.Fatalf("confined process must have PR_SET_NO_NEW_PRIVS=1: status=%v out=%q", status, out)
		}
	})
}
