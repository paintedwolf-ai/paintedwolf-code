package wiring

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// SettledCommandOutcome reads a command result, following background programs
// to their receipt and retained streams.
func (h *Harness) SettledCommandOutcome(t *testing.T, sessionID, result string) command.ProgramOutcome {
	t.Helper()
	_, body, _, ok := hostmarker.SplitToolJSONBody(result)
	if !ok {
		t.Fatalf("command result has no JSON body: %q", result)
	}
	var outcome command.ProgramOutcome
	testutil.FailErr(t, "decode command result", json.Unmarshal([]byte(body), &outcome))
	if outcome.ProgramID == "" {
		t.Fatalf("command result has no program identity: %q", result)
	}
	if outcome.State != "running" {
		return outcome
	}
	var running command.RunningProgramResult
	testutil.FailErr(t, "decode running command result", json.Unmarshal([]byte(body), &running))
	if running.Handle == "" {
		t.Fatalf("running command %s has no handle", running.ProgramID)
	}

	background := h.Sessions.Manager.Processes.Background
	status, _, err := background.Lifecycle.Wait(t.Context(), sessionID, running.Handle)
	testutil.FailErr(t, "wait for command settlement", err)
	receipt, err := h.Commands.ProgramReceiptResult(t.Context(), sessionID, running.ProgramID)
	testutil.FailErr(t, "read settled command receipt", err)
	outcome = command.ProgramOutcome{}
	testutil.FailErr(t, "decode settled command receipt", json.Unmarshal([]byte(receipt.Result), &outcome))
	if outcome.Status != status {
		t.Fatalf("command %s process exited with status %d, receipt records %d", running.ProgramID, status, outcome.Status)
	}
	snapshot, err := background.Output.ReadCommandOutput(t.Context(), sessionID, running.Handle, 0)
	testutil.FailErr(t, "read settled command streams", err)
	if snapshot.Output.Running {
		t.Fatalf("command %s output is still running after settlement", running.ProgramID)
	}
	var stdout, stderr strings.Builder
	for _, chunk := range snapshot.Output.Chunks {
		switch chunk.Stream {
		case "stdout":
			stdout.WriteString(chunk.Text)
		case "stderr":
			stderr.WriteString(chunk.Text)
		default:
			t.Fatalf("command %s returned output without a stdout or stderr stream: %q", running.ProgramID, chunk.Stream)
		}
	}
	outcome.Stdout = stdout.String()
	outcome.Stderr = stderr.String()
	outcome.Truncated = outcome.Truncated || snapshot.Output.Truncated
	return outcome
}
