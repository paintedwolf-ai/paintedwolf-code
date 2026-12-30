package command_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

func TestCommandTerminalCaptureMissingProgramUsesShellStatus(t *testing.T) {
	cmd, _ := newCommandTool(t)
	out, err := cmd.Run(context.Background(), map[string]any{
		"command":          "portable-command-missing-executable",
		"terminal_capture": map[string]any{},
	}, commandToolContext(t.TempDir(), "session-1", "worker-1"))
	testutil.FailErr(t, "capture missing program", err)
	var got struct {
		ExitCode int    `json:"exit_code"`
		OK       bool   `json:"ok"`
		Tail     string `json:"tail"`
	}
	testutil.FailErr(t, "decode capture", json.Unmarshal([]byte(out), &got))
	if got.ExitCode != 127 || got.OK || !strings.Contains(got.Tail, "bash: portable-command-missing-executable: command not found") {
		t.Fatalf("missing capture result: %s", out)
	}
}

func TestCommandTerminalCaptureExitedNonzeroReportsFailure(t *testing.T) {
	cmd, registry := newCommandTool(t)
	registry.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	out, err := cmd.Run(context.Background(), map[string]any{
		"command":          "/bin/sh -c 'exit 7'",
		"terminal_capture": map[string]any{},
	}, commandToolContext(t.TempDir(), "session-2", "worker-2"))
	testutil.FailErr(t, "capture exited program", err)
	var got struct {
		ExitCode int  `json:"exit_code"`
		OK       bool `json:"ok"`
	}
	testutil.FailErr(t, "decode capture", json.Unmarshal([]byte(out), &got))
	if got.ExitCode != 7 || got.OK {
		t.Fatalf("failed capture result: %s", out)
	}
}

func commandToolContext(root, sessionID, workerJobID string) tools.ToolContext {
	return tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID,
			WorkerJobID: workerJobID,
			Agent:       "implement"},
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "primary", Path: root, IsPrimary: true}}},
	}
}

// newCommandTool builds the retained confined runner used by one-shot
// captures and external process launches.
func newCommandTool(t *testing.T) (*command.CommandTool, *bgprocess.Registry) {
	t.Helper()
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, []sandbox.ToolProfile{
		{ID: "implement", Tools: map[string]bool{"command": true}},
	})
	reg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	// Command output reads are screened, so a registry without a projector withholds them.
	reg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	return &command.CommandTool{
		Runner:     hostcmd.NewRunner(),
		Boundary:   boundary,
		Background: reg,
		Programs:   programtest.Authority(boundary, "implement"),
	}, reg
}
