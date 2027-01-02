package command

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestEvaluateDirectSSHStageUsesWitnessedRefusalsOnly(t *testing.T) {
	home := canonicalPathOrClean(t.TempDir())
	trust := filepath.Join(home, ".ssh", "known_hosts")
	key := filepath.Join(home, ".ssh", "id_ed25519")
	socket := filepath.Join(home, "agent.sock")
	stamp := func(path string, recovery confine.RefusalRecovery) confine.SandboxRefusal {
		return confine.SandboxRefusal{Target: path, Grant: path, Recovery: recovery}
	}
	trustRefusal := stamp(trust, confine.RecoverReadPath)
	keyProbe := stamp(key, confine.RecoverReadPath)
	socketRefusal := stamp(socket, confine.RecoverSocketPath)
	argv := []string{"ssh", "-o", "StrictHostKeyChecking=yes", "git@fixture.example"}
	env := []string{"HOME=" + home, "SSH_AUTH_SOCK=" + socket}
	t.Run("precise known hosts and socket witnesses", func(t *testing.T) {
		refusals := confine.SandboxRefusals{
			Witness:  confine.WitnessKernel,
			Refusals: []confine.SandboxRefusal{keyProbe, trustRefusal, socketRefusal},
		}
		filtered, observations := evaluateDirectSSHStage(t.Context(), tools.ToolContext{}, confine.Boundary{}, "ssh", argv, env, 255, nil, refusals)
		if len(observations) != 1 || observations[0].Cause != confine.SSHFailureHostKeyUnreadable ||
			observations[0].TrustPath != trust || observations[0].AgentSocket != socket ||
			!slices.Contains(observations[0].ProbedPaths, key) {
			t.Fatalf("observations = %+v", observations)
		}
		if !slices.Equal(filtered.Refusals, []confine.SandboxRefusal{trustRefusal, socketRefusal}) {
			t.Fatalf("actionable refusals = %+v", filtered.Refusals)
		}
	})
	t.Run("missing witnesses never authorize recovery", func(t *testing.T) {
		refusals := confine.SandboxRefusals{Witness: confine.WitnessIncomplete}
		filtered, observations := evaluateDirectSSHStage(t.Context(), tools.ToolContext{}, confine.Boundary{}, "ssh", argv, env, 255, nil, refusals)
		if len(observations) > 0 || len(filtered.Refusals) > 0 {
			t.Fatalf("unsupported recovery from failure status: %+v %+v", filtered, observations)
		}
	})
	t.Run("port refusal precedes trust", func(t *testing.T) {
		port := stamp("22", confine.RecoverOutboundPort)
		refusals := confine.SandboxRefusals{Refusals: []confine.SandboxRefusal{port, trustRefusal}}
		filtered, observations := evaluateDirectSSHStage(t.Context(), tools.ToolContext{}, confine.Boundary{}, "ssh", argv, env, 255, nil, refusals)
		if len(observations) > 0 || !slices.Contains(filtered.Refusals, port) {
			t.Fatalf("transport refusal displaced: %+v %+v", filtered, observations)
		}
	})
	t.Run("filtering preserves omitted and lost refusal accounting", func(t *testing.T) {
		omitted := stamp(filepath.Join(home, "extra.txt"), confine.RecoverReadPath)
		complete := confine.SandboxRefusals{
			Witness:  confine.WitnessKernel,
			Refusals: []confine.SandboxRefusal{keyProbe, trustRefusal, socketRefusal},
			Omitted:  []confine.SandboxRefusal{omitted},
			Lost:     false,
		}
		filtered, _ := evaluateDirectSSHStage(t.Context(), tools.ToolContext{}, confine.Boundary{}, "ssh", argv, env, 255, nil, complete)
		counted := filtered.Counted()
		if filtered.Lost || !slices.Equal(filtered.Omitted, []confine.SandboxRefusal{omitted}) || counted == nil || *counted != 3 {
			t.Fatalf("complete filtered = %+v counted=%v, want Lost=false Omitted=1 Counted=3", filtered, counted)
		}

		lost := confine.SandboxRefusals{
			Witness:  confine.WitnessIncomplete,
			Refusals: []confine.SandboxRefusal{keyProbe, trustRefusal, socketRefusal},
			Omitted:  []confine.SandboxRefusal{omitted},
			Lost:     true,
		}
		filteredLost, _ := evaluateDirectSSHStage(t.Context(), tools.ToolContext{}, confine.Boundary{}, "ssh", argv, env, 255, nil, lost)
		if !filteredLost.Lost || filteredLost.Witness != confine.WitnessIncomplete || filteredLost.Counted() != nil ||
			!slices.Equal(filteredLost.Refusals, []confine.SandboxRefusal{trustRefusal, socketRefusal}) ||
			!slices.Equal(filteredLost.Omitted, []confine.SandboxRefusal{omitted}) {
			t.Fatalf("lost filtered = %+v counted=%v, want Lost=true Counted=nil with trust+socket+omitted preserved", filteredLost, filteredLost.Counted())
		}
	})
}

func TestWrappedSSHRequiresTheRefusedClientAndAnUnambiguousInvocation(t *testing.T) {
	home := canonicalPathOrClean(t.TempDir())
	trust := filepath.Join(home, ".ssh", "known_hosts")
	for _, tc := range []struct {
		program, process string
		want             bool
	}{
		{"/usr/bin/env", "ssh", true},
		{"/usr/bin/env", "other", false},
		{"/usr/bin/env", "", false},
		{"/bin/echo", "ssh", false},
	} {
		refusals := confine.SandboxRefusals{Witness: confine.WitnessKernel, Refusals: []confine.SandboxRefusal{
			{Process: tc.process, Target: trust, Grant: trust, Recovery: confine.RecoverReadPath},
		}}
		args := []string{tc.program, "--", "HOME=" + home, "/usr/bin/ssh", "git@fixture.example"}
		filtered, observations := evaluateDirectSSHStage(t.Context(), tools.ToolContext{}, confine.Boundary{}, "stage", args, []string{"HOME=/other"}, 255, nil, refusals)
		if !slices.Equal(filtered.Refusals, refusals.Refusals) || (len(observations) == 1) != tc.want ||
			tc.want && (observations[0].TrustPath != trust || observations[0].Cause != confine.SSHFailureHostKeyUnreadable) {
			t.Fatalf("program=%s process=%s observations=%+v refusals=%+v", tc.program, tc.process, observations, filtered)
		}
	}
}
