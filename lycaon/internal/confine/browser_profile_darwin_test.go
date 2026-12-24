//go:build darwin

package confine_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// sandboxOperations are operations outside files and network that reach the
// user, another program or the system, or that a browser engine may ask for.
var sandboxOperations = []string{
	"appleevent-send", "device-camera", "device-microphone", "distributed-notification-post",
	"dynamic-code-generation", "file-clone", "file-map-executable", "hid-control",
	"iokit-get-properties", "iokit-open", "iokit-set-properties",
	"ipc-posix-sem", "ipc-posix-shm-read-data", "ipc-posix-shm-write-data", "ipc-sysv-msg", "ipc-sysv-sem", "ipc-sysv-shm",
	"mach-bootstrap", "mach-lookup", "mach-priv-host-port", "mach-priv-task-port", "mach-register", "mach-task-name",
	"nvram-get", "nvram-set", "process-exec", "process-fork", "process-info-listpids", "process-info-pidinfo",
	"signal", "sysctl-read", "sysctl-write", "system-socket", "user-preference-read", "user-preference-write",
}

// sandboxVerdicts asks the kernel which of the operations, named by its
// arguments, the asking process may perform without naming a target.
const sandboxVerdicts = `
import ctypes, json, os, sys
check = ctypes.CDLL("/usr/lib/libSystem.B.dylib").sandbox_check
print(json.dumps({op: check(os.getpid(), op.encode(), 0) for op in sys.argv[1:]}))
`

// The managed browser runs pages from anywhere, so beside its own network
// posture its profile gives it nothing that a command does not have.
func TestBoundaryBrowserMayDoNoMoreThanACommand(t *testing.T) {
	self := requireLiveBoundary(t)
	admissiontest.Enable(t)
	root := t.TempDir()
	browser, ok := confine.BrowserConfinement(confine.Request{Roots: []string{root}})
	if !ok {
		t.Fatal("expected BrowserConfinement where confinement is available")
	}
	command := *browser
	command.Browser = false
	verdicts := func(c confine.Confinement) map[string]int {
		code, out := confinedRun(t, self, c, "/usr/bin/python3", append([]string{"-c", sandboxVerdicts}, sandboxOperations...)...)
		var got map[string]int
		if line := strings.TrimSpace(out); code != 0 || json.Unmarshal([]byte(line), &got) != nil {
			t.Fatalf("ask for the verdicts: exit %d, %s", code, out)
		}
		return got
	}
	forBrowser, forCommand := verdicts(*browser), verdicts(command)
	refused := 0
	for _, op := range sandboxOperations {
		if forBrowser[op] == 0 && forCommand[op] != 0 {
			t.Errorf("the browser may use %s, a command may not", op)
		}
		if forCommand[op] == 1 {
			refused++
		}
		t.Logf("%s: browser %d, command %d", op, forBrowser[op], forCommand[op])
	}
	if refused == 0 {
		t.Fatal("no operation is refused to a command: the kernel was not asked")
	}
}
