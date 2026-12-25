//go:build !windows

package smoke_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// The long check says in its file that it runs, then waits in steps short
// enough that the command keeps the worker's turn instead of parking it.
const heldWorkerModel = `responses:
  - pattern: "Run the long check"
    tool_calls:
      - id: call_long_check
        name: command
        args:
          command: echo running >> long.txt; while true; do sleep 5; done
    follow_up_text: &report '{"leg_status":"complete","brief":"Nothing is left to do.","objectives_met":["The check has run."],"remaining_risk":[],"suggested_next_task":""}'
  - pattern: "Run the next check"
    text: *report
  - pattern: "delegate the long check"
    tool_calls:
      - id: call_progress_long
        name: update_progress
        args: {replace: [{label: Run the long check, state: pending}]}
      - id: call_delegate_long
        name: task
        args:
          agent_type: implementer
          brief: {goal: Run the long check, done_when: ["The check has run."]}
          scope: {mode: write, paths: [long.txt]}
    follow_up_text: Delegated.
  - pattern: "delegate the next check"
    tool_calls:
      - id: call_progress_next
        name: update_progress
        args: {replace: [{label: Run the next check, state: pending}]}
      - id: call_delegate_next
        name: task
        args:
          agent_type: implementer
          brief: {goal: Run the next check, done_when: ["The check has run."]}
          scope: {mode: write, paths: [next.txt]}
    follow_up_text: Delegated.
  - pattern: ".*"
    text: done
`

// However the engine ends while a worker is at work, the next engine on the
// store takes the worker up again and the worker finishes.
func TestAWorkerAtWorkGoesOnAfterTheEngineEnds(t *testing.T) {
	testutil.SkipIfShort(t, "starts the real engine")
	signal := func(sig syscall.Signal) func(*os.Process, *os.Process, *smokeProcess) error {
		return func(engine, _ *os.Process, _ *smokeProcess) error { return engine.Signal(sig) }
	}
	for name, end := range map[string]func(engine, parent *os.Process, process *smokeProcess) error{
		// Quitting, restarting the engine and installing an update all send this frame.
		"asked by the app": func(_, _ *os.Process, process *smokeProcess) error {
			_, err := io.WriteString(process.control, "shutdown\n")
			return err
		},
		"left by the app": func(_, parent *os.Process, _ *smokeProcess) error { return parent.Kill() },
		"terminated":      signal(syscall.SIGTERM),
		"interrupted":     signal(syscall.SIGINT),
		"killed":          signal(syscall.SIGKILL),
	} {
		t.Run(name, func(t *testing.T) {
			work := t.TempDir()
			files := engineFiles{work: work, configRoot: filepath.Join(work, "engine-root"), tmpDir: filepath.Join(work, "tmp"),
				apiToken: "restart-" + uuid.NewString()}
			project := filepath.Join(work, "project")
			for _, dir := range []string{project, files.tmpDir} {
				testutil.FailErr(t, "create engine directory", os.MkdirAll(dir, 0o700))
			}
			writeOneWorkerConfig(t, filepath.Join(files.configRoot, config.ConfigDirName))

			parent, _ := startStandInParent(t)
			proc, done, baseURL := files.start(t, parent.Process.Pid)
			projectID := createSmokeProject(t, baseURL, files.apiToken, project)
			sessionID := createSmokeSession(t, baseURL, files.apiToken, projectID)
			submitPrompt(t, baseURL, files.apiToken, sessionID, "delegate the long check")
			var before api.WorkerTask
			testutil.WaitFor(t, "the worker runs its command", func() bool {
				requireDelegated(t, baseURL, files.apiToken, sessionID, "call_delegate_long")
				workers := smokeWorkers(t, baseURL, files.apiToken, projectID, sessionID)
				if len(workers) == 0 {
					return false
				}
				if workers[0].Status.IsTerminal() || workers[0].Status == api.WorkerStatusWaiting {
					t.Fatalf("the worker is %s before the engine ended (error %q)", workers[0].Status, workers[0].Error)
				}
				if workers[0].ChildSessionID == "" {
					return false
				}
				before = workers[0]
				if _, result := smokeToolCall(t, baseURL, files.apiToken, before.ChildSessionID, "call_long_check"); result != nil {
					t.Fatalf("the worker's command ended before the engine did, as %s %v: %s", result.Outcome, result.Codes, result.Content)
				}
				return before.Status == api.WorkerStatusRunning && fileBelow(t, work, "long.txt")
			})
			testutil.FailErr(t, "end the engine", end(proc.Process, parent.Process, done))
			testutil.AwaitClosed(t, "the engine exits", done.done)

			_, _, baseURL = files.start(t, os.Getpid())
			// The engine runs one worker at a time, oldest first, so a later one
			// ends first only if the earlier one was not taken up again.
			submitPrompt(t, baseURL, files.apiToken, sessionID, "delegate the next check")
			var after api.WorkerTask
			testutil.WaitFor(t, "the worker ends", func() bool {
				requireDelegated(t, baseURL, files.apiToken, sessionID, "call_delegate_next")
				laterEnded := false
				for _, worker := range smokeWorkers(t, baseURL, files.apiToken, projectID, sessionID) {
					if worker.ID == before.ID {
						after = worker
					} else {
						laterEnded = laterEnded || worker.Status.IsTerminal()
					}
				}
				if laterEnded && !after.Status.IsTerminal() {
					t.Fatalf("a later worker ended while worker %s is still %q", before.ID, after.Status)
				}
				return after.Status.IsTerminal()
			})
			if after.ChildSessionID != before.ChildSessionID || after.Status != api.WorkerStatusComplete {
				t.Fatalf("worker %s (chat %s) ended as %s (chat %s, error %q), want it complete in the same chat",
					before.ID, before.ChildSessionID, after.Status, after.ChildSessionID, after.Error)
			}
			calls, result := smokeToolCall(t, baseURL, files.apiToken, after.ChildSessionID, "call_long_check")
			if calls != 1 || result == nil || !slices.Contains(result.Codes, policycode.ToolOwnerInterrupted.String()) {
				t.Fatalf("the interrupted command was called %d times and its result is %+v, want one call that says it was interrupted", calls, result)
			}
		})
	}
}

// writeOneWorkerConfig writes the shipped configuration with the mock model and one worker at a time.
func writeOneWorkerConfig(t *testing.T, dir string) {
	t.Helper()
	testutil.FailErr(t, "copy the shipped configuration", os.CopyFS(dir, os.DirFS(filepath.Join(smokeModuleRoot, config.ConfigDirName))))
	workers := filepath.Join(dir, filepath.FromSlash(config.Rel(config.Workers).String()))
	shipped, err := os.ReadFile(workers)
	testutil.FailErr(t, "read worker configuration", err)
	limited := bytes.Replace(shipped, []byte("max_concurrency: 32"), []byte("max_concurrency: 1"), 1)
	if bytes.Equal(limited, shipped) {
		t.Fatal("the worker configuration no longer states the concurrency this test limits")
	}
	testutil.FailErr(t, "limit the engine to one worker", os.WriteFile(workers, limited, 0o600))
	model := filepath.Join(dir, filepath.FromSlash(config.Rel(config.MockLLM).String()))
	testutil.FailErr(t, "create model directory", os.MkdirAll(filepath.Dir(model), 0o700))
	testutil.FailErr(t, "write mock model", os.WriteFile(model, []byte(heldWorkerModel), 0o600))
}

func smokeWorkers(t *testing.T, baseURL, apiToken, projectID, sessionID string) []api.WorkerTask {
	t.Helper()
	var list struct {
		Workers []api.WorkerTask `json:"workers"`
	}
	smokeJSON(t, baseURL, apiToken, http.MethodGet, fmt.Sprintf("/v1/workers?project_id=%s&session_id=%s", projectID, sessionID), "", &list)
	return list.Workers
}

// requireDelegated fails the test once the host has refused the delegation, since no worker follows then.
func requireDelegated(t *testing.T, baseURL, apiToken, sessionID, callID string) {
	t.Helper()
	if _, result := smokeToolCall(t, baseURL, apiToken, sessionID, callID); result != nil && result.Outcome != api.ToolResultOutcomeCompleted {
		t.Fatalf("delegation %s ended as %s %v: %s", callID, result.Outcome, result.Codes, result.Content)
	}
}

// fileBelow reports whether a file of that name exists anywhere below root.
func fileBelow(t *testing.T, root, name string) bool {
	t.Helper()
	found := false
	err := filepath.WalkDir(root, func(_ string, entry fs.DirEntry, err error) error {
		// Folders come and go meanwhile, and a mount keeps one of its own closed.
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
			return nil
		}
		if err == nil && entry.Name() == name {
			found = true
			return fs.SkipAll
		}
		return err
	})
	testutil.FailErr(t, "look for "+name, err)
	return found
}

// smokeToolCall counts how often the chat made the call and returns its last result, if any.
func smokeToolCall(t *testing.T, baseURL, apiToken, sessionID, callID string) (calls int, result *api.ToolResult) {
	t.Helper()
	for _, msg := range smokeListMessages(t, baseURL, apiToken, sessionID) {
		for _, call := range msg.ToolCalls {
			if call.ID == callID {
				calls++
			}
		}
		if msg.ToolResult != nil && msg.ToolResult.ToolCallID == callID {
			result = msg.ToolResult
		}
	}
	return calls, result
}
