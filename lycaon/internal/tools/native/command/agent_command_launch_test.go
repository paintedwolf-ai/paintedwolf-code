package command

import (
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolchain"
	"github.com/lycaon/lycaon/internal/tools"
)

// Every agent command carries the toolchain catalog's environment, with each
// cache pointed below a default write root.
func TestAgentCommandLaunchCarriesTheToolchainEnvironment(t *testing.T) {
	account, err := user.LookupId(strconv.Itoa(os.Getuid()))
	testutil.FailErr(t, "look up account home", err)
	// Shared temp closes cache writes, so the cache convention lives outside it.
	home, err := os.MkdirTemp(account.HomeDir, ".paintedwolf-launch-test-") //nolint:usetesting // Must be outside machine temp.
	testutil.FailErr(t, "create home outside temp", err)
	t.Cleanup(func() { testutil.FailErr(t, "remove home fixture", os.RemoveAll(home)) })
	t.Setenv("HOME", home)
	cacheBase := filepath.Join(home, "cache")
	t.Setenv("XDG_CACHE_HOME", cacheBase)
	testutil.FailErr(t, "create the cache convention", os.Mkdir(cacheBase, 0o700))
	confinement := &confine.Confinement{Roots: []string{t.TempDir()}}
	launch := agentCommandLaunch(tools.ToolContext{}, "test-command", confinement, nil, "synthetic command")

	if launch.Environment != lycexec.EnvironmentReduced {
		t.Fatalf("expected EnvironmentReduced, got %q", launch.Environment)
	}
	roots, err := confine.WriteRootsForBoundary("", nil, nil, "")
	if err != nil || !slices.Contains(roots, fspath.CanonicalPath(cacheBase)) {
		t.Fatalf("cache convention %s is not a default write root: %v %v", cacheBase, roots, err)
	}
	want := toolchain.Environment(cacheBase)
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

func TestAgentCommandLaunchRecordsItsProcessInTheWorkersView(t *testing.T) {
	var recorded []int
	tctx := tools.ToolContext{Source: tools.InvocationSource{RecordViewProcess: func(pid int) error {
		recorded = append(recorded, pid)
		return nil
	}}}
	launch := agentCommandLaunch(tctx, "test-command", nil, nil, "synthetic command")
	if launch.RecordStart == nil {
		t.Fatal("agent launch does not record its process")
	}
	if err := launch.RecordStart(7); err != nil || len(recorded) != 1 || recorded[0] != 7 {
		t.Fatalf("recorded=%v err=%v", recorded, err)
	}
}

func TestBindAgentLaunchSettlesOutcomeFacts(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	out := &tools.ToolInvocationOut{}
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-bind", ProjectID: "proj-bind"},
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
}
