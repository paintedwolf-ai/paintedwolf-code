package command

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/packageexec"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestAgentCommandLaunchInjectsPackageCacheEnv(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	service, err := packageexec.NewService()
	if err != nil {
		t.Fatalf("load package execution catalog: %v", err)
	}
	execution, matched := service.ClassifyTerminalInput("npm install unclaimed-company-tool")
	if !matched || len(execution.CacheEnvironment) == 0 {
		t.Fatalf("classified execution carries no declared cache environment: %+v", execution)
	}
	tctx := tools.ToolContext{Files: tools.InvocationFiles{PackageExecution: execution}}
	confinement := &confine.Confinement{Roots: []string{t.TempDir()}}
	launch := agentCommandLaunch(tctx, "test-command", confinement, nil, "synthetic command")

	if launch.Environment != lycexec.EnvironmentReduced {
		t.Fatalf("expected EnvironmentReduced, got %q", launch.Environment)
	}
	cacheBase := filepath.Join(home, "cache")
	roots, err := confine.WriteRootsForBoundary("", nil, nil, "")
	if err != nil || !slices.Contains(roots, fspath.CanonicalPath(cacheBase)) {
		t.Fatalf("cache convention %s is not a default write root: %v %v", cacheBase, roots, err)
	}
	for name, dir := range execution.CacheEnvironment {
		want := name + "=" + filepath.Join(cacheBase, dir)
		if !slices.Contains(launch.ExtraEnv, want) {
			t.Fatalf("launch environment lacks %s: %v", want, launch.ExtraEnv)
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
