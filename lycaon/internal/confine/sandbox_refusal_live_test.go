package confine_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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
	"github.com/lycaon/lycaon/internal/toolchain"
)

// refusalsOfWithConfinement collects kernel reports for one confined action.
func refusalsOfWithConfinement(t *testing.T, self string, c confine.Confinement, name string, args ...string) (confine.SandboxRefusals, string) {
	t.Helper()
	lease, err := confine.BindAction(&c, confine.EgressCommand{SessionID: "refusal-live", ToolName: "command", CommandLine: name})
	testutil.FailErr(t, "bind action", err)
	cmd, cleanup, err := confinetest.Command(context.Background(), self, name, args, c)
	testutil.FailErr(t, "build confined command", err)
	out, _ := cmd.CombinedOutput()
	cleanup()
	refusals := lease.SettledRefusals(t.Context())
	lease.Close(t.Context())
	return refusals, string(out)
}

// refusalsOf collects kernel reports for one confined action.
func refusalsOf(t *testing.T, self string, roots []string, name string, args ...string) (confine.SandboxRefusals, string) {
	t.Helper()
	return refusalsOfWithConfinement(t, self, confine.Confinement{Roots: liveBoundaryRoots(roots...), Network: confine.NetworkDeny}, name, args...)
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

	project := t.TempDir()
	refusals, out := refusalsOf(t, self, []string{project}, "/usr/bin/touch", target)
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
	if refused.Layer != confine.FloorOutsideWriteRoots || refused.Recovery != confine.RecoverWriteRoot || refused.Grant != target || refused.CreatesDirectory || refused.Process != "touch" {
		t.Fatalf("refusal = %+v, want an exact file grant for %s from touch", refused, target)
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatalf("refused file exists or could not be inspected: %v", err)
	}

	recovered := confine.Confinement{Roots: []string{project}, GrantedWriteRoots: []string{refused.Grant}, Network: confine.NetworkDeny}
	if code, output := confinedRun(t, self, recovered, "/usr/bin/touch", target); code != 0 {
		t.Fatalf("touch approved file: exit=%d, output=%s", code, output)
	}
	info, err := os.Lstat(target)
	testutil.FailErr(t, "inspect approved file", err)
	if !info.Mode().IsRegular() {
		t.Fatalf("approved path has mode %v", info.Mode())
	}
	sibling := filepath.Join(outside, "sibling")
	if code, output := confinedRun(t, self, recovered, "/usr/bin/touch", sibling); code == 0 {
		t.Fatalf("touch unapproved sibling succeeded: %s", output)
	}
	if _, err := os.Lstat(sibling); !os.IsNotExist(err) {
		t.Fatalf("unapproved sibling exists or could not be inspected: %v", err)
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

// Every catalog toolchain's version probe, run with the environment every
// agent command gets (including the session scratch temporary directory),
// starts without refusals; toolchains that declare startup_writes_home keep
// their home closed and surface only write-root refusals.
func TestOrdinaryToolchainsStartWithoutRefusals(t *testing.T) {
	self := requireLiveBoundary(t)
	confinefixture.RequireRefusalReports(t)
	project, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve project", err)
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve session scratch", err)
	scratchTmp := filepath.Join(scratch, ".tmp")
	testutil.FailErr(t, "initialize session scratch temp", os.MkdirAll(scratchTmp, 0o700))
	t.Setenv("TMPDIR", scratchTmp)
	t.Setenv("TMP", scratchTmp)
	t.Setenv("TEMP", scratchTmp)
	config := outsideTemporaryWriteRoots(t)
	t.Setenv("HOME", config)
	t.Setenv("XDG_CONFIG_HOME", config)
	cache := filepath.Join(config, "cache")
	t.Setenv("XDG_CACHE_HOME", cache)
	testutil.FailErr(t, "initialize the cache convention", os.MkdirAll(cache, 0700))
	for _, root := range toolchain.ResidualRoots() {
		testutil.FailErr(t, "initialize residual toolchain state", os.MkdirAll(root, 0700))
	}
	for _, entry := range toolchain.Environment(confine.CacheConventionDir()) {
		name, value, _ := strings.Cut(entry, "=")
		t.Setenv(name, value)
	}
	type probeCase struct {
		argv              []string
		startupWritesHome bool
	}
	probes := []probeCase{
		{argv: []string{"/bin/sh", "-c", "true"}},
		{argv: []string{"/usr/bin/env", "true"}},
		{argv: []string{"git", "--version"}},
	}
	for _, tc := range toolchain.All() {
		probes = append(probes, probeCase{
			argv:              append([]string{tc.VersionProbe.Executable}, tc.VersionProbe.Args...),
			startupWritesHome: tc.StartupWritesHome,
		})
	}
	c := confine.Confinement{
		Roots:      liveBoundaryRoots(project),
		Workspaces: confine.WorkspaceRoots{SessionScratch: scratch},
		Network:    confine.NetworkDeny,
	}
	for _, probe := range probes {
		name, err := exec.LookPath(probe.argv[0])
		if err != nil {
			continue
		}
		// Warm system shims (such as macOS xcrun wrappers) outside the sandbox first.
		_, _ = exec.Command(name, probe.argv[1:]...).CombinedOutput()
		refusals, out := refusalsOfWithConfinement(t, self, c, name, probe.argv[1:]...)
		if probe.startupWritesHome {
			if len(refusals.Refusals) == 0 {
				t.Errorf("%s declared startup_writes_home but started with no write-root refusal\noutput: %s", strings.Join(probe.argv, " "), out)
				continue
			}
			for _, r := range refusals.Refusals {
				if r.Recovery != confine.RecoverWriteRoot {
					t.Errorf("%s emitted non-write-root refusal %s (recovery=%s)\noutput: %s", strings.Join(probe.argv, " "), r.Display(), r.Recovery, out)
				}
			}
			continue
		}
		if len(refusals.Refusals) > 0 {
			var lines []string
			for _, r := range refusals.Refusals {
				lines = append(lines, r.Display())
			}
			t.Errorf("%s started with refusals:\n%s\noutput: %s", strings.Join(probe.argv, " "), strings.Join(lines, "\n"), out)
		}
	}
}

func TestTemporaryWriteRefusalNamesTheRefusedPath(t *testing.T) {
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
				if refused.Target == target && refused.Layer == confine.FloorOutsideWriteRoots && refused.Recovery == confine.RecoverWriteRoot && refused.Grant == target {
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

const (
	sysvProbeEnv    = "PW_CONFINE_SYSV_PROBE"
	sysvShmIDEnv    = "PW_CONFINE_SYSV_SHM_ID"
	sysvSemIDEnv    = "PW_CONFINE_SYSV_SEM_ID"
	sysvTestFlag    = "-test.run=^TestSysVIPCProbeProcess$"
	sysvPrivateBody = "paintedwolf-sysv"
)

type sysvPrivateResult struct {
	ShmBytesRead string `json:"shm_bytes_read"`
	SemBefore    int    `json:"sem_before"`
	SemAfter     int    `json:"sem_after"`
}

func TestSysVIPCProbeProcess(t *testing.T) {
	if os.Getenv(sysvProbeEnv) != "private" {
		return
	}
	res, err := runSysVPrivateProbe()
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

func runSysVPrivateProbe() (sysvPrivateResult, error) {
	shmID, err := confinetest.SysVShmCreate(4096)
	if err != nil {
		return sysvPrivateResult{}, fmt.Errorf("shmget: %w", err)
	}
	shmRemoved := false
	defer func() {
		if !shmRemoved {
			_ = confinetest.SysVShmRemove(shmID)
		}
	}()
	if err := confinetest.SysVShmWrite(shmID, []byte(sysvPrivateBody)); err != nil {
		return sysvPrivateResult{}, fmt.Errorf("shm write: %w", err)
	}
	gotBytes, err := confinetest.SysVShmRead(shmID, len(sysvPrivateBody))
	if err != nil {
		return sysvPrivateResult{}, fmt.Errorf("shm read: %w", err)
	}
	if err := confinetest.SysVShmRemove(shmID); err != nil {
		return sysvPrivateResult{}, fmt.Errorf("shm remove: %w", err)
	}
	shmRemoved = true

	semID, err := confinetest.SysVSemCreate()
	if err != nil {
		return sysvPrivateResult{}, fmt.Errorf("semget: %w", err)
	}
	semRemoved := false
	defer func() {
		if !semRemoved {
			_ = confinetest.SysVSemRemove(semID)
		}
	}()
	semBefore, err := confinetest.SysVSemGetVal(semID)
	if err != nil {
		return sysvPrivateResult{}, fmt.Errorf("sem getval before: %w", err)
	}
	if err := confinetest.SysVSemAdd(semID, 1); err != nil {
		return sysvPrivateResult{}, fmt.Errorf("semop +1: %w", err)
	}
	semAfter, err := confinetest.SysVSemGetVal(semID)
	if err != nil {
		return sysvPrivateResult{}, fmt.Errorf("sem getval after: %w", err)
	}
	if err := confinetest.SysVSemRemove(semID); err != nil {
		return sysvPrivateResult{}, fmt.Errorf("sem remove: %w", err)
	}
	semRemoved = true

	return sysvPrivateResult{
		ShmBytesRead: string(gotBytes),
		SemBefore:    semBefore,
		SemAfter:     semAfter,
	}, nil
}

func TestConfinedSysVIPCPrivateObjects(t *testing.T) {
	helper := requireLiveBoundary(t)
	confinefixture.RequireRefusalReports(t)
	testBin, err := os.Executable()
	testutil.FailErr(t, "locate test executable", err)

	c := &confine.Confinement{
		Roots:   liveBoundaryRoots(t.TempDir()),
		Network: confine.NetworkDeny,
	}
	lease, err := confine.BindAction(c, confine.EgressCommand{
		SessionID:   "sysv-ipc-live",
		ToolName:    "command",
		CommandLine: "sysv-ipc-probe",
	})
	testutil.FailErr(t, "bind action", err)

	cmd, cleanup, err := confinetest.Command(t.Context(), helper, testBin, []string{sysvTestFlag}, *c)
	testutil.FailErr(t, "build confined command", err)
	cmd.Env = append(os.Environ(), sysvProbeEnv+"=private")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, runErr := cmd.Output()
	cleanup()
	refusals := lease.SettledRefusals(t.Context())
	lease.Close(t.Context())

	if runErr != nil {
		t.Fatalf("confined SysV IPC probe failed: %v\nstdout: %s\nstderr: %s\nrefusals: %+v",
			runErr, stdout, stderr.String(), refusals)
	}
	var got sysvPrivateResult
	testutil.FailErr(t, "decode SysV IPC result", json.Unmarshal(stdout, &got))
	if got.ShmBytesRead != sysvPrivateBody {
		t.Fatalf("shm bytes read = %q, want %q", got.ShmBytesRead, sysvPrivateBody)
	}
	if got.SemBefore != 0 || got.SemAfter != 1 {
		t.Fatalf("semaphore values = (%d, %d), want (0, 1)", got.SemBefore, got.SemAfter)
	}
	if refusals.Witness != liveRefusalWitness {
		t.Fatalf("refusal witness = %q, want %q", refusals.Witness, liveRefusalWitness)
	}
	if len(refusals.Refusals) != 0 || refusals.Omitted != 0 {
		t.Fatalf("expected zero refusals, got %+v", refusals)
	}

	stamped := confine.StampRefusal("command", "sysv-ipc-live", confine.BoundaryOf(c), confine.RefusalContext{
		TerminationReason: "exited",
		Refusals:          refusals,
	})
	if stamped.Attribution != "" || len(stamped.GuidanceCodes) != 0 || len(stamped.Observation.Signals) != 0 || len(stamped.Observation.Refusals.Refusals) != 0 {
		t.Fatalf("expected empty refusal plan, got %+v", stamped)
	}
	if len(refusals.Paths(confine.AccessRead)) != 0 || len(refusals.Paths(confine.AccessWrite)) != 0 {
		t.Fatalf("expected empty refusal paths, got read=%+v write=%+v",
			refusals.Paths(confine.AccessRead), refusals.Paths(confine.AccessWrite))
	}
	if recoverable := refusals.With(
		confine.RecoverWriteRoot,
		confine.RecoverReadPath,
		confine.RecoverCredentialStore,
		confine.RecoverSocketPath,
		confine.RecoverLocalListen,
		confine.RecoverProcessControl,
		confine.RecoverOutboundPort,
		confine.RecoverHostExecution,
	); len(recoverable) != 0 {
		t.Fatalf("expected empty recoverable refusal list, got %+v", recoverable)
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
