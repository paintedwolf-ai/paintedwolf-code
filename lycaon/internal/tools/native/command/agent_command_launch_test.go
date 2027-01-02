package command

import (
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolchain"
	"github.com/lycaon/lycaon/internal/tools"
)

// launchCacheFixture makes a cache convention outside shared temp, which
// closes cache writes, and leaves every catalog cache variable unset.
func launchCacheFixture(t *testing.T) string {
	t.Helper()
	account, err := user.LookupId(strconv.Itoa(os.Getuid()))
	testutil.FailErr(t, "look up account home", err)
	home, err := os.MkdirTemp(account.HomeDir, ".paintedwolf-launch-test-") //nolint:usetesting // Must be outside machine temp.
	testutil.FailErr(t, "create home outside temp", err)
	t.Cleanup(func() { testutil.FailErr(t, "remove home fixture", os.RemoveAll(home)) })
	t.Setenv("HOME", home)
	cacheBase := filepath.Join(home, "cache")
	t.Setenv("XDG_CACHE_HOME", cacheBase)
	testutil.FailErr(t, "create the cache convention", os.Mkdir(cacheBase, 0o700))
	for _, tc := range toolchain.All() {
		for _, v := range tc.CacheEnvironment {
			t.Setenv(v.Name, "")
		}
	}
	return cacheBase
}

// Every agent command carries the toolchain catalog's environment, with each
// cache pointed below a default write root.
func TestAgentCommandLaunchCarriesTheToolchainEnvironment(t *testing.T) {
	cacheBase := launchCacheFixture(t)
	confinement := &confine.Confinement{Roots: []string{t.TempDir()}}
	launch := agentCommandLaunch(tools.ToolContext{}, "test-command", confinement, nil, "synthetic command")

	if launch.Environment != lycexec.EnvironmentReduced {
		t.Fatalf("expected EnvironmentReduced, got %q", launch.Environment)
	}
	roots, err := confine.WriteRootsForBoundary(nil, nil, "")
	if err != nil || !slices.Contains(roots, fspath.CanonicalPath(cacheBase)) {
		t.Fatalf("cache convention %s is not a default write root: %v %v", cacheBase, roots, err)
	}
	want := toolchain.Environment(cacheBase, nil)
	for _, tc := range toolchain.All() {
		for _, v := range tc.CacheEnvironment {
			if !slices.Contains(want, v.Name+"="+filepath.Join(cacheBase, v.Value)) {
				t.Fatalf("toolchain environment does not point %s below %s: %v", v.Name, cacheBase, want)
			}
		}
	}
	for _, entry := range want {
		if !slices.Contains(launch.ExtraEnv, entry) {
			t.Fatalf("launch environment lacks %s: %v", entry, launch.ExtraEnv)
		}
	}
}

// A cache variable the person set keeps its value when it names a path under
// a default write root, and is replaced when it names any other path.
func TestAgentCommandLaunchKeepsAConfiguredCacheOnlyUnderAWriteRoot(t *testing.T) {
	cacheBase := launchCacheFixture(t)
	var variables []toolchain.Variable
	for _, tc := range toolchain.All() {
		variables = append(variables, tc.CacheEnvironment...)
	}
	if len(variables) == 0 {
		t.Fatal("the toolchain catalog declares no cache variable")
	}
	variable := variables[0]
	catalog := variable.Name + "=" + filepath.Join(cacheBase, variable.Value)
	for name, tc := range map[string]struct{ value, want string }{
		"under a write root": {filepath.Join(cacheBase, "own"), variable.Name + "=" + filepath.Join(cacheBase, "own")},
		"outside the roots":  {filepath.Join(t.TempDir(), "own"), catalog},
		"relative":           {"own", catalog},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(variable.Name, tc.value)
			launch := agentCommandLaunch(tools.ToolContext{}, "test-command", &confine.Confinement{Roots: []string{t.TempDir()}}, nil, "synthetic command")
			if !slices.Contains(launch.ExtraEnv, tc.want) {
				t.Fatalf("launch environment lacks %s: %v", tc.want, launch.ExtraEnv)
			}
		})
	}
}

func TestAgentCommandLaunchRecordsItsProcessInTheWorkersView(t *testing.T) {
	var recorded []osprocess.Incarnation
	tctx := tools.ToolContext{Source: tools.InvocationSource{RecordViewProcess: func(first osprocess.Incarnation) error {
		recorded = append(recorded, first)
		return nil
	}}}
	launch := agentCommandLaunch(tctx, "test-command", nil, nil, "synthetic command")
	if launch.RecordStart == nil {
		t.Fatal("agent launch does not record its process")
	}
	first := osprocess.Incarnation{PID: 7, Start: 1}
	if err := launch.RecordStart(first); err != nil || len(recorded) != 1 || recorded[0] != first {
		t.Fatalf("recorded=%v err=%v", recorded, err)
	}
}

func TestBindAgentLaunchSettlesOutcomeFacts(t *testing.T) {
	if !confine.Available() {
		if runtime.GOOS == "linux" {
			t.Fatal("linux confinement is unavailable on this host")
		}
		t.Skip("this host has no confinement adapter")
	}
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	t.Setenv("LYCAON_SANDBOX_NETWORK", "deny")
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	root := projectroot.RootRef{ID: "root-bind", Path: t.TempDir(), IsPrimary: true}
	out := &tools.ToolInvocationOut{}
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-bind", ProjectID: "proj-bind"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{root}, ActiveRootID: root.ID},
		Effects:  tools.InvocationEffects{Out: out},
	}
	_, release, err := BindAgentLaunch(t.Context(), tctx, "git", "git ls-remote origin", nil)
	if err != nil || release == nil {
		t.Fatalf("BindAgentLaunch err=%v releaseNil=%t", err, release == nil)
	}
	release(t.Context(), tools.AgentLaunchOutcome{
		Failed: true,
		Refusals: []confine.SandboxRefusal{{
			Operation: "network-outbound",
			Target:    "/tmp/agent.sock",
			Count:     1,
			Recovery:  confine.RecoverSocketPath,
			Grant:     "/tmp/agent.sock",
		}},
		GitTransport: &confine.GitTransportObservation{
			ExecutionID:  "exec-bind-test",
			Command:      "git ls-remote origin",
			ExitCode:     128,
			Cause:        confine.GitTransportCauseEndpointDenied,
			Stage:        "policy",
			PolicyReason: "egress_rule_deny",
		},
	})

	var obs confine.Observation
	out.WithLock(func(o *tools.ToolInvocationOut) {
		obs = o.Facts.Confine
	})
	if !obs.Applied {
		t.Fatalf("expected confined observation to be applied: %+v", obs)
	}
	if !slices.ContainsFunc(obs.Refusals.Refusals, func(r confine.SandboxRefusal) bool {
		return r.Target == "/tmp/agent.sock" && r.Recovery == confine.RecoverSocketPath && r.Grant == "/tmp/agent.sock"
	}) {
		t.Fatalf("settled refusals missing /tmp/agent.sock: %+v", obs.Refusals.Refusals)
	}
	if !slices.ContainsFunc(obs.GitTransports, func(tr confine.GitTransportObservation) bool {
		return tr.ExecutionID == "exec-bind-test" && tr.Cause == confine.GitTransportCauseEndpointDenied
	}) {
		t.Fatalf("settled git transports missing exec-bind-test: %+v", obs.GitTransports)
	}
	if !slices.Contains(obs.FailedStages, "git ls-remote origin") {
		t.Fatalf("settled failed stages missing command line: %+v", obs.FailedStages)
	}
}
