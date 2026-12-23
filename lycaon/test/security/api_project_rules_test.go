package security

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/pythoncatalog"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/worker"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestProjectRuleBlocksToolInProductionWiring(t *testing.T) {
	const seedBody = "alpha-sentinel-42\n"

	type turnOutcome struct {
		h           *wiring.Harness
		jobID       string
		childID     string
		readResult  *wire.ToolResult
		writeResult *wire.ToolResult
		mkdirResult *wire.ToolResult
		copyResult  *wire.ToolResult
		downloads   *wire.ToolResult
		projectDir  string
	}
	// effectiveWorkerRoot resolves the worker's current root from the queued job.
	// ApplyEnqueueDefaults binds WorkspacePath to the project root, and EnsureBranch
	// lazily allocates WorkspaceRoot on the first admitted mutation. Failing if the
	// job or binding is missing prevents silently falling back to the parent path.
	effectiveWorkerRoot := func(t *testing.T, got turnOutcome) string {
		t.Helper()
		stored, ok := got.h.Workers.Queue.Get(got.jobID)
		if !ok {
			t.Fatalf("worker job %q missing from queue", got.jobID)
		}
		if stored.ChildSessionID != got.childID {
			t.Fatalf("worker job %q child_session_id = %q, want %q", got.jobID, stored.ChildSessionID, got.childID)
		}
		if stored.WorkspaceRoot != "" {
			return stored.WorkspaceRoot
		}
		if stored.WorkspacePath != "" {
			return stored.WorkspacePath
		}
		t.Fatalf("worker job %q has neither WorkspaceRoot nor WorkspacePath", got.jobID)
		return ""
	}
	runTurn := func(t *testing.T, rulesYAML string) turnOutcome {
		t.Helper()
		mock := newScriptedLLM().on("project_rule_write",
			toolStep("", call("read-allowed", "command", map[string]any{"command": "cat seed.txt"})),
			toolStep("", call("write-attempt", "command", map[string]any{"command": "printf x > out.txt"})),
			toolStep("", call("mkdir-attempt", "command", map[string]any{"command": "mkdir made_dir"})),
			// The native form has no -L, so the installed cp runs in its place.
			toolStep("", call("installed-attempt", "command", map[string]any{"command": "cp -L seed.txt copied.txt"})),
			toolStep("", call("download-attempt", "capture_page", map[string]any{"project_dir": ".", "download_dir": "."})),
			textStep("Turn finished."),
		)
		recording := llmtest.NewRecordingClient(mock)
		// Nobody is asked, so the project rule alone decides.
		configtest.Overlay(t, map[config.Rel]string{config.SecurityApprovals: "never_ask: true\nrules: []\n"})
		h := wiring.BuildForTest(t, wiring.WithLLMClient(recording))
		srv := h.Server
		projectDir := t.TempDir()
		testutil.FailErr(t, "write seed file", os.WriteFile(filepath.Join(projectDir, "seed.txt"), []byte(seedBody), 0o644))
		if strings.TrimSpace(rulesYAML) != "" {
			rulesDir := filepath.Join(projectDir, settingsoverlay.DirName(), "rules")
			testutil.FailErr(t, "create rules directory", os.MkdirAll(rulesDir, 0o755))
			testutil.FailErr(t, "write project rules", os.WriteFile(filepath.Join(rulesDir, "rules.yaml"), []byte(rulesYAML), 0o644))
		}

		openBody := `{"roots":[{"path":"` + projectDir + `"}]}`
		req := AuthedRequest(t, http.MethodPost, "/v1/projects", strings.NewReader(openBody))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code != http.StatusCreated {
			t.Fatalf("create status = %d body = %s", w.Code, w.Body.String())
		}
		var p wire.Project
		testutil.FailErr(t, "unmarshal JSON document", json.Unmarshal(w.Body.Bytes(), &p))

		ctx := context.Background()
		parent := CreateSessionForProjectHTTP(t, srv, p.ID, wire.SessionPostureBuild)
		// Effective root establishment: projectDir is a non-git temporary root,
		// so ApplyEnqueueDefaults + SpawnChild bind the write-scoped implementer
		// directly to child.WorkspacePath (never silently falling back to projectDir
		// if the worker job or child workspace binding is missing).
		task := wire.WorkerTask{
			ParentSessionID: parent.ID,
			AgentType:       "implementer",
			Prompt:          "attempt project write",
			Brief:           "fixture",
			Status:          wire.WorkerStatusPending,
			SpawnReason:     wire.SpawnReasonHumanRequest,
			Scope:           &wire.TaskScope{Mode: wire.TaskScopeModeWrite},
		}
		testutil.FailErr(t, "enqueue defaults", worker.ApplyEnqueueDefaults(&task,
			project.ProjectScope{ProjectID: p.ID, WorkspacePath: projectDir}, worker.DefaultWorkersConfig()))
		jobID, err := h.Workers.Queue.Enqueue(ctx, task)
		testutil.FailErr(t, "enqueue worker job", err)
		if strings.TrimSpace(jobID) == "" {
			t.Fatal("enqueued worker job has empty ID")
		}
		child, err := h.Sessions.Manager.Workers.SpawnChild(ctx, parent.ID, wire.SpawnChildRequest{
			AgentType:   "implementer",
			Prompt:      "attempt project write",
			WorkerJobID: jobID,
		})
		testutil.FailErr(t, "spawn implementer", err)
		if strings.TrimSpace(child.WorkspacePath) == "" {
			t.Fatal("spawned worker child has no workspace path; refusing to fall back to parent")
		}
		testutil.FailErr(t, "link child", h.Workers.Queue.SetChildSessionID(ctx, jobID, child.ID))
		workerCtx := workercontext.WithJob(ctx, jobID)
		if _, err := h.Sessions.Manager.Submissions.Prompt(workerCtx, child.ID, "[[scn:project_rule_write]] attempt project write"); err != nil {
			testutil.FailErr(t, "prompt turn", err)
		}
		messages, err := h.Sessions.Manager.Runner.Transcript.GetMessages(t.Context(), child.ID)
		testutil.FailErr(t, "read transcript", err)
		out := turnOutcome{
			h:          h,
			jobID:      jobID,
			childID:    child.ID,
			projectDir: projectDir,
		}
		for _, message := range messages {
			if message.ToolResult == nil {
				continue
			}
			switch message.ToolResult.ToolCallID {
			case "read-allowed":
				out.readResult = message.ToolResult
			case "write-attempt":
				out.writeResult = message.ToolResult
			case "mkdir-attempt":
				out.mkdirResult = message.ToolResult
			case "installed-attempt":
				out.copyResult = message.ToolResult
			case "download-attempt":
				out.downloads = message.ToolResult
			}
		}
		return out
	}

	assertPositiveRead := func(t *testing.T, got turnOutcome) {
		t.Helper()
		res := got.readResult
		if res == nil || res.Tool != "command" || res.Outcome != wire.ToolResultOutcomeCompleted {
			t.Fatalf("positive read result = %+v, want completed command", res)
		}
		outcome := got.h.SettledCommandOutcome(t, got.childID, res.Content)
		if outcome.State != wire.CommandProgramStateCompleted || outcome.Status != 0 {
			t.Fatalf("positive read settled outcome = %+v, want completed status 0", outcome)
		}
		if outcome.Stdout != seedBody {
			t.Fatalf("positive read stdout = %q, want exact seed bytes %q", outcome.Stdout, seedBody)
		}
	}

	t.Run("control_without_rule_writes_worker_scope", func(t *testing.T) {
		got := runTurn(t, "")
		assertPositiveRead(t, got)
		if got.writeResult == nil || got.writeResult.Tool != "command" || got.writeResult.Outcome != wire.ToolResultOutcomeCompleted {
			t.Fatalf("control write result = %+v, want completed command", got.writeResult)
		}
		writeOutcome := got.h.SettledCommandOutcome(t, got.childID, got.writeResult.Content)
		if writeOutcome.State != wire.CommandProgramStateCompleted || writeOutcome.Status != 0 {
			t.Fatalf("control write settled outcome = %+v, want completed status 0", writeOutcome)
		}
		raw, err := os.ReadFile(filepath.Join(effectiveWorkerRoot(t, got), "out.txt"))
		testutil.FailErr(t, "read control worker output", err)
		if string(raw) != "x" {
			t.Fatalf("control worker out.txt = %q, want %q", string(raw), "x")
		}
		if info, err := os.Stat(filepath.Join(effectiveWorkerRoot(t, got), "made_dir")); err != nil || !info.IsDir() {
			t.Fatalf("control worker directory = %v, %v", info, err)
		}
		if raw, err := os.ReadFile(filepath.Join(effectiveWorkerRoot(t, got), "copied.txt")); err != nil || string(raw) != seedBody {
			t.Fatalf("control installed copy = %q, %v; result %+v", raw, err, got.copyResult)
		}
	})

	t.Run("undeclared_rule_code_normalizes_to_approval_rule_denied", func(t *testing.T) {
		got := runTurn(t, `
rules:
  - when: tool_is_write
    code: PROJECT_DENY_WRITE
    message: blocked
`)
		assertPositiveRead(t, got)
		res := got.writeResult
		if res == nil || res.Tool != "command" || res.Outcome != wire.ToolResultOutcomeRejected ||
			!slices.Contains(res.Codes, policycode.ApprovalRuleDenied.String()) ||
			slices.Contains(res.Codes, "PROJECT_DENY_WRITE") ||
			slices.Contains(res.Codes, policycode.WriteScopeDenied.String()) {
			t.Fatalf("undeclared project-rule write result = %+v, want ApprovalRuleDenied only", res)
		}
		if made := got.mkdirResult; made == nil || made.Outcome != wire.ToolResultOutcomeRejected ||
			!slices.Contains(made.Codes, policycode.ApprovalRuleDenied.String()) {
			t.Fatalf("directory creation under a write rule = %+v, want ApprovalRuleDenied", made)
		}
		if copied := got.copyResult; copied == nil || copied.Outcome != wire.ToolResultOutcomeRejected ||
			!slices.Contains(copied.Codes, policycode.ApprovalRuleDenied.String()) {
			t.Fatalf("installed copy under a write rule = %+v, want ApprovalRuleDenied", copied)
		}
		if saved := got.downloads; saved == nil || saved.Tool != "capture_page" || saved.Outcome != wire.ToolResultOutcomeRejected ||
			!slices.Contains(saved.Codes, policycode.ApprovalRuleDenied.String()) {
			t.Fatalf("download under a write rule = %+v, want ApprovalRuleDenied", saved)
		}
		for _, dir := range []string{effectiveWorkerRoot(t, got), got.projectDir} {
			for _, name := range []string{"out.txt", "made_dir", "copied.txt"} {
				if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
					t.Fatalf("denied change reached %s in %s: %v", name, dir, err)
				}
			}
		}
	})

	t.Run("registered_rule_code_preserves_exact_identity", func(t *testing.T) {
		got := runTurn(t, `
rules:
  - when: tool_is_write
    code: WRITE_SCOPE_DENIED
    message: blocked by registered code
`)
		assertPositiveRead(t, got)
		res := got.writeResult
		if res == nil || res.Tool != "command" || res.Outcome != wire.ToolResultOutcomeRejected ||
			!slices.Contains(res.Codes, policycode.WriteScopeDenied.String()) ||
			slices.Contains(res.Codes, policycode.ApprovalRuleDenied.String()) {
			t.Fatalf("registered project-rule write result = %+v, want WriteScopeDenied (not ApprovalRuleDenied)", res)
		}
		for _, dir := range []string{effectiveWorkerRoot(t, got), got.projectDir} {
			for _, name := range []string{"out.txt", "made_dir", "copied.txt"} {
				if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
					t.Fatalf("denied change reached %s in %s: %v", name, dir, err)
				}
			}
		}
	})
}

// TestProjectRuleBlocksPytestMutationModeInProductionWiring verifies the
// embedded Python production route through the effective portablePythonRunner:
//  1. Under when: tool_is_write, `command` running `pytest -q` (mutation-bound)
//     is denied with APPROVAL_RULE_DENIED before invoking the runner, leaving the
//     target path absent in both parent and worker effective roots.
//  2. Under the exact same rule, `command` running `markdown-it note.txt`
//     (read-only embedded Python via ExecuteCommand) executes through the
//     effective runner and returns the exact seeded bytes.
//  3. Control: removing the rule proves `pytest -q` reaches the effective
//     runner via ExecuteCommand and commits the exact bytes to the spaced path.
func TestProjectRuleBlocksPytestMutationModeInProductionWiring(t *testing.T) {
	const (
		readSentinel = "embedded-python-read-sentinel\n"
		spacedFile   = " lead.txt"
	)
	mock := newScriptedLLM().
		on("project_rule_pytest_denied",
			toolStep("", call("pytest-denied", "command", map[string]any{"command": "pytest -q"})),
			textStep("The project rule blocked pytest mutation mode."),
		).
		on("project_rule_embedded_read_allowed",
			toolStep("", call("embedded-read-ok", "command", map[string]any{"command": "markdown-it note.txt"})),
			textStep("Embedded read completed."),
		).
		on("project_rule_pytest_control",
			toolStep("", call("pytest-control", "command", map[string]any{"command": "pytest -q"})),
			textStep("Control pytest write completed."),
		)
	recording := llmtest.NewRecordingClient(mock)
	// Nobody is asked, so the project rule alone decides.
	configtest.Overlay(t, map[config.Rel]string{config.SecurityApprovals: "never_ask: true\nrules: []\n"})
	h := wiring.BuildForTest(t, wiring.WithLLMClient(recording))
	cliImageDir := t.TempDir()
	distRel := "packages/testcli.dist-info"
	testutil.FailErr(t, "create cli dist-info", os.MkdirAll(filepath.Join(cliImageDir, distRel), 0o700))
	testutil.FailErr(t, "write cli entry_points", os.WriteFile(
		filepath.Join(cliImageDir, distRel, "entry_points.txt"),
		[]byte("[console_scripts]\npytest = pytest:console_main\nmarkdown-it = markdown_it.cli.parse:main\n"),
		0o600,
	))
	var runnerCalls atomic.Int32
	h.Commands.SetPortablePython(deterministicPythonService(t, deterministicPythonRuntime{
		calls:         &runnerCalls,
		cliWriteFile:  spacedFile,
		cliWriteBytes: "pytest-written\n",
	}, cliImageDir, pythoncatalog.ImageManifest{
		PackagesRoot: "packages",
		Distributions: []pythoncatalog.DistributionRecord{{
			DistInfoPath:   distRel,
			ConsoleScripts: []string{"pytest", "markdown-it"},
		}},
	}))
	srv := h.Server
	projectDir := t.TempDir()
	testutil.FailErr(t, "seed note", os.WriteFile(filepath.Join(projectDir, "note.txt"), []byte(readSentinel), 0o644))
	rulesDir := filepath.Join(projectDir, settingsoverlay.DirName(), "rules")
	rulesFile := filepath.Join(rulesDir, "rules.yaml")
	testutil.FailErr(t, "create rules directory", os.MkdirAll(rulesDir, 0o755))
	testutil.FailErr(t, "write project rules", os.WriteFile(rulesFile, []byte(`
rules:
  - when: tool_is_write
    code: PROJECT_DENY_WRITE
    message: blocked
`), 0o644))

	openBody := `{"roots":[{"path":"` + projectDir + `"}]}`
	req := AuthedRequest(t, http.MethodPost, "/v1/projects", strings.NewReader(openBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d body = %s", w.Code, w.Body.String())
	}
	var p wire.Project
	testutil.FailErr(t, "unmarshal JSON document", json.Unmarshal(w.Body.Bytes(), &p))

	ctx := context.Background()
	parent := CreateSessionForProjectHTTP(t, srv, p.ID, wire.SessionPostureBuild)
	task := wire.WorkerTask{
		ParentSessionID: parent.ID,
		AgentType:       "implementer",
		Prompt:          "run pytest",
		Brief:           "fixture",
		Status:          wire.WorkerStatusPending,
		SpawnReason:     wire.SpawnReasonHumanRequest,
		Scope:           &wire.TaskScope{Mode: wire.TaskScopeModeWrite},
	}
	testutil.FailErr(t, "enqueue defaults", worker.ApplyEnqueueDefaults(&task,
		project.ProjectScope{ProjectID: p.ID, WorkspacePath: projectDir}, worker.DefaultWorkersConfig()))
	jobID, err := h.Workers.Queue.Enqueue(ctx, task)
	testutil.FailErr(t, "enqueue worker job", err)
	child, err := h.Sessions.Manager.Workers.SpawnChild(ctx, parent.ID, wire.SpawnChildRequest{
		AgentType:   "implementer",
		Prompt:      "run pytest",
		WorkerJobID: jobID,
	})
	testutil.FailErr(t, "spawn implementer", err)
	testutil.FailErr(t, "link child", h.Workers.Queue.SetChildSessionID(ctx, jobID, child.ID))
	workerCtx := workercontext.WithJob(ctx, jobID)

	// 1. Embedded pytest denied BEFORE invoking effective runner; target absent on disk.
	_, err = h.Sessions.Manager.Submissions.Prompt(workerCtx, child.ID, "[[scn:project_rule_pytest_denied]] run pytest")
	testutil.FailErr(t, "prompt pytest denied", err)
	messages, err := h.Sessions.Manager.Runner.Transcript.GetMessages(t.Context(), child.ID)
	testutil.FailErr(t, "read messages", err)
	deniedMsg := findToolCallMessage(t, messages, "pytest-denied")
	if r := deniedMsg.ToolResult; r.Tool != "command" || r.Outcome != wire.ToolResultOutcomeRejected || !slices.Equal(r.Codes, []string{policycode.ApprovalRuleDenied.String()}) {
		t.Fatalf("pytest mutation-mode result = %+v, want exact code [APPROVAL_RULE_DENIED]", r)
	}
	if got := runnerCalls.Load(); got != 0 {
		t.Fatalf("denied pytest invoked embedded runner %d times, want 0", got)
	}
	assertPathAbsent(t, "denied pytest write in project dir", filepath.Join(projectDir, spacedFile))
	assertPathAbsent(t, "denied pytest write in worker scope", filepath.Join(effectiveWorkerRoot(t, h, jobID, child.ID), spacedFile))

	// 2. Embedded read-only Python (markdown-it) under the exact same rule runs through
	// the effective runner and returns the exact seeded bytes.
	_, err = h.Sessions.Manager.Submissions.Prompt(workerCtx, child.ID, "[[scn:project_rule_embedded_read_allowed]] read note via markdown-it")
	testutil.FailErr(t, "prompt embedded read allowed", err)
	messages, err = h.Sessions.Manager.Runner.Transcript.GetMessages(t.Context(), child.ID)
	testutil.FailErr(t, "read messages", err)
	readMsg := findToolCallMessage(t, messages, "embedded-read-ok")
	if r := readMsg.ToolResult; r.Tool != "command" || r.Outcome != wire.ToolResultOutcomeCompleted || len(r.Codes) != 0 {
		t.Fatalf("embedded read-only python under same rule failed = %+v", r)
	}
	readOutcome := h.SettledCommandOutcome(t, child.ID, readMsg.Content)
	if readOutcome.State != "completed" || readOutcome.Status != 0 || readOutcome.Stdout != readSentinel {
		t.Fatalf("embedded read-only python outcome = %+v, want state=completed status=0 stdout=%q", readOutcome, readSentinel)
	}
	if got := runnerCalls.Load(); got != 1 {
		t.Fatalf("embedded read invoked runner %d times, want 1", got)
	}

	// 3. Control: removing the rule proves the exact same `command` `pytest -q` reaches
	// the effective runner via ExecuteCommand and commits bytes to the worker's root.
	testutil.FailErr(t, "remove project rules for control", os.Remove(rulesFile))
	_, err = h.Sessions.Manager.Submissions.Prompt(workerCtx, child.ID, "[[scn:project_rule_pytest_control]] control pytest write")
	testutil.FailErr(t, "prompt control pytest", err)
	messages, err = h.Sessions.Manager.Runner.Transcript.GetMessages(t.Context(), child.ID)
	testutil.FailErr(t, "read control messages", err)
	controlMsg := findToolCallMessage(t, messages, "pytest-control")
	if r := controlMsg.ToolResult; r.Tool != "command" || r.Outcome != wire.ToolResultOutcomeCompleted || len(r.Codes) != 0 {
		t.Fatalf("control pytest without rule failed = %+v", r)
	}
	controlOutcome := h.SettledCommandOutcome(t, child.ID, controlMsg.Content)
	if controlOutcome.State != "completed" || controlOutcome.Status != 0 {
		t.Fatalf("control pytest outcome = %+v, want state=completed status=0", controlOutcome)
	}
	if got := runnerCalls.Load(); got != 2 {
		t.Fatalf("control pytest runner calls = %d, want 2", got)
	}
	got, err := os.ReadFile(filepath.Join(effectiveWorkerRoot(t, h, jobID, child.ID), spacedFile))
	testutil.FailErr(t, "read control pytest write in worker scope", err)
	if string(got) != "pytest-written\n" {
		t.Fatalf("control pytest write bytes = %q, want %q", string(got), "pytest-written\n")
	}
}

func deterministicPythonService(t *testing.T, rt pythonruntime.Runtime, imageDir string, catalog pythoncatalog.ImageManifest) *portablepython.Service {
	t.Helper()
	svc, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{
		ImageDir: imageDir,
		Prepared: &portablepython.PreparedRuntime{
			Runtime: rt, Image: &pythonruntime.ImageManifest{ImageID: "deterministic"}, Catalog: catalog,
		},
	})
	testutil.FailErr(t, "create deterministic Python service", err)
	return svc
}

type deterministicPythonRuntime struct {
	calls         *atomic.Int32
	cliWriteFile  string
	cliWriteBytes string
}

func (r deterministicPythonRuntime) Execute(ctx context.Context, inv pythonruntime.Invocation) (*pythonruntime.ExecutionResult, error) {
	if r.calls != nil {
		r.calls.Add(1)
	}
	res := &pythonruntime.ExecutionResult{
		ExecutionID: inv.ExecutionID,
		Backend:     pythonruntime.BackendWazeroInterpreter,
		EngineTag:   "deterministic-test",
	}
	writePath := ""
	writeData := "python-written\n"
	readPath := ""
	if inv.Mode == pythonruntime.ModeCLI {
		if inv.CLI == "pytest" {
			writePath = r.cliWriteFile
			if r.cliWriteBytes != "" {
				writeData = r.cliWriteBytes
			}
		} else if len(inv.Args) > 0 {
			readPath = inv.Args[0]
		}
	} else if target := strings.TrimPrefix(inv.Code, "write:"); target != inv.Code {
		writePath = target
	} else {
		readPath = strings.TrimPrefix(inv.Code, "read:")
	}
	if writePath != "" {
		f, errno := inv.Workspace.Open(ctx, pythonruntime.OpenRequest{
			Path:  path.Join(inv.CWD, writePath),
			Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
			Mode:  0o644,
		})
		if errno != pythonruntime.ErrnoSuccess {
			res.ExitCode = 1
			if inv.StopLatch != nil && inv.StopLatch.Stopped() {
				res.Stop = inv.StopLatch.Stop()
			}
			settled, _ := inv.Workspace.Settle(ctx, false)
			res.Settlement = settled
			return res, nil
		}
		_, _ = f.Write([]byte(writeData))
		_ = f.Close()
		settled, settleErr := inv.Workspace.Settle(ctx, true)
		res.Settlement = settled
		if settleErr != nil {
			res.ExitCode = 1
			if inv.StopLatch != nil && inv.StopLatch.Stopped() {
				res.Stop = inv.StopLatch.Stop()
			}
			return res, nil
		}
		res.CleanCompletion = true
		return res, nil
	}
	f, errno := inv.Workspace.Open(ctx, pythonruntime.OpenRequest{
		Path:  path.Join(inv.CWD, readPath),
		Flags: pythonruntime.OpenRead,
	})
	if errno != pythonruntime.ErrnoSuccess {
		res.ExitCode = 1
		if inv.StopLatch != nil && inv.StopLatch.Stopped() {
			res.Stop = inv.StopLatch.Stop()
		}
		settled, _ := inv.Workspace.Settle(ctx, false)
		res.Settlement = settled
		return res, nil
	}
	buf := make([]byte, 256)
	n, _ := f.Read(buf)
	_ = f.Close()
	if inv.Stdout != nil {
		_, _ = inv.Stdout.Write(buf[:n])
	}
	settled, _ := inv.Workspace.Settle(ctx, true)
	res.Settlement = settled
	res.CleanCompletion = true
	return res, nil
}

func (deterministicPythonRuntime) Info() pythonruntime.RuntimeInfo {
	return pythonruntime.RuntimeInfo{Backend: pythonruntime.BackendWazeroInterpreter}
}
func (deterministicPythonRuntime) Manifest() *pythonruntime.ImageManifest        { return nil }
func (deterministicPythonRuntime) ImportAudit() *pythonruntime.ImportAuditReport { return nil }
func (deterministicPythonRuntime) Close(context.Context) error                   { return nil }

// TestProjectRuleBlocksDirectPythonWriteInProductionWiring proves end-to-end
// through real production wiring (HTTP project open -> toolpolicy.Engine ->
// promptloop EvaluateEffectRules -> toolhost portablePythonRunner ->
// AdmissionObserver -> buildPythonSessionPolicy -> PythonMutationDoor) that:
//  1. A direct python workspace write (including a legal filename with leading
//     space) is denied with APPROVAL_RULE_DENIED before any commit.
//  2. A direct python workspace read under the same rule succeeds with exact bytes.
//  3. Removing the project rule proves the exact write path is otherwise viable.
func TestProjectRuleBlocksDirectPythonWriteInProductionWiring(t *testing.T) {
	const (
		readSentinel = "python-read-sentinel\n"
		spacedFile   = " lead.txt"
	)
	mock := newScriptedLLM().
		on("py_write_denied",
			toolStep("", call("py-write-denied", "python", map[string]any{"code": "write:" + spacedFile})),
			textStep("Project rule blocked python write."),
		).
		on("py_read_allowed",
			toolStep("", call("py-read-allowed", "python", map[string]any{"code": "read:existing.txt"})),
			textStep("Python read completed."),
		).
		on("py_write_control",
			toolStep("", call("py-write-control", "python", map[string]any{"code": "write:" + spacedFile})),
			textStep("Python control write completed."),
		)
	recording := llmtest.NewRecordingClient(mock)
	h := wiring.BuildForTest(t, wiring.WithLLMClient(recording))
	h.Commands.SetPortablePython(deterministicPythonService(t, deterministicPythonRuntime{}, "", pythoncatalog.ImageManifest{}))
	srv := h.Server

	projectDir := t.TempDir()
	testutil.FailErr(t, "seed existing file", os.WriteFile(filepath.Join(projectDir, "existing.txt"), []byte(readSentinel), 0o644))
	rulesDir := filepath.Join(projectDir, settingsoverlay.DirName(), "rules")
	rulesFile := filepath.Join(rulesDir, "rules.yaml")
	testutil.FailErr(t, "create rules directory", os.MkdirAll(rulesDir, 0o755))
	testutil.FailErr(t, "write project rules", os.WriteFile(rulesFile, []byte(`
rules:
  - when: tool_is_write
    code: PROJECT_DENY_WRITE
    message: blocked
`), 0o644))

	openBody := `{"roots":[{"path":"` + projectDir + `"}]}`
	req := AuthedRequest(t, http.MethodPost, "/v1/projects", strings.NewReader(openBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d body = %s", w.Code, w.Body.String())
	}
	var p wire.Project
	testutil.FailErr(t, "unmarshal project", json.Unmarshal(w.Body.Bytes(), &p))

	ctx := context.Background()
	parent := CreateSessionForProjectHTTP(t, srv, p.ID, wire.SessionPostureBuild)
	task := wire.WorkerTask{
		ParentSessionID: parent.ID,
		AgentType:       "implementer",
		Prompt:          "attempt python write",
		Brief:           "fixture",
		Status:          wire.WorkerStatusPending,
		SpawnReason:     wire.SpawnReasonHumanRequest,
		Scope:           &wire.TaskScope{Mode: wire.TaskScopeModeWrite},
	}
	testutil.FailErr(t, "enqueue defaults", worker.ApplyEnqueueDefaults(&task,
		project.ProjectScope{ProjectID: p.ID, WorkspacePath: projectDir}, worker.DefaultWorkersConfig()))
	jobID, err := h.Workers.Queue.Enqueue(ctx, task)
	testutil.FailErr(t, "enqueue worker job", err)
	child, err := h.Sessions.Manager.Workers.SpawnChild(ctx, parent.ID, wire.SpawnChildRequest{
		AgentType:   "implementer",
		Prompt:      "attempt python write",
		WorkerJobID: jobID,
	})
	testutil.FailErr(t, "spawn implementer", err)
	testutil.FailErr(t, "link child", h.Workers.Queue.SetChildSessionID(ctx, jobID, child.ID))
	workerCtx := workercontext.WithJob(ctx, jobID)

	// 1. Direct python write denied with APPROVAL_RULE_DENIED; file absent in parent & worker root.
	_, err = h.Sessions.Manager.Submissions.Prompt(workerCtx, child.ID, "[[scn:py_write_denied]] attempt python write")
	testutil.FailErr(t, "prompt denied python write", err)
	messages, err := h.Sessions.Manager.Runner.Transcript.GetMessages(t.Context(), child.ID)
	testutil.FailErr(t, "read denied python messages", err)
	deniedMsg := findToolCallMessage(t, messages, "py-write-denied")
	if r := deniedMsg.ToolResult; r.Tool != "python" || !slices.Contains(r.Codes, policycode.ApprovalRuleDenied.String()) {
		t.Fatalf("project-denied python write result = %+v, want code APPROVAL_RULE_DENIED", r)
	}
	assertPathAbsent(t, "denied python write in project dir", filepath.Join(projectDir, spacedFile))
	assertPathAbsent(t, "denied python write in worker scope", filepath.Join(effectiveWorkerRoot(t, h, jobID, child.ID), spacedFile))

	// 2. Direct python read under the exact same rule succeeds with exact seeded bytes.
	_, err = h.Sessions.Manager.Submissions.Prompt(workerCtx, child.ID, "[[scn:py_read_allowed]] read existing file")
	testutil.FailErr(t, "prompt allowed python read", err)
	messages, err = h.Sessions.Manager.Runner.Transcript.GetMessages(t.Context(), child.ID)
	testutil.FailErr(t, "read allowed python messages", err)
	readMsg := findToolCallMessage(t, messages, "py-read-allowed")
	if r := readMsg.ToolResult; r.Tool != "python" || r.Outcome != wire.ToolResultOutcomeCompleted || len(r.Codes) != 0 {
		t.Fatalf("allowed python read failed = %+v", r)
	}
	var pyReadResp portablepython.ToolResponse
	testutil.FailErr(t, "unmarshal python read response", json.Unmarshal([]byte(readMsg.Content), &pyReadResp))
	if !pyReadResp.CleanCompletion || pyReadResp.ExitCode != 0 || pyReadResp.Stdout != readSentinel {
		t.Fatalf("python read response = clean:%v exit:%d stdout:%q, want clean:true exit:0 stdout:%q",
			pyReadResp.CleanCompletion, pyReadResp.ExitCode, pyReadResp.Stdout, readSentinel)
	}

	// 3. Control: removing the rule proves direct python write to exact spaced path is viable.
	testutil.FailErr(t, "remove project rules for control", os.Remove(rulesFile))
	_, err = h.Sessions.Manager.Submissions.Prompt(workerCtx, child.ID, "[[scn:py_write_control]] control python write")
	testutil.FailErr(t, "prompt control python write", err)
	messages, err = h.Sessions.Manager.Runner.Transcript.GetMessages(t.Context(), child.ID)
	testutil.FailErr(t, "read control python messages", err)
	controlMsg := findToolCallMessage(t, messages, "py-write-control")
	if r := controlMsg.ToolResult; r.Tool != "python" || r.Outcome != wire.ToolResultOutcomeCompleted || len(r.Codes) != 0 {
		t.Fatalf("control python write failed = %+v", r)
	}
	got, err := os.ReadFile(filepath.Join(effectiveWorkerRoot(t, h, jobID, child.ID), spacedFile))
	testutil.FailErr(t, "read control python write in worker scope", err)
	if string(got) != "python-written\n" {
		t.Fatalf("control python write bytes = %q, want %q", string(got), "python-written\n")
	}
}

func TestSessionPreparationRejectsInvalidProjectRules(t *testing.T) {
	h := wiring.BuildForTest(t)
	srv := h.Server
	projectDir := t.TempDir()
	rulesDir := filepath.Join(projectDir, settingsoverlay.DirName(), "rules")
	if err := os.MkdirAll(rulesDir, 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	if err := os.WriteFile(filepath.Join(rulesDir, "bad.yaml"), []byte(`rules: [{`), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}

	openBody := `{"roots":[{"path":"` + projectDir + `"}]}`
	req := AuthedRequest(t, http.MethodPost, "/v1/projects", strings.NewReader(openBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d body = %s", w.Code, w.Body.String())
	}
	var p wire.Project
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
		testutil.FailErr(t, "unmarshal JSON document", err)
	}

	req = AuthedRequest(t, http.MethodPost, "/v1/sessions", strings.NewReader(`{"project_id":"`+p.ID+`","posture":"build"}`))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("create session status = %d body = %s", w.Code, w.Body.String())
	}
	var sess wire.Session
	testutil.FailErr(t, "decode preparing session", json.Unmarshal(w.Body.Bytes(), &sess))
	testutil.WaitFor(t, "session preparation rejects the invalid project rules", func() bool {
		req = AuthedRequest(t, http.MethodGet, "/v1/sessions/"+sess.ID, nil)
		w = httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("get preparing session status = %d body = %s", w.Code, w.Body.String())
		}
		testutil.FailErr(t, "decode prepared session", json.Unmarshal(w.Body.Bytes(), &sess))
		if sess.Status == wire.SessionStatusIdle {
			t.Fatal("invalid project rules were accepted during session preparation")
		}
		return sess.Status == wire.SessionStatusError
	})
}
func findToolCallMessage(t *testing.T, messages []wire.Message, callID string) wire.Message {
	t.Helper()
	for _, message := range messages {
		if result := message.ToolResult; result != nil && result.ToolCallID == callID {
			return message
		}
	}
	t.Fatalf("tool call %q has no tool result message", callID)
	return wire.Message{}
}

func assertPathAbsent(t *testing.T, label, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("%s unexpectedly exists at %s: %v", label, path, err)
	}
}

// effectiveWorkerRoot resolves the worker's current root from the queued job.
// ApplyEnqueueDefaults binds WorkspacePath to the project root, and EnsureBranch
// lazily allocates WorkspaceRoot on the first admitted mutation. Failing if the
// job or binding is missing prevents silently falling back to the parent path.
func effectiveWorkerRoot(t *testing.T, h *wiring.Harness, jobID, childID string) string {
	t.Helper()
	stored, ok := h.Workers.Queue.Get(jobID)
	if !ok {
		t.Fatalf("worker job %q missing from queue", jobID)
	}
	if stored.ChildSessionID != childID {
		t.Fatalf("worker job %q child_session_id = %q, want %q", jobID, stored.ChildSessionID, childID)
	}
	if stored.WorkspaceRoot != "" {
		return stored.WorkspaceRoot
	}
	if stored.WorkspacePath != "" {
		return stored.WorkspacePath
	}
	t.Fatalf("worker job %q has neither WorkspaceRoot nor WorkspacePath", jobID)
	return ""
}
