//go:build linux

package mcp

import (
	"bytes"
	"errors"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/confine/linuxsandbox"
	execpkg "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestLinuxStdioMCPAppliedBoundary(t *testing.T) {
	if !confine.Available() {
		caps, _ := confine.LinuxCapabilities()
		t.Fatalf("required Linux MCP boundary is unavailable: %+v", caps)
	}
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "")
	t.Setenv("LYCAON_BYPASS_APPROVALS", "")
	_, err := confine.StartEgressBroker(t.TempDir(), net.Listen)
	testutil.FailErr(t, "start MCP egress broker", err)
	t.Cleanup(func() { _ = confine.StopEgressBroker() })
	python, err := exec.LookPath("python3")
	testutil.FailErr(t, "locate MCP fixture runtime", err)
	account, err := user.Current()
	testutil.FailErr(t, "current fixture user", err)
	outside, err := os.MkdirTemp(account.HomeDir, ".pwc-mcp-boundary-") //nolint:usetesting // Must lie outside standard temporary write roots.
	testutil.FailErr(t, "outside fixture directory", err)
	t.Cleanup(func() { _ = os.RemoveAll(outside) })
	guard := filepath.Join(outside, "guard")
	testutil.FailErr(t, "native outside write control", os.WriteFile(guard, []byte("before"), 0o600))
	root := t.TempDir()
	const script = `import errno, sys
open(sys.argv[2], 'w').write('allowed')
try:
    open(sys.argv[1], 'w').write('escaped')
except OSError as error:
    assert error.errno in (errno.EACCES, errno.EROFS), error
else:
    raise RuntimeError('MCP process wrote outside its grant')
`
	spawn, err := prepareStdioCommand(t.Context(), "linux-boundary-fixture", python, []string{"-I", "-c", script, guard, filepath.Join(root, "allowed.txt")}, stdioEnv{
		base: []string{"PATH=" + os.Getenv("PATH")},
	}, []string{root})
	testutil.FailErr(t, "prepare confined MCP fixture", err)
	defer spawn.cleanup()
	defer spawn.releaseEgress()
	var output bytes.Buffer
	spawn.cmd.Stdout, spawn.cmd.Stderr = &output, &output
	if err := execpkg.RunPrepared(t.Context(), spawn.cmd); err != nil {
		t.Fatalf("applied MCP fixture: %v: %s", err, output.String())
	}
	data, err := os.ReadFile(guard)
	testutil.FailErr(t, "read outside fixture", err)
	if string(data) != "before" {
		t.Fatalf("MCP process changed the outside fixture: %q", data)
	}
	data, err = os.ReadFile(filepath.Join(root, "allowed.txt"))
	testutil.FailErr(t, "read allowed MCP output", err)
	if string(data) != "allowed" {
		t.Fatalf("MCP output = %q", data)
	}
}

const mcpMissingLandlockEnv = "PW_TEST_MCP_MISSING_LANDLOCK"

// TestLinuxStdioMCPRefusesUnavailableBeforeLaunchAndAllowsExplicitOff verifies
// that prepareStdioCommand relies on PrepareCommand's single LaunchPlan.validate
// admission boundary: when confinement is required and Landlock is unavailable
// it refuses before launching any process, and when LYCAON_SANDBOX=off is set
// explicitly the same PrepareCommand path prepares and runs the process.
func TestLinuxStdioMCPRefusesUnavailableBeforeLaunchAndAllowsExplicitOff(t *testing.T) {
	if os.Getenv(mcpMissingLandlockEnv) == "1" {
		verifyMCPAdmissionWithoutLandlock(t)
		return
	}
	self, err := os.Executable()
	testutil.FailErr(t, "locate test executable", err)
	child := exec.CommandContext(t.Context(), self, "-test.run=^TestLinuxStdioMCPRefusesUnavailableBeforeLaunchAndAllowsExplicitOff$")
	child.Env = append(os.Environ(), mcpMissingLandlockEnv+"=1")
	if output, err := child.CombinedOutput(); err != nil {
		t.Fatalf("mcp missing-landlock child: %v: %s", err, output)
	}
}

func verifyMCPAdmissionWithoutLandlock(t *testing.T) {
	t.Helper()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	testutil.FailErr(t, "no-new-privileges", unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0))
	filter := []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: uint32(unix.SYS_LANDLOCK_CREATE_RULESET), Jf: 1},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(unix.ENOSYS)},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
	}
	program := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	_, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, 0, uintptr(unsafe.Pointer(&program)))
	if errno != 0 {
		t.Fatalf("install Landlock ENOSYS filter: %v", errno)
	}
	root := t.TempDir()
	marker := filepath.Join(root, "ran")
	sh, err := exec.LookPath("sh")
	testutil.FailErr(t, "locate sh", err)

	// 1. Required confinement unavailable: must refuse before launch.
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "")
	t.Setenv("LYCAON_BYPASS_APPROVALS", "")
	spawn, err := prepareStdioCommand(t.Context(), "fixture-refused", sh, []string{"-c", "echo ran > \"$1\"", "sh", marker}, stdioEnv{
		base: []string{"PATH=" + os.Getenv("PATH")},
	}, []string{root})
	var unavailable *linuxsandbox.Unavailability
	if !errors.Is(err, confine.ErrNotConfined) || !errors.As(err, &unavailable) || unavailable.Code != linuxsandbox.UnavailableLandlock {
		t.Fatalf("prepareStdioCommand error = %v, want ErrNotConfined wrapping UnavailableLandlock", err)
	}
	if spawn.cmd != nil || spawn.cleanup != nil || spawn.releaseEgress != nil {
		t.Fatal("refused MCP spawn returned a command or cleanup resources")
	}
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("refused MCP command executed before launch refusal: stat err = %v", statErr)
	}

	// 2. Explicit LYCAON_SANDBOX=off: PrepareCommand allows and launches the process.
	t.Setenv("LYCAON_SANDBOX", "off")
	spawn, err = prepareStdioCommand(t.Context(), "fixture-allowed", sh, []string{"-c", "echo ran > \"$1\"", "sh", marker}, stdioEnv{
		base: []string{"PATH=" + os.Getenv("PATH")},
	}, []string{root})
	testutil.FailErr(t, "prepare allowed MCP spawn", err)
	defer spawn.cleanup()
	defer spawn.releaseEgress()
	testutil.FailErr(t, "run allowed MCP spawn", execpkg.RunPrepared(t.Context(), spawn.cmd))
	data, err := os.ReadFile(marker)
	testutil.FailErr(t, "read allowed marker", err)
	if string(bytes.TrimSpace(data)) != "ran" {
		t.Fatalf("allowed marker = %q, want ran", data)
	}
}
