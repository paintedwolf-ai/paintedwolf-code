package confine_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	confinefixture "github.com/lycaon/lycaon/internal/testsetup/confine"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolchain"
)

func TestToolchainStartupUnderConfinement(t *testing.T) {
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
	for _, entry := range toolchain.Environment(confine.CacheConventionDir(), nil) {
		name, value, _ := strings.Cut(entry, "=")
		t.Setenv(name, value)
	}
	c := confine.Confinement{
		Roots:      liveBoundaryRoots(project),
		Workspaces: confine.WorkspaceRoots{SessionScratch: scratch},
		Network:    confine.NetworkDeny,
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
	if reports.Witness != liveRefusalWitness || reports.Omitted != 0 {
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
		{Witness: liveRefusalWitness, Omitted: 1},
		{Witness: confine.WitnessUnavailable},
	} {
		for _, paired := range []confine.SandboxRefusals{other, redacted.Merge(other), other.Merge(write)} {
			if startupReportsMatch(paired, false) || startupReportsMatch(paired, true) {
				t.Errorf("invalid or incomplete startup evidence accepted: %+v", paired)
			}
		}
	}
}
