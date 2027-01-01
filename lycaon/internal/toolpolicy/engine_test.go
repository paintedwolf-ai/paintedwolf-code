package toolpolicy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/registered"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/rules/rulestest"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type staticRuleEvaluator struct {
	outcome *rules.RuleOutcome
	err     error
}

func (s staticRuleEvaluator) Evaluate(context.Context, rules.EvalContext) (*rules.RuleOutcome, error) {
	return s.outcome, s.err
}

func TestEngineEvaluateInvokeDeniedUsesMessage(t *testing.T) {
	eng := NewEngine(EngineDeps{
		Rules: staticRuleEvaluator{outcome: &rules.RuleOutcome{
			Allowed: false,
			Code:    policycode.ApprovalRuleDenied,
			Message: "not allowed",
		}},
	})
	err := eng.EvaluateInvoke(context.Background(), &api.Session{ID: "s1"}, "write", nil)
	if refusal, ok := guidance.RefusalFromError(err); !ok || refusal.Code() != policycode.ApprovalRuleDenied || toolrejection.AsToolReject(err).Data["reason"] != "not allowed" {
		t.Fatalf("err = %v", err)
	}
}

func TestEngineEvaluateInvokeDeniedUsesCodeWhenMessageEmpty(t *testing.T) {
	eng := NewEngine(EngineDeps{
		Rules: staticRuleEvaluator{outcome: &rules.RuleOutcome{
			Allowed: false,
			Code:    policycode.ApprovalRuleDenied,
		}},
	})
	err := eng.EvaluateInvoke(context.Background(), &api.Session{ID: "s1"}, "write", nil)
	if refusal, ok := guidance.RefusalFromError(err); !ok || refusal.Code() != policycode.ApprovalRuleDenied || toolrejection.AsToolReject(err) == nil {
		t.Fatalf("err = %v", err)
	}
}

func TestEngineEvaluateInvokeSpecDenyUsesToolRejectFormatter(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	formatter := guidance.NewToolRejectFormatter(guidance.NewFeedbackDeduper())
	eng := NewEngine(EngineDeps{
		Rules: staticRuleEvaluator{outcome: &rules.RuleOutcome{
			Allowed:           false,
			Code:              policycode.SpecPostureDelegationForbidden,
			PhaseRequired:     "1",
			PhaseRequiredName: "Research depth (stub plan file)",
			MinRequired:       "complete the plan workflow before delegation tools",
		}},
		RejectFormatter: formatter,
		BlockPlane:      phaseTestBlockPlane(t),
	})
	err := eng.EvaluateInvoke(context.Background(), &api.Session{ID: "s1", Posture: api.SessionPostureSpec}, "plan_from_blueprint", nil)
	if err == nil {
		t.Fatal("expected deny")
	}
	refusal, ok := guidance.RefusalFromError(err)
	if !ok || refusal.Code() != policycode.SpecPostureDelegationForbidden {
		t.Fatalf("refusal = %v, want %s", err, policycode.SpecPostureDelegationForbidden)
	}
	got := err.Error()
	if !strings.HasPrefix(got, ">>>") {
		t.Fatalf("expected compact block error, got %q", got)
	}
	for _, want := range []string{
		"plan_from_blueprint",
		"Phase 1 — Research depth (stub plan file)",
		"complete the plan workflow before delegation tools",
		policycode.SpecPostureDelegationForbidden.String(),
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("formatted refusal missing %q:\n%s", want, got)
		}
	}
}

func TestEngineEvaluateInvokeEvaluatorError(t *testing.T) {
	eng := NewEngine(EngineDeps{
		Rules: staticRuleEvaluator{err: errors.New("eval failed")},
	})
	if err := eng.EvaluateInvoke(context.Background(), &api.Session{ID: "s1"}, "write", nil); err == nil {
		t.Fatal("expected evaluator error")
	}
}

func TestNewEngineNilDepsNonNilEngine(t *testing.T) {
	if NewEngine(EngineDeps{}) == nil {
		t.Fatal("expected non-nil engine wrapper")
	}
}

type listInvoker struct {
	metas []tools.ToolMeta
}

func (l listInvoker) Invoke(context.Context, string, map[string]any, tools.ToolContext) (string, error) {
	return "", nil
}

func (l listInvoker) List(context.Context, platform.ToolFilter) ([]tools.ToolMeta, error) {
	return l.metas, nil
}

type filterRecordingInvoker struct {
	filter platform.ToolFilter
}

func (f *filterRecordingInvoker) Invoke(context.Context, string, map[string]any, tools.ToolContext) (string, error) {
	return "", nil
}

func (f *filterRecordingInvoker) List(_ context.Context, filter platform.ToolFilter) ([]tools.ToolMeta, error) {
	f.filter = filter
	return []tools.ToolMeta{{Name: "read"}}, nil
}

func TestListForPromptUsesBoundCoordinatorRootSnapshot(t *testing.T) {
	invoker := &filterRecordingInvoker{}
	eng := NewEngine(EngineDeps{
		ToolLister: invoker,
		ProjectRootCount: func(context.Context, *api.Session) (int, error) {
			return 1, nil
		},
	})
	ctx := WithCoordinatorTurnFrame(context.Background(), &inject.CoordinatorTurnFrame{ProjectRootCount: 2})
	_, err := eng.ListForPrompt(ctx, &api.Session{ID: "s1"}, "coordinator")
	testutil.FailErr(t, "list tools", err)
	if invoker.filter.ProjectRootCount != 2 {
		t.Fatalf("project root count = %d want snapshot value 2", invoker.filter.ProjectRootCount)
	}
}

func TestListForPromptIncludesDeferredWhenInvokeWouldDeny(t *testing.T) {
	inv := listInvoker{metas: []tools.ToolMeta{
		{Name: "read"},
		{Name: "mcp_coropa_intel_search", Source: tools.ToolSourceMCP, SourceID: "coropa"},
	}}
	eng := NewEngine(EngineDeps{
		ToolLister: inv,
		Rules:      denyMCPInvoke{},
	})
	listed, err := eng.ListForPrompt(context.Background(), &api.Session{ID: "s1"}, "coordinator")
	testutil.FailErr(t, "list tools", err)
	names := make([]string, 0, len(listed))
	for _, meta := range listed {
		names = append(names, meta.Name)
	}
	if !containsName(names, "mcp_coropa_intel_search") || !containsName(names, "read") {
		t.Fatalf("listed = %v want read and MCP", names)
	}
}

// One profile serves both session shapes, so the session decides which of its
// scoped tools reach the schema. Names resolve against the shipped contracts.
func TestListForPromptFiltersBySessionScope(t *testing.T) {
	inv := listInvoker{metas: []tools.ToolMeta{
		{Name: "read"},             // unscoped
		{Name: "git_checkout"},     // addressed_session
		{Name: "complete_leg"},     // worker_child
		{Name: "request_decision"}, // worker_child
	}}
	eng := NewEngine(EngineDeps{ToolLister: inv})

	list := func(sess *api.Session) []string {
		listed, err := eng.ListForPrompt(t.Context(), sess, "explore_readonly")
		testutil.FailErr(t, "list tools", err)
		return listedNames(listed)
	}
	addressed := list(&api.Session{ID: "s1"})
	wantAddressed := []string{"read", "git_checkout"}
	if !reflect.DeepEqual(addressed, wantAddressed) {
		t.Fatalf("addressed session listed %v want %v", addressed, wantAddressed)
	}

	worker := list(&api.Session{ID: "s2", ParentSessionID: "s1"})
	wantWorker := []string{"read", "complete_leg", "request_decision"}
	if !reflect.DeepEqual(worker, wantWorker) {
		t.Fatalf("worker child listed %v want %v", worker, wantWorker)
	}
}

func listedNames(metas []tools.ToolMeta) []string {
	out := make([]string, 0, len(metas))
	for _, meta := range metas {
		out = append(out, meta.Name)
	}
	return out
}

type denyMCPInvoke struct{}

func (denyMCPInvoke) Evaluate(_ context.Context, eval rules.EvalContext) (*rules.RuleOutcome, error) {
	if strings.HasPrefix(eval.ToolName, "mcp_") {
		return &rules.RuleOutcome{Allowed: false, Code: policycode.ApprovalRuleDenied}, nil
	}
	return &rules.RuleOutcome{Allowed: true}, nil
}

func containsName(names []string, want string) bool {
	for _, name := range names {
		if name == want {
			return true
		}
	}
	return false
}

func TestListForPromptFiltersDeniedTools(t *testing.T) {
	inv := listInvoker{metas: []tools.ToolMeta{{Name: "read"}, {Name: "write"}}}
	eng := NewEngine(EngineDeps{
		ToolLister: inv,
		Rules:      toolNameRuleEvaluator{},
	})
	listed, err := eng.ListForPrompt(context.Background(), &api.Session{ID: "s1"}, "coordinator")
	testutil.FailErr(t, "list tools", err)
	if len(listed) != 1 || listed[0].Name != "read" {
		t.Fatalf("listed = %+v want read only", listed)
	}
}

type toolNameRuleEvaluator struct{}

func (toolNameRuleEvaluator) Evaluate(_ context.Context, eval rules.EvalContext) (*rules.RuleOutcome, error) {
	if eval.ToolName == "write" {
		return &rules.RuleOutcome{Allowed: false, Code: policycode.ApprovalRuleDenied}, nil
	}
	return &rules.RuleOutcome{Allowed: true}, nil
}

func TestListForPromptNilInvokerReturnsNil(t *testing.T) {
	eng := NewEngine(EngineDeps{})
	if got, err := eng.ListForPrompt(context.Background(), &api.Session{ID: "s1"}, "coordinator"); err != nil || got != nil {
		t.Fatalf("got %v want nil", got)
	}
}

func TestListInvokeParityEmptyArgs(t *testing.T) {
	inv := listInvoker{metas: []tools.ToolMeta{{Name: "read"}, {Name: "write"}}}
	eng := NewEngine(EngineDeps{
		ToolLister: inv,
		Rules:      toolNameRuleEvaluator{},
	})
	listed, err := eng.ListForPrompt(context.Background(), &api.Session{ID: "s1"}, "coordinator")
	testutil.FailErr(t, "list tools", err)
	for _, meta := range listed {
		if err := eng.EvaluateInvoke(context.Background(), &api.Session{ID: "s1"}, meta.Name, nil); err != nil {
			t.Fatalf("listed tool %q failed empty-args invoke: %v", meta.Name, err)
		}
	}
}

type denyToolRuleEvaluator struct {
	denied string
}

func (d denyToolRuleEvaluator) Evaluate(_ context.Context, eval rules.EvalContext) (*rules.RuleOutcome, error) {
	if eval.ToolName == d.denied {
		return &rules.RuleOutcome{Allowed: false, Code: policycode.SpecPostureDelegationForbidden}, nil
	}
	return &rules.RuleOutcome{Allowed: true}, nil
}

func TestListSpecHidesPlanFromBlueprint(t *testing.T) {
	inv := listInvoker{metas: []tools.ToolMeta{{Name: "plan_from_blueprint"}, {Name: "read"}}}
	eng := NewEngine(EngineDeps{
		ToolLister: inv,
		Rules:      denyToolRuleEvaluator{denied: "plan_from_blueprint"},
	})
	listed, err := eng.ListForPrompt(context.Background(), &api.Session{ID: "s1", Posture: api.SessionPostureSpec}, "coordinator")
	testutil.FailErr(t, "list tools", err)
	names := listedNames(listed)
	want := []string{"read"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("listed = %v, want %v (plan_from_blueprint hidden, read retained)", names, want)
	}
}

func phaseTestBlockPlane(t *testing.T) *toolfeedback.BlockPlane {
	t.Helper()
	root := testutil.CheckoutRoot(t)
	testutil.FailErr(t, "install anchors", anchorcatalog.InstallFile(filepath.Join(root, "lycaon/config/packs/painted-wolf/platform/host/anchors/catalog.yaml")))
	loader, err := oar.NewLoader(filepath.Join(root, "schemas"))
	testutil.FailErr(t, "create loader", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load policy", err)
	pipeline := oar.NewGuardPipeline(rules, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorToolRejected)
	return &toolfeedback.BlockPlane{Pipeline: pipeline, Renderer: oar.NewRenderer(nil, nil)}
}

func TestPromptListingDoesNotFireRejectionRules(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	bp := phaseTestBlockPlane(t)
	const code = "SPEC_POSTURE_STATE_FORBIDDEN"
	rule, _ := bp.Pipeline.Rules().Get(code)
	rule.OnFire = []oar.OnFireAction{oar.OnFireIncrementCounter}
	eng := NewEngine(EngineDeps{
		ToolLister: listInvoker{metas: []tools.ToolMeta{{Name: "state_start"}}},
		Rules:      staticRuleEvaluator{outcome: &rules.RuleOutcome{Code: policycode.SpecPostureStateForbidden}},
		BlockPlane: bp,
	})
	sess := &api.Session{ID: "listing", AgentType: "coordinator", Posture: api.SessionPostureSpec}
	if got, err := eng.ListForPrompt(t.Context(), sess, "coordinator"); err != nil || len(got) != 0 {
		t.Fatalf("denied tool offered: %v", got)
	}
	if got := bp.Pipeline.Counters().Report(""); len(got) != 0 {
		t.Fatalf("listing invented an occurrence: %v", got)
	}
	err := eng.EvaluateInvoke(t.Context(), sess, "state_start", nil)
	refusal, ok := guidance.RefusalFromError(err)
	if !ok || refusal.Code().String() != code || refusal.Copy == nil {
		t.Fatalf("actual refusal lost OAR copy: %v", err)
	}
	if got := bp.Pipeline.Counters().Get("", rule.Qualified(), oar.CounterFire); got != 1 {
		t.Fatalf("actual invocation fired %d times", got)
	}
}

func TestEngineEvaluateInvokeAllowsOverlayRemediationOnFormatInvalid(t *testing.T) {
	root := t.TempDir()
	subRoot := filepath.Join(root, "sub", "project")
	testutil.FailErr(t, "create secondary overlay root", os.MkdirAll(subRoot, 0o755))
	outsideRoot := t.TempDir()

	eng := NewEngine(EngineDeps{
		ToolLister: overlayTestToolLister(),
		Rules:      staticRuleEvaluator{err: settingsoverlay.ErrFormatInvalid},
		WorkspaceRoots: func(context.Context, *api.Session) ([]projectroot.RootRef, error) {
			return []projectroot.RootRef{{ID: "r1", Path: root, IsPrimary: true}}, nil
		},
		OverlayRootPaths: func(context.Context, *api.Session) ([]string, error) {
			return []string{root, subRoot}, nil
		},
	})
	sess := &api.Session{ID: "s1", WorkspacePath: root, WorkspaceRootID: "r1"}

	for _, path := range []string{
		settingsoverlay.Rel(settingsoverlay.FormatFileName),
		settingsoverlay.Rel(settingsoverlay.BasenameIgnores),
		settingsoverlay.ProjectOverlayPath(root, settingsoverlay.FormatFileName),
		"sub/project/" + settingsoverlay.Rel(settingsoverlay.FormatFileName),
		"sub/project/" + settingsoverlay.Rel(settingsoverlay.BasenameIgnores),
	} {
		if err := eng.EvaluateInvoke(context.Background(), sess, "write", map[string]any{"path": path}); err != nil {
			t.Errorf("write on %s should be permitted: %v", path, err)
		}
	}

	for _, denied := range []string{
		"src/main.go",
		"vendor/" + settingsoverlay.Rel(settingsoverlay.FormatFileName),
		"../other/" + settingsoverlay.Rel(settingsoverlay.FormatFileName),
		settingsoverlay.ProjectOverlayPath(outsideRoot, settingsoverlay.FormatFileName),
	} {
		if err := eng.EvaluateInvoke(context.Background(), sess, "write", map[string]any{"path": denied}); !errors.Is(err, settingsoverlay.ErrFormatInvalid) {
			t.Fatalf("expected ErrFormatInvalid for %s, got %v", denied, err)
		}
	}

	if err := eng.EvaluateInvoke(context.Background(), sess, "read", map[string]any{"path": settingsoverlay.Rel(settingsoverlay.FormatFileName)}); !errors.Is(err, settingsoverlay.ErrFormatInvalid) {
		t.Fatalf("expected ErrFormatInvalid for read, got %v", err)
	}

	// Missing WorkspaceRoots authority must deny even when WorkspacePath is set.
	noRootsEng := NewEngine(EngineDeps{
		ToolLister: overlayTestToolLister(),
		Rules:      staticRuleEvaluator{err: settingsoverlay.ErrFormatInvalid},
		OverlayRootPaths: func(context.Context, *api.Session) ([]string, error) {
			return []string{root}, nil
		},
	})
	if err := noRootsEng.EvaluateInvoke(context.Background(), sess, "write", map[string]any{"path": settingsoverlay.Rel(settingsoverlay.FormatFileName)}); !errors.Is(err, settingsoverlay.ErrFormatInvalid) {
		t.Fatalf("expected ErrFormatInvalid when WorkspaceRoots resolver is nil, got %v", err)
	}
}

type sessionCatalog map[string][]hintregistry.Entry

func (c sessionCatalog) PolicyCode(_ context.Context, sessionID, id string) (policycode.Code, bool) {
	return registered.In(c[sessionID], id)
}

// A project rule's code that the session's catalog declares reaches the
// refusal with its identity; a code nothing declares is the generic rule denial.
func TestProjectRuleRefusalKeepsTheCodeTheSessionCatalogDeclares(t *testing.T) {
	const code = "PROJECT_DENY_WRITE"
	row := hintregistry.Entry{Code: code, Properties: hintregistry.Properties{UIVisibility: api.ToolResultUiVisibilityBenign}}
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	testutil.FailErr(t, "build conditions registry", err)
	testutil.FailErr(t, "register rule conditions", rules.RegisterRuleConditions(reg))
	posture := rulestest.BundledEngine(t, reg)
	posture.Overlay = rules.NewProjectRulesOverlay(reg, sessionCatalog{"declares": {row}})
	posture.ProjectSettingsApply = func(context.Context, string) bool { return true }
	dir := t.TempDir()
	rulesDir := rules.ProjectRulesDir(dir)
	testutil.FailErr(t, "create rules directory", os.MkdirAll(rulesDir, 0o755))
	testutil.FailErr(t, "write project rule", os.WriteFile(filepath.Join(rulesDir, "house.yaml"),
		[]byte("rules:\n  - when: tool_is_write\n    code: "+code+"\n    message: Read only.\n    phase_required: review\n"), 0o644))
	eng := NewEngine(EngineDeps{Rules: posture})

	for session, want := range map[string]policycode.Code{"declares": registered.Row(row), "undeclared": policycode.ApprovalRuleDenied} {
		err := eng.EvaluateInvoke(t.Context(), &api.Session{ID: session, ProjectID: "p1", Posture: api.SessionPostureBuild, WorkspacePath: dir}, "write", nil)
		refusal, ok := guidance.RefusalFromError(err)
		reject := toolrejection.AsToolReject(err)
		if !ok || refusal.Code() != want || reject == nil || reject.Code != want || reject.Data["phase_required"] != "" ||
			reject.Data["rule_pattern"] != code || reject.Data["rule_message"] != "Read only." || reject.Data["rule_file"] != filepath.Join(rulesDir, "house.yaml") {
			t.Fatalf("session %s: refusal = %+v, want code %v and the rule with its file", session, reject, want)
		}
	}
}
