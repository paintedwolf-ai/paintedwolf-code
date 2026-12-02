package command

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func newTestBackgroundRegistry(t *testing.T) *bgprocess.Registry {
	t.Helper()
	return bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
}

func TestCommandSubjectSurvivesProcessExit(t *testing.T) {
	registry := newTestBackgroundRegistry(t)
	executable, err := os.Executable()
	testutil.FailErr(t, "locate command fixture", err)
	argument := "-test.list=^TestCommandSubjectSurvivesProcessExit$"
	handle, err := registry.StartPipeline(t.Context(), bgprocess.PipelineSpec{
		SessionID: "session", ProjectID: "project", Mode: bgprocess.JobModeBackground, Runner: hostcmd.NewRunner(),
		Request: hostcmd.Request{Launch: exec.HostLaunch("command presentation test"), ProjectDir: t.TempDir(), Stages: []exec.Stage{{Name: executable, Args: []string{argument}}}},
	})
	testutil.FailErr(t, "start command", err)
	t.Cleanup(func() {
		_, _ = registry.Lifecycle.Stop("session", handle, bgprocess.TerminationStoppedByAgent)
		if _, _, err := registry.Lifecycle.Wait(context.Background(), "session", handle); err != nil {
			t.Errorf("wait for background command: %v", err)
		}
	})
	exitCode, stopped, err := registry.Lifecycle.Wait(t.Context(), "session", handle)
	testutil.FailErr(t, "wait for command", err)
	if exitCode != 0 || stopped {
		t.Fatalf("command fixture did not exit normally: exit code %d, stopped %t", exitCode, stopped)
	}
	for _, tool := range []interface {
		Run(context.Context, map[string]any, tools.ToolContext) (string, error)
	}{
		&CommandOutputTool{Registry: registry}, &CommandStopTool{Registry: registry},
	} {
		captured := &tools.ToolInvocationOut{}
		_, err := tool.Run(t.Context(), map[string]any{"handle": handle, "cursor": float64(0)}, tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "session"},
			Effects:  tools.InvocationEffects{Out: captured},
		})
		testutil.FailErr(t, "read completed command target", err)
		if !strings.Contains(captured.DisplaySubject, argument) || strings.Contains(captured.DisplaySubject, handle) {
			t.Fatalf("target = %q", captured.DisplaySubject)
		}
		other := &tools.ToolInvocationOut{}
		_, err = tool.Run(t.Context(), map[string]any{"handle": handle, "cursor": float64(0)}, tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "other"},
			Effects:  tools.InvocationEffects{Out: other},
		})
		if err == nil || other.DisplaySubject != "" {
			t.Fatal("command target crossed session ownership")
		}
	}
}
