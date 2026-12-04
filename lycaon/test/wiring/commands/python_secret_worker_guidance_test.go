package commands

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/decide/decidetest"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonSecretWorkerUsesExistingReferenceWithoutManagementTools(t *testing.T) {
	for _, agent := range []string{orchestration.ProfileImplementer, orchestration.ProfileCodeReviewer} {
		t.Run(agent, func(t *testing.T) {
			writable := agent == orchestration.ProfileImplementer
			script := &wiring.CitableScriptLLM{}
			h := wiring.BuildForTest(t, wiring.WithLLMClient(script), wiring.WithDecider(&decidetest.Fake{}))
			dir := t.TempDir()
			wiring.WriteTestProjectApprovalsAllowWrite(t, dir)
			parent, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, dir)
			testutil.FailErr(t, "create worker parent", err)
			run := &secretSinkRun{h: h, session: parent.ID, dir: dir, script: script}
			requirePythonHTTPRuntime(t, run)
			_, err = putPythonVariable(t, run, parent, "worker token", "WORKER_TOKEN", secretcap.ScopeChat)
			testutil.FailErr(t, "create parent credential", err)
			target, received := startSecretUseRecorder(t, run)
			code := `print("worker-ready")`
			mode := wire.TaskScopeModeRead
			if writable {
				mode = wire.TaskScopeModeWrite
				code = fmt.Sprintf(`import os,requests; assert requests.get(%q, headers={"Authorization":"Bearer "+os.environ["WORKER_TOKEN"]}).status_code == 200; print("worker-ready")`, target)
			}
			var prompt, description string
			var managementCount int
			var workerResult bool
			script.Steps = []wiring.CitableStep{
				{Tool: "python", Args: map[string]any{"code": code}, Text: func(req modelcall.CompletionRequest) string {
					prompt = req.SystemPrompt()
					for _, meta := range req.Tools {
						switch meta.Name {
						case "python":
							description = meta.Description
						case "secret_generate", "secret_list", "secret_revoke":
							managementCount++
						}
					}
					return ""
				}},
				{Text: func(req modelcall.CompletionRequest) string {
					for _, msg := range req.Messages {
						if msg.ToolResult != nil && strings.Contains(msg.ToolResult.Content, "worker-ready") {
							workerResult = true
						}
					}
					return "Done."
				}},
			}
			task := wire.WorkerTask{ParentSessionID: parent.ID, Prompt: "Check the service.", Brief: "fixture", AgentType: agent, Scope: &wire.TaskScope{Mode: mode, Paths: []string{"."}}}
			testutil.FailErr(t, "set task defaults", worker.ApplyEnqueueDefaults(&task, project.ProjectScope{ProjectID: parent.ProjectID, WorkspacePath: dir}, worker.DefaultWorkersConfig()))
			id, err := h.Workers.Queue.Enqueue(t.Context(), task)
			testutil.FailErr(t, "enqueue worker", err)
			claimed, err := h.Workers.Queue.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: parent.ProjectID, ExecutionTarget: wire.ExecutionTargetLocal, ClaimedBy: "worker-guidance"})
			testutil.FailErr(t, "claim worker", err)
			if claimed == nil || claimed.ID != id {
				t.Fatal("worker was not claimed")
			}
			_, err = wiring.WiringWorkerExecutor(h).Execute(t.Context(), *claimed, worker.RunContextForTask(*claimed, dir))
			testutil.FailErr(t, "execute worker", err)
			if description == "" || prompt == "" || managementCount != 0 || !workerResult {
				t.Fatalf("issued Python description=%t prompt=%t management tools=%d completed Python=%t", description != "", prompt != "", managementCount, workerResult)
			}
			seen := received()
			if (writable && (len(seen) != 1 || seen[0] != "Bearer "+sinkSentinel)) || (!writable && len(seen) != 0) {
				t.Fatal("worker recipient authentication differed from its profile")
			}
			t.Logf("worker=%s assembled prompt bytes=%d; issued python description=%s; management tools=%d; authenticated requests=%d", agent, len(prompt), description, managementCount, len(seen))
		})
	}
}
