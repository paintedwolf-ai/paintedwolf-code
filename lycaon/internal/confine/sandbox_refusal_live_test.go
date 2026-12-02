package confine_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/fspath"
	confinefixture "github.com/lycaon/lycaon/internal/testsetup/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

// refusalsOf collects kernel reports for one confined action.
func refusalsOf(t *testing.T, self string, roots []string, name string, args ...string) (confine.SandboxRefusals, string) {
	t.Helper()
	c := &confine.Confinement{Roots: liveBoundaryRoots(roots...), Network: confine.NetworkDeny}
	lease, err := confine.BindAction(c, confine.EgressCommand{SessionID: "refusal-live", ToolName: "command", CommandLine: name})
	testutil.FailErr(t, "bind action", err)
	cmd, cleanup, err := confinetest.Command(context.Background(), self, name, args, *c)
	testutil.FailErr(t, "build confined command", err)
	out, _ := cmd.CombinedOutput()
	cleanup()
	refusals := lease.SettledRefusals(t.Context())
	lease.Close(t.Context())
	return refusals, string(out)
}

func findRefusal(refusals confine.SandboxRefusals, operation, target string) (confine.SandboxRefusal, bool) {
	for _, r := range refusals.Refusals {
		if r.Operation == operation && r.Target == target {
			return r, true
		}
	}
	return confine.SandboxRefusal{}, false
}

func TestKernelRefusalOfAWriteReachesItsAction(t *testing.T) {
	self := requireLiveBoundary(t)
	confinefixture.RequireRefusalReports(t)
	outside, err := filepath.EvalSymlinks(outsideTemporaryWriteRoots(t))
	testutil.FailErr(t, "resolve outside dir", err)
	target := filepath.Join(outside, "escape")

	refusals, out := refusalsOf(t, self, []string{t.TempDir()}, "/usr/bin/touch", target)
	if refusals.Witness != liveRefusalWitness {
		t.Fatalf("witness = %s, want %s", refusals.Witness, liveRefusalWitness)
	}
	if liveRefusalWitness != confine.WitnessKernel {
		t.Skip("Landlock has no stream of its own refusals; the floor's refusal below is what reaches the action")
	}
	refused, ok := findRefusal(refusals, "file-write-create", target)
	if !ok {
		t.Fatalf("the kernel's refusal of %s did not reach the action: %+v\noutput: %s", target, refusals.Refusals, out)
	}
	if refused.Recovery != confine.RecoverWriteRoot || refused.Grant != outside || refused.Process != "touch" {
		t.Fatalf("refusal = %+v, want write_root %s from touch", refused, outside)
	}
}

// A write a floor refuses reaches the action on every platform.
func TestFloorRefusalOfAWriteReachesItsAction(t *testing.T) {
	self := requireLiveBoundary(t)
	confinefixture.RequireRefusalReports(t)
	project, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve project", err)
	target := filepath.Join(project, "AGENTS.md")

	refusals, out := refusalsOf(t, self, []string{project}, "/usr/bin/touch", target)
	if _, ok := findRefusal(refusals, "file-write-create", target); !ok {
		t.Fatalf("the floor's refusal of %s did not reach the action: %+v\noutput: %s", target, refusals.Refusals, out)
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatalf("the refused write landed: %v", err)
	}
}

func TestKernelRefusalOfAUnixListenerNeedsHostExecution(t *testing.T) {
	self := requireLiveBoundary(t)
	confinefixture.RequireRefusalReports(t)
	nc, err := exec.LookPath("nc")
	if err != nil {
		t.Skip("nc is required to open a unix-socket listener")
	}
	project, err := filepath.EvalSymlinks(shortTempDir(t))
	testutil.FailErr(t, "resolve project", err)
	socket := filepath.Join(project, "l.sock")

	refusals, out := refusalsOf(t, self, []string{project}, nc, "-lU", socket)
	refused, ok := findRefusal(refusals, "network-bind", socket)
	if !ok {
		t.Fatalf("the refused listener did not reach the action: %+v\noutput: %s", refusals.Refusals, out)
	}
	if refused.Recovery != confine.RecoverHostExecution {
		t.Fatalf("refusal = %+v, want host_execution", refused)
	}
}

func TestDiskSpaceQueriesAreNotRefused(t *testing.T) {
	self := requireLiveBoundary(t)
	confinefixture.RequireRefusalReports(t)
	project, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve project", err)
	refusals, out := refusalsOf(t, self, []string{project}, "/bin/df", "-k", "/")
	if refusals.Witness != liveRefusalWitness || len(refusals.Refusals) > 0 {
		t.Fatalf("df witness = %s, refusals = %+v\noutput: %s", refusals.Witness, refusals.Refusals, out)
	}
}

func TestOrdinaryToolchainsStartWithoutRefusals(t *testing.T) {
	self := requireLiveBoundary(t)
	confinefixture.RequireRefusalReports(t)
	project, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve project", err)
	config := outsideTemporaryWriteRoots(t)
	t.Setenv("HOME", config)
	t.Setenv("XDG_CONFIG_HOME", config)
	userCfg, err := os.UserConfigDir()
	testutil.FailErr(t, "resolve user config dir", err)
	testutil.FailErr(t, "initialize toolchain state", os.MkdirAll(filepath.Join(userCfg, "go", "telemetry"), 0700))
	probes := [][]string{
		{"/bin/sh", "-c", "true"},
		{"/usr/bin/env", "true"},
		{"git", "--version"},
		{"python3", "-c", "pass"},
		{"node", "-e", "0"},
		{"go", "version"},
	}
	for _, probe := range probes {
		name, err := exec.LookPath(probe[0])
		if err != nil {
			continue
		}
		// Warm system shims (such as macOS xcrun wrappers) outside the sandbox first.
		_, _ = exec.Command(name, probe[1:]...).CombinedOutput()
		refusals, out := refusalsOf(t, self, []string{project}, name, probe[1:]...)
		if len(refusals.Refusals) > 0 {
			var lines []string
			for _, r := range refusals.Refusals {
				lines = append(lines, r.Display())
			}
			t.Errorf("%s started with refusals:\n%s\noutput: %s", strings.Join(probe, " "), strings.Join(lines, "\n"), out)
		}
	}
}

func TestTemporaryWriteRefusalNamesItsContainingDirectory(t *testing.T) {
	self := requireLiveBoundary(t)
	confinefixture.RequireRefusalReports(t)
	project, custom := t.TempDir(), outsideTemporaryWriteRoots(t)
	t.Setenv("TMPDIR", custom)
	for _, location := range []string{"/tmp", "/var/tmp", custom} {
		t.Run(filepath.Base(location), func(t *testing.T) {
			file, err := os.CreateTemp(location, "pw-temp-location-")
			testutil.FailErr(t, "seed temp sentinel", err)
			testutil.FailErr(t, "close temp sentinel", file.Close())
			t.Cleanup(func() { _ = os.Remove(file.Name()) })
			target := fspath.CanonicalPath(file.Name())
			refusals, out := refusalsOf(t, self, []string{project}, "/bin/sh", "-c", `printf x > "$1"`, "sh", target)
			for _, refused := range refusals.Refusals {
				if refused.Target == target && refused.Layer == confine.FloorOutsideWriteRoots && refused.Recovery == confine.RecoverWriteRoot && refused.Grant == fspath.CanonicalPath(location) {
					info, err := os.Stat(target)
					testutil.FailErr(t, "inspect sentinel", err)
					if info.Size() != 0 {
						t.Fatal("refused write changed the file")
					}
					return
				}
			}
			t.Fatalf("shared temp write: refusals=%+v, output=%q", refusals, out)
		})
	}
}

func refusalsOfStdin(t *testing.T, self string, roots []string, stdin, name string, args ...string) (confine.SandboxRefusals, string, error) {
	t.Helper()
	c := &confine.Confinement{Roots: liveBoundaryRoots(roots...), Network: confine.NetworkDeny}
	lease, err := confine.BindAction(c, confine.EgressCommand{SessionID: "refusal-live", ToolName: "command", CommandLine: name})
	testutil.FailErr(t, "bind action", err)
	cmd, cleanup, err := confinetest.Command(context.Background(), self, name, args, *c)
	testutil.FailErr(t, "build confined command", err)
	cmd.Stdin = strings.NewReader(stdin)
	out, runErr := cmd.CombinedOutput()
	cleanup()
	refusals := lease.SettledRefusals(t.Context())
	lease.Close(t.Context())
	return refusals, string(out), runErr
}

func pythonCreationBinary(t *testing.T) string {
	t.Helper()
	if _, err := os.Stat("/usr/bin/python3"); err == nil {
		return "/usr/bin/python3"
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is required for syscall creation probe")
	}
	return python
}

func TestDirectoryCreationRefusalIsIdentifiedAcrossLocations(t *testing.T) {
	self := requireLiveBoundary(t)
	confinefixture.RequireRefusalReports(t)
	python := pythonCreationBinary(t)
	_, _ = exec.Command(python, "-c", "pass").CombinedOutput()

	project := fspath.CanonicalPath(t.TempDir())
	outside := fspath.CanonicalPath(outsideTemporaryWriteRoots(t))
	machineTemp, err := os.MkdirTemp("/tmp", "pw-dir-refusal-") //nolint:usetesting // Exercise real machine temp.
	testutil.FailErr(t, "create machine temp fixture", err)
	t.Cleanup(func() { _ = os.RemoveAll(machineTemp) })
	machineTemp = fspath.CanonicalPath(machineTemp)

	floorDir := filepath.Join(project, ".agents", "skills")
	testutil.FailErr(t, "create write-floor parent", os.MkdirAll(floorDir, 0o700))

	const (
		mkdirScript = "import os, sys\nos.mkdir(sys.argv[1])\n"
		fileScript  = "import os, sys\nfd = os.open(sys.argv[1], os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600)\nos.close(fd)\n"
	)

	t.Run("inside writable root succeeds", func(t *testing.T) {
		target := filepath.Join(project, "allowed-folder")
		refusals, out, runErr := refusalsOfStdin(t, self, []string{project}, mkdirScript, python, "-", target)
		if runErr != nil {
			t.Fatalf("mkdir inside writable root failed: %v\noutput: %s", runErr, out)
		}
		if len(refusals.Refusals) != 0 {
			t.Fatalf("mkdir inside writable root emitted refusals: %+v\noutput: %s", refusals.Refusals, out)
		}
		info, err := os.Stat(target)
		testutil.FailErr(t, "stat created folder", err)
		if !info.IsDir() {
			t.Fatalf("expected directory at %s", target)
		}
	})

	places := []struct {
		name string
		dir  string
	}{
		{name: "machine temp", dir: machineTemp},
		{name: "outside folder", dir: outside},
		{name: "write floor inside writable root", dir: floorDir},
	}
	for _, place := range places {
		for _, tc := range []struct {
			name      string
			script    string
			directory bool
		}{
			{name: "folder", script: mkdirScript, directory: true},
			{name: "file", script: fileScript, directory: false},
		} {
			t.Run(place.name+"/"+tc.name, func(t *testing.T) {
				target := filepath.Join(place.dir, "probe-"+tc.name)
				refusals, out, runErr := refusalsOfStdin(t, self, []string{project}, tc.script, python, "-", target)
				if runErr == nil {
					t.Fatalf("refused %s creation succeeded unexpectedly\noutput: %s", tc.name, out)
				}
				if _, err := os.Lstat(target); !os.IsNotExist(err) {
					t.Fatalf("refused %s creation left an entry: %v", tc.name, err)
				}
				matched := 0
				for _, r := range refusals.Refusals {
					if r.Operation == "file-write-create" && r.Target == target {
						matched++
						if r.CreatesDirectory != tc.directory {
							t.Fatalf("refusal %+v has CreatesDirectory=%v, want %v", r, r.CreatesDirectory, tc.directory)
						}
					}
				}
				if matched != 1 {
					t.Fatalf("matched %d file-write-create refusals for %s, want 1: %+v\noutput: %s", matched, target, refusals.Refusals, out)
				}
			})
		}
	}
}
