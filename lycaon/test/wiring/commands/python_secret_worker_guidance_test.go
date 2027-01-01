package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/decide/decidetest"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/worker"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonSecretWorkerUsesExistingReferenceWithoutManagementTools(t *testing.T) {
	for _, row := range []struct {
		name, agent               string
		writable, pytest, subject bool
	}{
		{orchestration.ProfileImplementer, orchestration.ProfileImplementer, true, false, false},
		{orchestration.ProfileCodeReviewer, orchestration.ProfileCodeReviewer, false, false, false},
		// The task tool requires write scope for new implementers. A stored
		// read job still runs with its recorded scope when the queue claims it.
		{"implementer-recorded-read-scope", orchestration.ProfileImplementer, false, false, false},
		{"implementer-pytest", orchestration.ProfileImplementer, true, true, false},
		{"implementer-recorded-read-scope-pytest", orchestration.ProfileImplementer, false, true, false},
		{"code-reviewer-claimed-subject", orchestration.ProfileCodeReviewer, false, false, true},
	} {
		t.Run(row.name, func(t *testing.T) {
			agent, writable := row.agent, row.writable
			script := &wiring.CitableScriptLLM{}
			h := wiring.BuildForTest(t, wiring.WithLLMClient(script), wiring.WithoutCoordinatorLoop(), wiring.WithDecider(&decidetest.Fake{}))
			dir := t.TempDir()
			wiring.WriteTestProjectApprovalsAllowWrite(t, dir)
			parent, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, dir)
			testutil.FailErr(t, "create worker parent", err)
			run := &secretSinkRun{h: h, session: parent.ID, dir: dir, script: script}
			requirePythonHTTPRuntime(t, run)
			_, err = putPythonVariable(t, run, parent, "worker token", "WORKER_TOKEN", secretcap.ScopeChat)
			testutil.FailErr(t, "create parent credential", err)
			target, received := startSecretUseRecorder(t, run)
			code := fmt.Sprintf(`import os,requests; assert requests.get(%q, headers={"Authorization":"Bearer "+os.environ["WORKER_TOKEN"]}).status_code == 200; print("worker-ready")`, target)
			requestStep := wiring.CitableStep{Tool: "python", Args: map[string]any{"code": code}}
			if row.pytest {
				run.seed(t, "test_worker.py", "def test_worker():\n    "+code+"\n")
				requestStep = wiring.CitableStep{Command: "pytest -q -s test_worker.py"}
			}
			var id string
			if row.subject {
				id = enqueuePythonSubjectReviewer(t, run, parent)
			} else {
				mode := wire.TaskScopeModeRead
				if writable {
					mode = wire.TaskScopeModeWrite
				}
				task := wire.WorkerTask{ParentSessionID: parent.ID, Prompt: "Check the service.", Brief: "fixture", AgentType: agent, Scope: &wire.TaskScope{Mode: mode, Paths: []string{"."}}}
				testutil.FailErr(t, "set task defaults", worker.ApplyEnqueueDefaults(&task, project.ProjectScope{ProjectID: parent.ProjectID, WorkspacePath: dir}, worker.DefaultWorkersConfig()))
				id, err = h.Workers.Queue.Enqueue(t.Context(), task)
				testutil.FailErr(t, "enqueue worker", err)
			}

			jobCtx := workercontext.WithJob(t.Context(), id)
			workspaces := h.Sessions.Manager.Workers.Workspaces
			preview := &wire.Session{ParentSessionID: parent.ID}
			job, err := workspaces.PromptJob(jobCtx, preview)
			testutil.FailErr(t, "observe worker before claim", err)
			_, preclaim := workerworkspace.PromptSource(preview, job)
			if !preclaim.Worker || preclaim.OnBranch || preclaim.ReadOnly == writable {
				t.Fatalf("source before branch claim = %+v", preclaim)
			}
			claimed, err := h.Workers.Queue.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: parent.ProjectID, ExecutionTarget: wire.ExecutionTargetLocal, ClaimedBy: "worker-guidance"})
			testutil.FailErr(t, "claim worker", err)
			if claimed == nil || claimed.ID != id {
				t.Fatal("worker was not claimed")
			}
			var calls []workerPythonCall
			observeWorkerPython(t, h, "python", &calls)
			if row.pytest {
				observeWorkerPython(t, h, "command", &calls)
			}
			var prompt, description string
			var readerSource toolcontract.PythonSource
			var managementCount int
			script.Steps = append(script.Steps,
				wiring.CitableStep{Tool: "python", Args: map[string]any{"module": "portablepython.help", "args": []any{"requests"}}, Text: func(req modelcall.CompletionRequest) string {
					sess, err := h.Store.Sessions.Get(jobCtx, req.Debug.SessionID)
					testutil.FailErr(t, "read worker prompt session", err)
					obs, err := h.Sessions.Manager.ReaderFacts.Observe(jobCtx, sess, req.Debug.ProfileID)
					testutil.FailErr(t, "observe worker reader facts", err)
					readerSource = obs.PythonSource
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
				requestStep,
				wiring.CitableStep{Text: func(modelcall.CompletionRequest) string { return "Done." }},
			)
			_, err = wiring.WiringWorkerExecutor(h).Execute(t.Context(), *claimed, worker.RunContextForTask(*claimed, dir))
			testutil.FailErr(t, "execute worker", err)
			secretClause := configuredPythonClause(t, toolschema.PythonSecretClause)
			if description == "" || prompt == "" || managementCount != 0 {
				t.Fatalf("issued Python description=%t prompt=%t management tools=%d", description != "", prompt != "", managementCount)
			}
			if strings.Contains(description, secretClause) != writable {
				t.Fatalf("worker python schema clause=%t differs from writable authority=%t", strings.Contains(description, secretClause), writable)
			}
			if strings.Contains(description, configuredPythonClause(t, toolschema.MutationClause)) != writable {
				t.Fatalf("worker python write clause differs from writable authority=%t", writable)
			}
			if len(calls) != 2 {
				t.Fatalf("Python calls = %d, want help and one request", len(calls))
			}
			help, request := calls[0], calls[1]
			if !readerSource.Worker || readerSource.ReadOnly == writable || readerSource.OnBranch != (writable || row.subject) ||
				help.source != readerSource || request.source != readerSource {
				t.Fatalf("worker sources differ: reader=%+v help=%+v request=%+v", readerSource, help.source, request.source)
			}
			if help.exitCode != 0 || !strings.Contains(help.stdout, "With stream=True") || strings.Contains(help.stdout, "References resolve in header values") != writable {
				t.Fatal("worker requests help differs from the claimed authority")
			}
			if writable {
				completed := strings.TrimSpace(request.stdout) == "worker-ready"
				if row.pytest {
					completed = strings.Contains(request.stdout, "worker-ready") && strings.Contains(request.stdout, "1 passed")
				}
				if request.exitCode != 0 || request.stopCode != "" || !completed {
					t.Fatal("writable worker request did not complete")
				}
			} else if request.stopCode != "COMMAND_EFFECT_NOT_ALLOWED" || strings.Contains(request.stdout, "worker-ready") {
				t.Fatalf("read-scoped worker request stop = %q", request.stopCode)
			}
			t.Logf("worker source before branch claim=%+v; first reader=%+v; help and request=%+v; request stop=%q", preclaim, readerSource, request.source, request.stopCode)
			seen := received()
			if (writable && (len(seen) != 1 || seen[0] != "Bearer "+sinkSentinel)) || (!writable && len(seen) != 0) {
				t.Fatal("worker recipient authentication differed from its profile")
			}
			t.Logf("worker=%s assembled prompt bytes=%d; issued python description=%s; management tools=%d; authenticated requests=%d", agent, len(prompt), description, managementCount, len(seen))
		})
	}
}

type workerPythonCall struct {
	source   toolcontract.PythonSource
	exitCode int
	stdout   string
	stopCode string
}

// Observe the claimed context at dispatch and preserve the installed handler.
func observeWorkerPython(t *testing.T, h *wiring.Harness, tool string, calls *[]workerPythonCall) {
	t.Helper()
	def, ok := h.ToolRegistry.Definition(tool)
	if !ok {
		t.Fatalf("%s handler missing", tool)
	}
	run := def.Handler
	def.Handler = func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		raw, err := run(ctx, args, tc)
		if err != nil {
			return raw, err
		}
		call := workerPythonCall{source: toolcontract.PythonSource{Worker: tc.Identity.WorkerJobID != "", OnBranch: tc.Source.WorkerBranchRoot != "", ReadOnly: tc.Source.ReadOnly}}
		if tool == "command" {
			outcome := h.SettledCommandOutcome(t, tc.Identity.SessionID, raw)
			call.exitCode, call.stdout, call.stopCode = outcome.Status, outcome.Stdout, outcome.StopCode
		} else {
			var result portablepython.ToolResponse
			testutil.FailErr(t, "decode worker Python response", json.Unmarshal([]byte(raw), &result))
			call.exitCode, call.stdout = result.ExitCode, result.Stdout
			if result.Stop != nil {
				call.stopCode = result.Stop.Code.String()
			}
		}
		*calls = append(*calls, call)
		return raw, nil
	}
	testutil.FailErr(t, "observe worker Python dispatch", h.ToolRegistry.RegisterDefinition(def))
}
