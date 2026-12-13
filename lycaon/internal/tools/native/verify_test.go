package native_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestVerifyRunsSelectedBashProgramWithOwnReceipt(t *testing.T) {
	f := programtest.New(t, programtest.Options{Tools: []string{"verify"}})
	tool := &native.VerifyTool{Programs: f.Runtime, DeclaredCommand: func(string) string { return "value=$(printf checked); printf '%s' \"$value\"" }}
	out := &tools.ToolInvocationOut{}
	f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = out }
	raw, err := f.Invoke(t, t.Context(), "verify", map[string]any{}, tool.Run)
	testutil.FailErr(t, "selected program", err)
	var result command.ProgramOutcome
	testutil.FailErr(t, "decode program", json.Unmarshal([]byte(raw), &result))
	if result.ResultVersion != 2 || result.Outcome != "passed" || result.Status != 0 || result.Stdout != "checked" || out.SourceRun == nil || !out.SourceRun.IsCheck || out.SourceRun.Verdict != api.SourceVerdictPassed {
		t.Fatalf("result=%s source=%+v", raw, out.SourceRun)
	}
	recovered, err := f.Runtime.ReceiptResult(t.Context(), f.Session, result.ProgramID)
	testutil.FailErr(t, "recover program result", err)
	var receipt command.ProgramOutcome
	testutil.FailErr(t, "decode recovery", json.Unmarshal([]byte(recovered), &receipt))
	if receipt.ResultVersion != 2 || receipt.Outcome != "" {
		t.Fatalf("recovery version or invented verdict: %s", recovered)
	}
	var name string
	testutil.FailErr(t, "parent tool identity", f.Database.QueryRowContext(t.Context(), "SELECT tool_name FROM invocation_receipts WHERE id = (SELECT parent_receipt_id FROM invocation_programs LIMIT 1)").Scan(&name))
	if name != "verify" {
		t.Fatalf("initiating tool=%q", name)
	}
}

func TestVerifyRejectsSubstituteBeforeProgramStarts(t *testing.T) {
	f := programtest.New(t, programtest.Options{Tools: []string{"verify"}})
	tool := &native.VerifyTool{Programs: f.Runtime, DeclaredCommand: func(string) string { return "true" }}
	_, err := f.Invoke(t, t.Context(), "verify", map[string]any{"command": "false"}, tool.Run)
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != "VERIFY_DECLARED_COMMAND_OVERRIDE" || len(f.Programs(t)) != 0 {
		t.Fatalf("programs=%v error=%v", f.Programs(t), err)
	}
}

func TestVerifyWithoutSelectedCheckNeedsSource(t *testing.T) {
	tool := &native.VerifyTool{}
	_, err := tool.Run(t.Context(), map[string]any{}, tools.ToolContext{})
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != "VERIFY_COMMAND_UNDECLARED" {
		t.Fatalf("error=%v", err)
	}
}

func TestVerifyExplicitSelectedBashSource(t *testing.T) {
	f := programtest.New(t, programtest.Options{Tools: []string{"verify"}})
	source := "value=$(printf checked); printf '%s' \"$value\""
	tool := &native.VerifyTool{Programs: f.Runtime, DeclaredCommand: func(string) string { return source }}
	raw, err := f.Invoke(t, t.Context(), "verify", map[string]any{"command": source}, tool.Run)
	testutil.FailErr(t, "selected Bash source", err)
	var result command.ProgramOutcome
	testutil.FailErr(t, "decode", json.Unmarshal([]byte(raw), &result))
	if result.Outcome != "passed" || result.Stdout != "checked" {
		t.Fatalf("result=%s", raw)
	}
}

func TestVerifyFailedProgramProducesFailedCheck(t *testing.T) {
	f := programtest.New(t, programtest.Options{Tools: []string{"verify"}})
	tool := &native.VerifyTool{Programs: f.Runtime}
	out := &tools.ToolInvocationOut{}
	f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = out }
	raw, err := f.Invoke(t, t.Context(), "verify", map[string]any{"command": "false"}, tool.Run)
	testutil.FailErr(t, "failed check execution", err)
	var result command.ProgramOutcome
	testutil.FailErr(t, "decode", json.Unmarshal([]byte(raw), &result))
	if result.Status != 1 || result.Outcome != "failed" || out.SourceRun == nil || out.SourceRun.Verdict != api.SourceVerdictFailed {
		t.Fatalf("result=%s source=%+v", raw, out.SourceRun)
	}
}

func TestVerifyRunningJobsHaveNoVerdict(t *testing.T) {
	f := programtest.New(t, programtest.Options{Tools: []string{"verify"}})
	out := &tools.ToolInvocationOut{}
	f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = out }
	raw, err := f.Invoke(t, t.Context(), "verify", map[string]any{"command": "sleep 5 &"}, (&native.VerifyTool{Programs: f.Runtime}).Run)
	testutil.FailErr(t, "start check job", err)
	var result command.ProgramOutcome
	testutil.FailErr(t, "decode", json.Unmarshal([]byte(raw), &result))
	if result.Outcome != "" || out.SourceRun != nil {
		t.Fatalf("unsettled check acquired verdict: %s %+v", raw, out.SourceRun)
	}
}

func TestVerifyRefusedProgramIsUnverifiable(t *testing.T) {
	f := programtest.New(t, programtest.Options{Tools: []string{"verify"}})
	f.Runtime.ExternalHidden = true
	out := &tools.ToolInvocationOut{}
	f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = out }
	raw, err := f.Invoke(t, t.Context(), "verify", map[string]any{"command": "external -- /bin/echo never"}, (&native.VerifyTool{Programs: f.Runtime}).Run)
	testutil.FailErr(t, "refused check", err)
	var result command.ProgramOutcome
	testutil.FailErr(t, "decode", json.Unmarshal([]byte(raw), &result))
	if result.Outcome != "unverifiable" || out.SourceRun == nil || out.SourceRun.Verdict != api.SourceVerdictUnverifiable {
		t.Fatalf("refused check: %s %+v", raw, out.SourceRun)
	}
}

func TestVerifyBindsEvidenceToSourceBeforeExecution(t *testing.T) {
	f := programtest.New(t, programtest.Options{Tools: []string{"verify"}})
	ledger := sourceledger.New(f.Database, t.TempDir(), sourceledger.Timing{})
	out := &tools.ToolInvocationOut{}
	f.Configure = func(tc *tools.ToolContext) {
		tc.Source.Observations = ledger.Inventory
		tc.Effects.Out = out
	}
	revision, root := sourceledger.VerificationState(t.Context(), ledger.Inventory, f.Dir)
	if revision == "" || root == "" {
		t.Fatal("fixture source identity unavailable")
	}
	_, err := f.Invoke(t, t.Context(), "verify", map[string]any{"command": "true"}, (&native.VerifyTool{Programs: f.Runtime}).Run)
	testutil.FailErr(t, "source-bound check", err)
	if out.SourceRun == nil || out.SourceRun.SourceRevision != revision || out.SourceRun.SourceRootDigest != root {
		t.Fatalf("source identity=%+v want %s %s", out.SourceRun, revision, root)
	}
}

func TestVerifySchemaRefusesSeparatePipelineBeforeExecution(t *testing.T) {
	f := programtest.New(t, programtest.Options{})
	schemas, err := toolschema.LoadSchemaDir(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load tool schemas", err)
	f.Runtime.Executor.Metadata.SetToolSchemas(schemas)
	tool := &native.VerifyTool{Programs: f.Runtime, DeclaredCommand: func(string) string { return "true" }}
	testutil.FailErr(t, "register verify", f.Runtime.Registry.Register("verify", tool.Run))
	f.Runtime.Executor.SetProgramEntry("verify", nil)
	_, err = f.Invoke(t, t.Context(), "verify", map[string]any{"pipeline": []any{"true"}}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		return f.Runtime.Executor.Invoke(ctx, "verify", args, tc)
	})
	if rejection := toolrejection.AsToolReject(err); rejection == nil || rejection.Code != "TOOL_ARGS_INVALID" || len(f.Programs(t)) != 0 {
		t.Fatalf("schema bypassed: programs=%v error=%v", f.Programs(t), err)
	}
}

func TestVerifyWholeProgramVerdictPreservesEarlierNonzeroExecution(t *testing.T) {
	f := programtest.New(t, programtest.Options{Tools: []string{"verify"}})
	out := &tools.ToolInvocationOut{}
	f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = out }
	source := "external -- /bin/sh -c 'printf diagnostic; exit 7'; printf reported"
	raw, err := f.Invoke(t, t.Context(), "verify", map[string]any{"command": source}, (&native.VerifyTool{Programs: f.Runtime}).Run)
	testutil.FailErr(t, "run composed check", err)
	var result command.ProgramOutcome
	testutil.FailErr(t, "decode composed check", json.Unmarshal([]byte(raw), &result))
	if result.Status != 0 || result.Outcome != "passed" || result.Verification == nil || result.Verification.Scope != "program" || result.Verification.ProgramID != result.ProgramID || result.Verification.Verdict != "passed" {
		t.Fatalf("whole-program verdict = %s", raw)
	}
	if out.SourceRun == nil || out.SourceRun.ProgramID != result.ProgramID || out.SourceRun.Command != source {
		t.Fatalf("verification lost submitted source: %+v", out.SourceRun)
	}
	if len(result.NonzeroExecutions) != 1 {
		t.Fatalf("nonzero executions = %+v", result.NonzeroExecutions)
	}
	child := result.NonzeroExecutions[0]
	if child.StatusCode == nil || *child.StatusCode != 7 || !child.OwnerInvoked || child.ExecutionID == "" || child.SourceUnitID != "submitted" || len(child.Outputs) == 0 {
		t.Fatalf("earlier execution evidence = %+v", child)
	}
}

type verifyPauseCheckpointMgr struct {
	hitl.CheckpointManager
	mu          sync.Mutex
	plans       []*hitl.ApprovalPlan
	gate        *settings.RuleApprovalGate
	checkpoints atomic.Int64
	once        sync.Once
	onPause     func()
}

func (m *verifyPauseCheckpointMgr) RequestCheckpoint(_ context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	plan := req.ApprovalPlan
	if plan == nil {
		compiled, err := hitl.CompileCheckpointApprovalPlan(req)
		if err != nil {
			return nil, err
		}
		plan = compiled
	}
	m.mu.Lock()
	m.plans = append(m.plans, plan)
	id := fmt.Sprintf("cp-verify-%d", len(m.plans))
	m.mu.Unlock()
	m.checkpoints.Add(1)
	return &hitl.CheckpointResponse{CheckpointID: id, Status: hitl.DecisionStatusPending}, nil
}

func (*verifyPauseCheckpointMgr) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}

func (*verifyPauseCheckpointMgr) SessionApprovalDenied(context.Context, string) (bool, error) {
	return false, nil
}

func (m *verifyPauseCheckpointMgr) PollCheckpoint(_ context.Context, id string) (*hitl.CheckpointResponse, error) {
	if m.onPause != nil {
		m.once.Do(m.onPause)
	}
	m.mu.Lock()
	plan := m.plans[len(m.plans)-1]
	m.mu.Unlock()
	var chosen hitl.ApprovalOption
	found := false
	for _, opt := range plan.Options {
		if !opt.Disabled && opt.DecisionAction == hitl.ApprovalOptionApprove {
			chosen, found = opt, true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("no affirmative option in plan %s", plan.ID)
	}
	for _, delta := range chosen.Authority {
		if delta.Kind == hitl.AuthorityGrant && m.gate != nil && delta.Grant != nil {
			_, _ = m.gate.ApplyGrant(*delta.Grant)
		}
	}
	return &hitl.CheckpointResponse{
		CheckpointID: id,
		Status:       hitl.DecisionStatusApproved,
		ResolvedBy:   "human",
		Result:       &hitl.DecisionResult{Approved: true, OptionID: chosen.ID},
	}, nil
}

func TestVerifyRejectsSelectorOnlyDriftOnResumedApproval(t *testing.T) {
	setupVerifyPause := func(t *testing.T, onPause func(projectDir, verifyPath string) error) (*programtest.Fixture, *native.VerifyTool, *verifyPauseCheckpointMgr, *error, string, string) {
		t.Helper()
		f := programtest.New(t, programtest.Options{})
		cfgDir := t.TempDir()
		store, err := settings.NewVerifyStoreAt(filepath.Join(cfgDir, "verify.yaml"), filepath.Join(cfgDir, "detect.json"))
		testutil.FailErr(t, "new verify store", err)

		approvalStore, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
		testutil.FailErr(t, "create approval store", err)
		testutil.FailErr(t, "save approval rule", approvalStore.PutGlobal(settings.ApprovalConfig{
			Posture: approvalStore.Posture(),
			Rules: []settings.ApprovalRule{{
				Category: settings.ApprovalCategoryCommand,
				Pattern:  "*",
				Effect:   settings.ApprovalEffectAsk,
			}},
		}))
		approvalGate := settings.NewRuleApprovalGate(approvalStore, settingstest.EmptySources()).(*settings.RuleApprovalGate)

		binDir := filepath.Join(t.TempDir(), "bin")
		testutil.FailErr(t, "mkdir bin", os.MkdirAll(binDir, 0o755))
		marker := filepath.Join(f.Dir, "ran.txt")
		fakePy := filepath.Join(binDir, "python3")
		testutil.FailErr(t, "write fake python3", os.WriteFile(fakePy, []byte("#!/bin/sh\necho ran > "+strconv.Quote(marker)+"\necho ok\n"), 0o755))
		t.Setenv("VIRTUAL_ENV", "")
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		recipeCmd := "python3 -c 'print(1)'"
		// Warm store.projectCache via PutProject with explicit path runtime.
		testutil.FailErr(t, "save initial recipe", store.PutProject(f.Dir, settings.VerifyConfig{
			Test:          recipeCmd,
			PythonRuntime: command.PythonRuntimePath,
		}))

		tool := &native.VerifyTool{
			Programs:       f.Runtime,
			DeclaredRecipe: store.VerifyRecipe,
		}
		testutil.FailErr(t, "register real verify handler", f.Runtime.Registry.Register("verify", tool.Run))

		verifyPath := filepath.Join(f.Dir, ".paintedwolf", "verify.yaml")
		var mutErr error
		mgr := &verifyPauseCheckpointMgr{
			gate: approvalGate,
			onPause: func() {
				if onPause != nil {
					mutErr = onPause(f.Dir, verifyPath)
				}
			},
		}
		exec := toolexecution.NewExecutor(
			toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(f.Runtime.Boundary), approvalGate),
			f.Runtime.Registry,
			"fixture",
		)
		exec.SetProgramEntry("verify", nil)
		exec.Approvals.SetCheckpointManager(t.Context(), mgr, approvalGate)
		f.Runtime.Executor = exec

		return f, tool, mgr, &mutErr, recipeCmd, marker
	}

	t.Run("unchanged approval succeeds as positive control", func(t *testing.T) {
		f, tool, mgr, mutErr, _, marker := setupVerifyPause(t, nil)
		raw, err := f.Invoke(t, t.Context(), "verify", map[string]any{}, tool.Run)
		testutil.FailErr(t, "pause hook", *mutErr)
		if mgr.checkpoints.Load() < 1 {
			t.Fatalf("expected approval checkpoint to be reached on unchanged positive control (err=%v raw=%q)", err, raw)
		}
		testutil.FailErr(t, "unchanged approval", err)
		var outcome command.ProgramOutcome
		testutil.FailErr(t, "decode outcome", json.Unmarshal([]byte(raw), &outcome))
		if outcome.Status != 0 || outcome.Outcome != "passed" {
			t.Fatalf("expected passed outcome on unchanged approval, got %+v", outcome)
		}
		if _, statErr := os.Stat(marker); statErr != nil {
			t.Fatalf("expected marker written on unchanged approval: %v", statErr)
		}
	})

	t.Run("selector-only drift on disk during approval refuses before effects", func(t *testing.T) {
		const cmd = "python3 -c 'print(1)'"
		f, tool, mgr, mutErr, _, marker := setupVerifyPause(t, func(_, verifyPath string) error {
			// Mutate ONLY python_runtime on disk outside VerifyStore (bypassing projectCache).
			return os.WriteFile(verifyPath, []byte("test: \""+cmd+"\"\npython_runtime: bundled\n"), 0o600)
		})
		raw, err := f.Invoke(t, t.Context(), "verify", map[string]any{}, tool.Run)
		testutil.FailErr(t, "mutate verify.yaml during pause", *mutErr)
		if mgr.checkpoints.Load() < 1 {
			t.Fatalf("expected approval checkpoint to be reached on selector-only drift path (err=%v raw=%q)", err, raw)
		}
		if err == nil {
			var outcome command.ProgramOutcome
			testutil.FailErr(t, "decode outcome", json.Unmarshal([]byte(raw), &outcome))
			if outcome.Refusal == nil || outcome.Refusal.Code != "POLICY_CONTEXT_CHANGED" {
				t.Fatalf("expected POLICY_CONTEXT_CHANGED refusal on selector-only drift, got %+v", outcome)
			}
		} else if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != "POLICY_CONTEXT_CHANGED" {
			t.Fatalf("expected POLICY_CONTEXT_CHANGED rejection, got %v", err)
		}
		if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
			t.Fatalf("selector-only drift during approval caused side effect: marker stat err=%v", statErr)
		}
	})

	t.Run("disappeared declared recipe on verbatim command refuses before effects", func(t *testing.T) {
		f, tool, mgr, mutErr, recipeCmd, marker := setupVerifyPause(t, func(_, verifyPath string) error {
			// Delete verify.yaml on disk while paused; must NOT fall back to ad hoc auto.
			return os.Remove(verifyPath)
		})
		raw, err := f.Invoke(t, t.Context(), "verify", map[string]any{"command": recipeCmd}, tool.Run)
		testutil.FailErr(t, "remove verify.yaml during pause", *mutErr)
		if mgr.checkpoints.Load() < 1 {
			t.Fatalf("expected approval checkpoint to be reached on disappeared-recipe path (err=%v raw=%q)", err, raw)
		}
		if err == nil {
			var outcome command.ProgramOutcome
			testutil.FailErr(t, "decode outcome", json.Unmarshal([]byte(raw), &outcome))
			if outcome.Refusal == nil || outcome.Refusal.Code != "POLICY_CONTEXT_CHANGED" {
				t.Fatalf("expected POLICY_CONTEXT_CHANGED refusal when declared recipe disappears, got %+v", outcome)
			}
		} else if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != "POLICY_CONTEXT_CHANGED" {
			t.Fatalf("expected POLICY_CONTEXT_CHANGED rejection, got %v", err)
		}
		if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
			t.Fatalf("disappeared declared recipe caused side effect: marker stat err=%v", statErr)
		}
	})
}

func TestVerifyBundledPythonUnavailableRendersThroughRealOAR(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	moduleRoot := filepath.Join(filepath.Dir(file), "..", "..", "..")
	repoRoot := filepath.Join(moduleRoot, "..")
	testutil.FailErr(t, "install catalog", anchorcatalog.InstallFile(
		filepath.Join(moduleRoot, "config", "packs", "painted-wolf", "platform", "host", "anchors", "catalog.yaml")))
	l, err := oar.NewLoader(filepath.Join(repoRoot, "schemas"))
	testutil.FailErr(t, "loader", err)
	rs, err := l.LoadEffectivePolicy()
	testutil.FailErr(t, "load stock", err)
	pipeline := oar.NewGuardPipeline(rs, l, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorToolRejected)
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hints", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	bp := &toolfeedback.BlockPlane{Pipeline: pipeline, Renderer: oar.NewRenderer(guidance.NewStaticRejectFormatter(cfg), nil)}

	f := programtest.New(t, programtest.Options{Tools: []string{"verify"}})
	f.Runtime.PortablePython = nil
	t.Setenv("VIRTUAL_ENV", "")
	t.Setenv("PATH", t.TempDir())
	tool := &native.VerifyTool{
		Programs: f.Runtime,
		DeclaredRecipe: func(string) (string, string) {
			return "python3 -c 'print(1)'", "bundled"
		},
	}

	raw, callErr := f.Invoke(t, t.Context(), "verify", map[string]any{}, tool.Run)
	var rej *toolrejection.ToolReject
	if callErr != nil {
		rej = toolrejection.AsToolReject(callErr)
	} else {
		var outcome command.ProgramOutcome
		testutil.FailErr(t, "decode verify outcome", json.Unmarshal([]byte(raw), &outcome))
		if outcome.Refusal != nil {
			rej = &toolrejection.ToolReject{Code: outcome.Refusal.Code, BeforeEffect: true, Data: outcome.Refusal.Details}
		}
	}
	if rej == nil || rej.Code != "COMMAND_PLATFORM_UNAVAILABLE" {
		t.Fatalf("expected COMMAND_PLATFORM_UNAVAILABLE from verify, got rej=%+v err=%v raw=%q", rej, callErr, raw)
	}
	if unavail, _ := rej.Data["python_bundled_unavailable"].(bool); !unavail {
		t.Fatalf("expected python_bundled_unavailable=true from verify evaluator, got %+v", rej.Data)
	}
	if pathAvail, _ := rej.Data["python_path_alternative_available"].(bool); pathAvail {
		t.Fatalf("empty PATH must produce python_path_alternative_available=false, got %+v", rej.Data)
	}
	ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"verify", "command"}))
	renderedErr := bp.RejectObservation(ctx, "verify", "implement", map[string]any{}, rej)
	ref, hasRef := guidance.RefusalFromError(renderedErr)
	if !hasRef || ref.Code() != "COMMAND_PLATFORM_UNAVAILABLE" {
		t.Fatalf("expected rendered COMMAND_PLATFORM_UNAVAILABLE for verify, got %v", renderedErr)
	}
	for _, field := range []string{"what", "cause", "why", "fix", "instead"} {
		if strings.TrimSpace(ref.Copy[field]) == "" {
			t.Fatalf("verify rendered OAR missing %s: %+v", field, ref.Copy)
		}
	}
}
