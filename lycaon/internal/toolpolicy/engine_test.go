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
			RejectCode:        policycode.SpecPostureDelegationForbidden,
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
	if got := err.Error(); got == "" || got[:3] != ">>>" {
		t.Fatalf("expected compact block error, got %q", got)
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
		ProjectRootCount: func(context.Context, *api.Session) int {
			return 1
		},
	})
	ctx := WithCoordinatorTurnFrame(context.Background(), &inject.CoordinatorTurnFrame{ProjectRootCount: 2})
	_ = eng.ListForPrompt(ctx, &api.Session{ID: "s1"}, "coordinator")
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
	listed := eng.ListForPrompt(context.Background(), &api.Session{ID: "s1"}, "coordinator")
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

	addressed := listedNames(eng.ListForPrompt(context.Background(),
		&api.Session{ID: "s1"}, "explore_readonly"))
	wantAddressed := []string{"read", "git_checkout"}
	if !reflect.DeepEqual(addressed, wantAddressed) {
		t.Fatalf("addressed session listed %v want %v", addressed, wantAddressed)
	}

	worker := listedNames(eng.ListForPrompt(context.Background(),
		&api.Session{ID: "s2", ParentSessionID: "s1"}, "explore_readonly"))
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
	listed := eng.ListForPrompt(context.Background(), &api.Session{ID: "s1"}, "coordinator")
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
	if got := eng.ListForPrompt(context.Background(), &api.Session{ID: "s1"}, "coordinator"); got != nil {
		t.Fatalf("got %v want nil", got)
	}
}

func TestListInvokeParityEmptyArgs(t *testing.T) {
	inv := listInvoker{metas: []tools.ToolMeta{{Name: "read"}, {Name: "write"}}}
	eng := NewEngine(EngineDeps{
		ToolLister: inv,
		Rules:      toolNameRuleEvaluator{},
	})
	listed := eng.ListForPrompt(context.Background(), &api.Session{ID: "s1"}, "coordinator")
	for _, meta := range listed {
		if err := eng.EvaluateInvoke(context.Background(), &api.Session{ID: "s1"}, meta.Name, nil); err != nil {
			t.Fatalf("listed tool %q failed empty-args invoke: %v", meta.Name, err)
		}
	}
}

func TestListSpecHidesPlanFromBlueprint(t *testing.T) {
	inv := listInvoker{metas: []tools.ToolMeta{{Name: "plan_from_blueprint"}, {Name: "read"}}}
	eng := NewEngine(EngineDeps{
		ToolLister: inv,
		Rules: staticRuleEvaluator{outcome: &rules.RuleOutcome{
			Allowed: false,
			Code:    policycode.ApprovalRuleDenied,
		}},
	})
	listed := eng.ListForPrompt(context.Background(), &api.Session{ID: "s1", Posture: api.SessionPostureSpec}, "coordinator")
	for _, meta := range listed {
		if meta.Name == "plan_from_blueprint" {
			t.Fatal("plan_from_blueprint should be filtered")
		}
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
	if got := eng.ListForPrompt(t.Context(), sess, "coordinator"); len(got) != 0 {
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
		OverlayRootPaths: func(context.Context, *api.Session) []string {
			return []string{root, subRoot}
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
			t.Errorf("tool write on %s should be permitted: %v", path, err)
		}
		for _, retired := range []string{"edit", "replace_lines"} {
			if err := eng.EvaluateInvoke(context.Background(), sess, retired, map[string]any{"path": path}); !errors.Is(err, settingsoverlay.ErrFormatInvalid) {
				t.Errorf("retired tool %s on %s must not bypass ErrFormatInvalid, got %v", retired, path, err)
			}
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
		OverlayRootPaths: func(context.Context, *api.Session) []string {
			return []string{root}
		},
	})
	if err := noRootsEng.EvaluateInvoke(context.Background(), sess, "write", map[string]any{"path": settingsoverlay.Rel(settingsoverlay.FormatFileName)}); !errors.Is(err, settingsoverlay.ErrFormatInvalid) {
		t.Fatalf("expected ErrFormatInvalid when WorkspaceRoots resolver is nil, got %v", err)
	}
}

type perToolRuleEvaluator struct {
	deny map[string]policycode.Code
}

func (p perToolRuleEvaluator) Evaluate(_ context.Context, evalCtx rules.EvalContext) (*rules.RuleOutcome, error) {
	if code, blocked := p.deny[evalCtx.ToolName]; blocked {
		return &rules.RuleOutcome{Allowed: false, Code: code}, nil
	}
	return &rules.RuleOutcome{Allowed: true}, nil
}

type scratchWriteListInvoker struct {
	listInvoker
	gotFilter platform.ToolFilter
	allowed   bool
}

func (s *scratchWriteListInvoker) ProfileScratchWriteAllowed(_ context.Context, filter platform.ToolFilter) bool {
	s.gotFilter = filter
	return s.allowed
}

type unsupportedEngineStub struct{}

func (unsupportedEngineStub) ListForPrompt(context.Context, *api.Session, string) []tools.ToolMeta {
	return nil
}

func (unsupportedEngineStub) EvaluateInvoke(context.Context, *api.Session, string, map[string]any) error {
	return nil
}

func TestIsScratchWriteAllowed(t *testing.T) {
	sess := &api.Session{ID: "sess-scratch-write", Mode: api.SessionModeAgent}
	allowed := func(ctx context.Context, eng Engine, sess *api.Session, profileID string) bool {
		t.Helper()
		ok, err := IsScratchWriteAllowed(ctx, eng, sess, profileID)
		testutil.FailErr(t, "scratch write policy", err)
		return ok
	}
	if allowed(t.Context(), nil, sess, "explore_readonly") {
		t.Fatal("nil engine must fail closed")
	}
	if allowed(t.Context(), unsupportedEngineStub{}, sess, "explore_readonly") {
		t.Fatal("engine without ScratchWriteAuthority must fail closed")
	}
	plainEng := NewEngine(EngineDeps{ToolLister: listInvoker{}})
	if allowed(t.Context(), plainEng, sess, "explore_readonly") {
		t.Fatal("lister without ProfileScratchWriteAllowed must fail closed")
	}
	lister := &scratchWriteListInvoker{allowed: true}
	eng := NewEngine(EngineDeps{ToolLister: lister})
	ctx := WithCoordinatorSurface(t.Context(), "implement_routing")
	if !allowed(ctx, eng, sess, "coordinator") {
		t.Fatal("expected allowed lister to permit scratch write")
	}
	if lister.gotFilter.ProfileID != "coordinator" || lister.gotFilter.SurfaceID != "implement_routing" {
		t.Fatalf("unexpected filter forwarded: %+v", lister.gotFilter)
	}
	// ReplaceCoordinatorSurface with blank string clears an inherited ambient surface.
	clearedCtx := ReplaceCoordinatorSurface(WithCoordinatorSurface(t.Context(), "implement_investigate"), "")
	if !allowed(clearedCtx, eng, sess, "coordinator") {
		t.Fatal("expected allowed lister call to execute with cleared surface")
	}
	if lister.gotFilter.SurfaceID != "" {
		t.Fatalf("ReplaceCoordinatorSurface(blank) leaked ambient surface %q", lister.gotFilter.SurfaceID)
	}
	lister.allowed = false
	if allowed(ctx, eng, sess, "coordinator") {
		t.Fatal("denied lister must fail closed")
	}
	// A rule or a guard that refuses the write overrides an allowed profile.
	lister.allowed = true
	for name, deps := range map[string]EngineDeps{
		"rule":  {Rules: perToolRuleEvaluator{deny: map[string]policycode.Code{"write": policycode.WriteScopeDenied}}},
		"guard": {PreInvoke: func(context.Context, *api.Session, string, map[string]any) error { return errors.New("guard rejected") }},
	} {
		deps.ToolLister = lister
		if allowed(ctx, NewEngine(deps), sess, "coordinator") {
			t.Fatalf("a %s that refuses the write must win", name)
		}
	}
	// Ask mode fails closed.
	askSess := &api.Session{ID: "sess-ask", Mode: api.SessionModeAsk}
	if allowed(ctx, eng, askSess, "coordinator") {
		t.Fatal("Ask mode must fail closed")
	}
	// A policy that could not be read allows nothing and says so.
	unread := errors.New("database unavailable")
	for name, deps := range map[string]EngineDeps{
		"rules":     {Rules: staticRuleEvaluator{err: unread}},
		"workflows": {Rules: perToolRuleEvaluator{}, Workflows: func(context.Context, string) (WorkflowSnapshot, error) { return WorkflowSnapshot{}, unread }},
	} {
		deps.ToolLister = lister
		if ok, err := IsScratchWriteAllowed(ctx, NewEngine(deps), sess, "coordinator"); ok || !errors.Is(err, unread) {
			t.Fatalf("unreadable %s: allowed=%t, err=%v", name, ok, err)
		}
	}
}

type sessionCatalog map[string][]hintregistry.Entry

func (c sessionCatalog) PolicyCode(_ context.Context, sessionID, id string) (policycode.Code, bool) {
	return registered.In(c[sessionID], id)
}

// declaringCatalog declares code for one session, as an installed pack would.
func declaringCatalog(session string, codes ...string) sessionCatalog {
	rows := make([]hintregistry.Entry, 0, len(codes))
	for _, code := range codes {
		rows = append(rows, hintregistry.Entry{Code: code, Properties: hintregistry.Properties{UIVisibility: api.ToolResultUiVisibilityBenign}})
	}
	return sessionCatalog{session: rows}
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
		[]byte("rules:\n  - when: tool_is_write\n    code: "+code+"\n"), 0o644))
	eng := NewEngine(EngineDeps{Rules: posture})

	for session, want := range map[string]policycode.Code{"declares": registered.Row(row), "undeclared": policycode.ApprovalRuleDenied} {
		err := eng.EvaluateInvoke(t.Context(), &api.Session{ID: session, ProjectID: "p1", Posture: api.SessionPostureBuild, WorkspacePath: dir}, "write", nil)
		refusal, ok := guidance.RefusalFromError(err)
		if !ok || refusal.Code() != want || toolrejection.AsToolReject(err).Code != want {
			t.Fatalf("session %s: refusal = %v, want code %v", session, err, want)
		}
	}
}
