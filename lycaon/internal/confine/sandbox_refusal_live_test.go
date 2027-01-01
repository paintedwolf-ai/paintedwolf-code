package confine_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/enginepaths"
	pwexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/protectedpath"
	confinefixture "github.com/lycaon/lycaon/internal/testsetup/confine"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolchain"
)

// refusalsOfWithConfinement collects kernel reports for one confined action.
func refusalsOfWithConfinement(t *testing.T, self string, c confine.Confinement, name string, args ...string) (confine.SandboxRefusals, string, error) {
	t.Helper()
	lease, err := confine.BindAction(&c, confine.EgressCommand{SessionID: "refusal-live", ToolName: "command", CommandLine: name})
	testutil.FailErr(t, "bind action", err)
	cmd, cleanup, err := confinetest.Command(context.Background(), self, name, args, c)
	testutil.FailErr(t, "build confined command", err)
	out, runErr := cmd.CombinedOutput()
	cleanup()
	refusals := lease.SettledRefusals(t.Context())
	lease.Close(t.Context())
	return refusals, string(out), runErr
}

// refusalsOf collects kernel reports for one confined action.
func refusalsOf(t *testing.T, self string, roots []string, name string, args ...string) (confine.SandboxRefusals, string) {
	t.Helper()
	reports, out, _ := refusalsOfWithConfinement(t, self, confine.Confinement{Roots: liveBoundaryRoots(roots...), Network: confine.NetworkDeny}, name, args...)
	return reports, out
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
	if refusals.Witness != liveRefusalWitness || refusals.Counted() == nil {
		t.Fatalf("reports = %+v, want a counted %s witness", refusals, liveRefusalWitness)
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
	if len(refusals.Refusals) != 0 || len(refusals.Omitted) != 0 {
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
		fromInside  = "import os, sys\nos.chdir(os.path.dirname(sys.argv[1]))\nsys.argv[1] = os.path.basename(sys.argv[1])\n"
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
			{name: "folder-from-inside", script: fromInside + mkdirScript, directory: true},
			{name: "file-from-inside", script: fromInside + fileScript, directory: false},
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

func TestToolchainStartupUnderConfinement(t *testing.T) {
	self := requireLiveBoundary(t)
	confinefixture.RequireRefusalReports(t)
	project, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve project", err)
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve session scratch", err)
	scratch = filepath.Join(scratch, `session 2.3.4 ' " scratch`)
	scratchTmp := enginepaths.ProgramTempUnder(scratch)
	testutil.FailErr(t, "initialize session scratch temp", os.MkdirAll(scratchTmp, 0o700))
	config := outsideTemporaryWriteRoots(t)
	t.Setenv("HOME", config)
	t.Setenv("XDG_CONFIG_HOME", config)
	cache := filepath.Join(config, "cache")
	t.Setenv("XDG_CACHE_HOME", cache)
	testutil.FailErr(t, "initialize the cache convention", os.MkdirAll(cache, 0700))
	for _, root := range toolchain.ResidualRoots() {
		testutil.FailErr(t, "initialize residual toolchain state", os.MkdirAll(root, 0700))
	}
	c := confine.Confinement{
		Roots:      liveBoundaryRoots(project),
		Workspaces: confine.WorkspaceRoots{SessionScratch: scratch},
		Network:    confine.NetworkDeny,
	}

	for _, entry := range pwexec.AgentLaunch(pwexec.LaunchAgentCommand, "startup", &c).ExtraEnv {
		name, value, _ := strings.Cut(entry, "=")
		t.Setenv(name, value)
	}
	verifiedVersion := false
	check := func(probe toolchain.Probe, writesHome bool) {
		t.Helper()
		name, err := exec.LookPath(probe.Executable)
		if err != nil {
			if probe.Pattern == "" {
				t.Errorf("required command %s: %v", probe.Executable, err)
			}
			return
		}
		// Warm platform shims and capture the installed version.
		warm, err := exec.Command(name, probe.Args...).CombinedOutput()
		reports, out, runErr := refusalsOfWithConfinement(t, self, c, name, probe.Args...)
		if !startupReportsMatch(reports, writesHome) {
			t.Errorf("%s startup_writes_home=%t: reports %+v, output %s", name, writesHome, reports, out)
		}
		if err != nil {
			// A platform launcher can exist without its runtime.
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && probe.Pattern != "" && probe.Version(string(warm)) == "" {
				t.Logf("unavailable host toolchain %s: %v", name, err)
				return
			}
			t.Errorf("warm %s: %v, output %s", name, err, warm)
			return
		}
		if writesHome {
			return
		}
		if runErr != nil {
			t.Errorf("confined %s: %v, output %s", name, runErr, out)
		}
		if probe.Pattern != "" {
			want, got := probe.Version(string(warm)), probe.Version(out)
			if want == "" || got != want {
				t.Errorf("%s version %q from %q, want %q from %q", name, got, out, want, warm)
			} else if runErr == nil {
				verifiedVersion = true
			}
		}
	}
	check(toolchain.Probe{Executable: "/bin/sh", Args: []string{"-c", "true"}}, false)
	check(toolchain.Probe{Executable: "/usr/bin/env", Args: []string{"true"}}, false)
	check(toolchain.Probe{Executable: "git", Args: []string{"--version"}}, false)
	for _, tc := range toolchain.All() {
		check(tc.VersionProbe, tc.StartupWritesHome)
	}
	if !verifiedVersion {
		t.Fatal("no catalog toolchain version verified under confinement")
	}
}

func startupReportsMatch(reports confine.SandboxRefusals, writesHome bool) bool {
	if reports.Witness != liveRefusalWitness || len(reports.Omitted) != 0 {
		return false
	}
	for _, r := range reports.Refusals {
		if writesHome {
			if r.Recovery != confine.RecoverWriteRoot {
				return false
			}
			continue
		}
		// The kernel returns redacted system information without opening a grant.
		if r.Operation != "system-info" || r.Recovery != confine.RecoverNone || r.Grant != "" {
			return false
		}
	}
	return !writesHome || len(reports.Refusals) > 0
}

func TestStartupRefusalsSurviveStageComposition(t *testing.T) {
	stage := func(operation string, recovery confine.RefusalRecovery) confine.SandboxRefusals {
		return confine.SandboxRefusals{Witness: liveRefusalWitness, Refusals: []confine.SandboxRefusal{{Operation: operation, Recovery: recovery, Count: 1}}}
	}
	redacted := stage("system-info", confine.RecoverNone)
	write := stage("file-write-create", confine.RecoverWriteRoot)
	floor := stage("file-read-data", confine.RecoverNone)
	if !startupReportsMatch(redacted, false) || !startupReportsMatch(write, true) {
		t.Fatal("valid startup evidence rejected")
	}
	for _, other := range []confine.SandboxRefusals{
		floor, redacted.Merge(write), write.Merge(redacted),
		{Witness: liveRefusalWitness, Omitted: []confine.SandboxRefusal{{Count: 1}}},
		{Witness: confine.WitnessUnavailable},
	} {
		for _, paired := range []confine.SandboxRefusals{other, redacted.Merge(other), other.Merge(write)} {
			if startupReportsMatch(paired, false) || startupReportsMatch(paired, true) {
				t.Errorf("invalid or incomplete startup evidence accepted: %+v", paired)
			}
		}
	}
}

// Ordinary programs bring folders such as .agents along with a project. Where
// the sandbox cannot tell theirs from a prepared one, running the command again succeeds.
func TestAProjectBringsItsOrdinaryFoldersInAtMostTwoRuns(t *testing.T) {
	self := requireLiveBoundary(t)
	confinefixture.RequireRefusalReports(t)
	source := fspath.CanonicalPath(t.TempDir())
	above := policyAncestors()
	for _, location := range protectedpath.AgentPolicyLocations() {
		// The folder itself is protected: what goes in it needs approval.
		delete(above, location.Dir)
	}
	names := slices.Sorted(maps.Keys(above))
	for _, name := range names {
		testutil.FailErr(t, "source folder", os.MkdirAll(filepath.Join(source, name), 0o700))
		testutil.FailErr(t, "source file", os.WriteFile(filepath.Join(source, name, "ordinary.txt"), []byte("ordinary"), 0o600))
	}
	for program, script := range map[string]string{
		"mkdir":       `for n; do mkdir -p "$n" && cp "$SOURCE/$n/ordinary.txt" "$n/" || exit 1; done`,
		"copy":        `cp -R "$SOURCE/." .`,
		"tar":         `tar -C "$SOURCE" -cf - . | tar -xf -`,
		"no such one": `mkdir -p src && echo ordinary > src/file`,
	} {
		t.Run(program, func(t *testing.T) {
			project := fspath.CanonicalPath(t.TempDir())
			script := "cd " + project + " && SOURCE=" + source + " && " + script
			run := func() (confine.SandboxRefusals, string, error) {
				return refusalsOfWithConfinement(t, self, confine.Confinement{Roots: liveBoundaryRoots(project), Network: confine.NetworkDeny},
					"/bin/sh", append([]string{"-c", script, "sh"}, names...)...)
			}
			refusals, out, err := run()
			if err != nil {
				if !slices.ContainsFunc(refusals.Refusals, func(r confine.SandboxRefusal) bool { return r.ProjectFolder != nil && len(r.ProjectFolder.Made) > 0 }) {
					t.Fatalf("refused without a next step: %s\n%+v", out, refusals)
				}
				refusals, out, err = run()
			}
			if err != nil {
				t.Fatalf("still refused: %v\n%s\n%+v", err, out, refusals)
			}
			for _, name := range names {
				_, err := os.Stat(filepath.Join(project, name, "ordinary.txt"))
				if wanted := program != "no such one"; (err == nil) != wanted {
					t.Errorf("%s arrived: %v, want %v", name, err == nil, wanted)
				}
				if _, err := os.Lstat(filepath.Join(project, name)); program == "no such one" && err == nil {
					t.Errorf("%s was created for a command that did not ask for it", name)
				}
			}
		})
	}
}

// An action listens on a granted port from the program's listen until it closes
// the socket, and not on one that is only bound.
func TestAnActionTellsOfThePortItListensOn(t *testing.T) {
	self := requireLiveBoundary(t)
	python := requirePython(t)
	confinefixture.RequireRefusalReports(t)
	ports := make([]uint16, 2)
	for i := range ports {
		free, err := net.Listen("tcp4", "127.0.0.1:0")
		testutil.FailErr(t, "find a free port", err)
		defer free.Close()
		ports[i] = uint16(free.Addr().(*net.TCPAddr).Port)
		testutil.FailErr(t, "free the port", free.Close())
	}
	c := confine.Confinement{Roots: liveBoundaryRoots(t.TempDir()), Network: confine.NetworkDeny, LocalListen: true, LocalListenPorts: ports}
	lease, err := confine.BindAction(&c, confine.EgressCommand{SessionID: "listen-live", ToolName: "command", CommandLine: "server"})
	testutil.FailErr(t, "bind action", err)
	defer lease.Close(t.Context())
	began := make(chan struct{}, 8)
	complete := lease.OnListening(func() { began <- struct{}{} })
	source := fmt.Sprintf(`
import socket, sys
bound, server = socket.socket(), socket.socket()
bound.bind(("127.0.0.1", %d))
server.bind(("127.0.0.1", %d))
server.listen()
print("up", flush=True)
sys.stdin.readline()
server.close()
print("closed", flush=True)
sys.stdin.read()
`, ports[0], ports[1])
	cmd, cleanup, err := confinetest.Command(t.Context(), self, python, []string{"-c", source}, c)
	testutil.FailErr(t, "build confined command", err)
	defer cleanup()
	stdin, err := cmd.StdinPipe()
	testutil.FailErr(t, "open stdin", err)
	stdout, err := cmd.StdoutPipe()
	testutil.FailErr(t, "open stdout", err)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	testutil.FailErr(t, "start server", cmd.Start())
	lines := bufio.NewReader(stdout)
	_, err = lines.ReadString('\n')
	testutil.FailErr(t, "wait for the server", err)
	if complete {
		testutil.Receive(t, "a report of the listener", began)
	}
	open, err := lease.Listening(t.Context())
	testutil.FailErr(t, "read the open ports", err)
	_, err = io.WriteString(stdin, "close\n")
	testutil.FailErr(t, "ask for the close", err)
	_, err = lines.ReadString('\n')
	testutil.FailErr(t, "wait for the close", err)
	closed, err := lease.Listening(t.Context())
	testutil.FailErr(t, "read the ports after the close", err)
	testutil.FailErr(t, "end the server", stdin.Close())
	if err := cmd.Wait(); err != nil {
		t.Fatalf("server: %v\n%s", err, stderr.String())
	}
	lease.SettledRefusals(t.Context())
	if !slices.Equal(open, ports[1:]) || len(closed) != 0 {
		t.Fatalf("it listened on %v and after the close on %v, want %v and none", open, closed, ports[1:])
	}
}
