//go:build !windows

package smoke_test

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

const heldWorkerModel = `responses:
  - pattern: "delegate the long check"
    tool_calls:
      - id: call_delegate
        name: task
        args:
          agent_type: explorer
          brief:
            goal: Run the long check
            done_when: ["The check has run."]
    follow_up_text: Delegated.
  - pattern: "Run the long check"
    tool_calls:
      - id: call_long_check
        name: command
        args:
          command: sleep 600
    follow_up_text: The check was interrupted; nothing else is left to do.
  - pattern: ".*"
    text: done
`

// However the engine ends while a worker is at work, the next engine on the
// store takes the worker up again and the worker finishes.
func TestAWorkerAtWorkGoesOnAfterTheEngineEnds(t *testing.T) {
	testutil.SkipIfShort(t, "starts the real engine")
	for name, sig := range map[string]syscall.Signal{
		"terminated":  syscall.SIGTERM,
		"interrupted": syscall.SIGINT,
		"killed":      syscall.SIGKILL,
	} {
		t.Run(name, func(t *testing.T) {
			work := t.TempDir()
			files := engineFiles{work: work, configRoot: filepath.Join(work, "engine-root"), tmpDir: filepath.Join(work, "tmp"),
				apiToken: "restart-" + uuid.NewString()}
			project := filepath.Join(work, "project")
			fixtures := filepath.Join(files.configRoot, config.ConfigDirName, "fixtures")
			for _, dir := range []string{project, fixtures, files.tmpDir} {
				testutil.FailErr(t, "create engine directory", os.MkdirAll(dir, 0o700))
			}
			testutil.FailErr(t, "write mock model", os.WriteFile(filepath.Join(fixtures, "mock_llm.yaml"), []byte(heldWorkerModel), 0o600))

			proc, done, baseURL := files.start(t, os.Getpid())
			projectID := createSmokeProject(t, baseURL, files.apiToken, project)
			sessionID := createSmokeSession(t, baseURL, files.apiToken, projectID)
			submitPrompt(t, baseURL, files.apiToken, sessionID, "delegate the long check")
			before := awaitWorker(t, baseURL, files.apiToken, projectID, sessionID, "the worker runs its command", func(w api.WorkerTask) bool {
				return w.Status == api.WorkerStatusRunning && calledTool(t, baseURL, files.apiToken, w.ChildSessionID, "call_long_check")
			})
			testutil.FailErr(t, "end the engine", proc.Process.Signal(sig))
			testutil.AwaitClosed(t, "the engine exits", done.done)

			_, _, baseURL = files.start(t, os.Getpid())
			after := awaitWorker(t, baseURL, files.apiToken, projectID, sessionID, "the worker ends", func(w api.WorkerTask) bool {
				return w.Status.IsTerminal()
			})
			if after.ID != before.ID || after.ChildSessionID != before.ChildSessionID || after.Status != api.WorkerStatusComplete {
				t.Fatalf("worker %s (chat %s) ended as %s (chat %s, error %q), want the same worker complete",
					before.ID, before.ChildSessionID, after.Status, after.ChildSessionID, after.Error)
			}
		})
	}
}

func awaitWorker(t *testing.T, baseURL, apiToken, projectID, sessionID, step string, holds func(api.WorkerTask) bool) api.WorkerTask {
	t.Helper()
	var found api.WorkerTask
	testutil.WaitFor(t, step, func() bool {
		var list struct {
			Workers []api.WorkerTask `json:"workers"`
		}
		smokeJSON(t, baseURL, apiToken, http.MethodGet, fmt.Sprintf("/v1/workers?project_id=%s&session_id=%s", projectID, sessionID), "", &list)
		if len(list.Workers) == 0 {
			return false
		}
		found = list.Workers[0]
		return holds(found)
	})
	return found
}

func calledTool(t *testing.T, baseURL, apiToken, sessionID, callID string) bool {
	t.Helper()
	if sessionID == "" {
		return false
	}
	for _, msg := range smokeListMessages(t, baseURL, apiToken, sessionID) {
		for _, call := range msg.ToolCalls {
			if call.ID == callID {
				return true
			}
		}
	}
	return false
}
