package commands

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func pythonSource(code string, args ...string) string {
	return toolreach.QuoteProgram(append([]string{"python3", "-c", code}, args...))
}

func pythonCall(code string, args ...string) wiring.CitableStep {
	return bundledPythonStep(pythonSource(code, args...))
}

func bundledPythonStep(source string) wiring.CitableStep {
	return wiring.CitableStep{Tool: "command", Args: map[string]any{"command": source, "python_runtime": command.PythonRuntimeBundled}}
}

// Managed references belong in the guest's data or script, never in command argv.
func pythonFile(t *testing.T, run *secretSinkRun, source string) wiring.CitableStep {
	t.Helper()
	run.seed(t, "probe.py", source)
	return bundledPythonStep("python3 probe.py")
}

func pythonWithInputs(t *testing.T, run *secretSinkRun, source string, values ...string) wiring.CitableStep {
	t.Helper()
	data, err := json.Marshal(values)
	testutil.FailErr(t, "encode guest inputs", err)
	run.seed(t, "inputs.json", string(data))
	return pythonFile(t, run, source)
}

// These scenarios mix single-stage Python programs with other commands.
// Join the settled command streams to the matching durable guest execution.
func lastPythonStage(t *testing.T, run *secretSinkRun) (command.ProgramOutcome, pythonevidence.ExecutionRecord) {
	t.Helper()
	messages, err := run.h.Store.Transcript.GetMessages(t.Context(), run.session)
	testutil.FailErr(t, "read transcript", err)
	var expected, observed int
	var callID string
	for _, step := range run.script.Steps {
		if step.Tool == "command" && step.Args["python_runtime"] == command.PythonRuntimeBundled {
			expected++
		}
	}
	for _, msg := range messages {
		if msg.Role != wire.MessageRoleAssistant {
			continue
		}
		for _, call := range msg.ToolCalls {
			if call.Name == "command" && call.Args["python_runtime"] == command.PythonRuntimeBundled {
				observed++
				callID = call.ID
			}
		}
	}
	if callID == "" || observed != expected {
		t.Fatalf("observed %d bundled Python calls, expected %d", observed, expected)
	}
	for _, msg := range messages {
		if msg.Role != wire.MessageRoleTool || msg.ToolResult == nil || msg.ToolResult.ToolCallID != callID || msg.ToolResult.Tool != "command" {
			continue
		}
		program := run.h.SettledCommandOutcome(t, run.session, msg.ToolResult.Content)
		if len(program.PythonRuntimes) != 1 {
			t.Fatalf("program %s has %d Python stages, want one (status=%d stop=%s)", program.ProgramID, len(program.PythonRuntimes), program.Status, program.StopCode)
		}
		stage := program.PythonRuntimes[0]
		if stage.ProgramID != program.ProgramID || stage.InitiatingTool != msg.ToolResult.Tool || stage.StageExecutionID == "" || stage.RuntimeKind != command.PythonRuntimeBundled || stage.ExecutionID == "" {
			t.Fatalf("expected a single bundled Python stage in program %s", program.ProgramID)
		}
		store, err := portablepython.NewFileReceiptStore(filepath.Join(os.Getenv("LYCAON_CONFIG_DIR"), "portable-python", "receipts"))
		testutil.FailErr(t, "open guest receipt store", err)
		executions, err := store.LoadExecutions()
		testutil.FailErr(t, "read guest executions", err)
		for _, record := range executions {
			if record.ExecutionID != stage.ExecutionID {
				continue
			}
			if record.CompletedAt.IsZero() || record.SessionID != run.session || record.CallID != stage.StageExecutionID || stage.ExitCode != record.ExitCode || stage.CleanCompletion != record.CleanCompletion {
				t.Fatalf("Python stage disagrees with recorded execution %s", stage.ExecutionID)
			}
			return program, record
		}
		t.Fatalf("no durable guest execution %s", stage.ExecutionID)
	}
	t.Fatal("missing Python command result")
	return command.ProgramOutcome{}, pythonevidence.ExecutionRecord{}
}
