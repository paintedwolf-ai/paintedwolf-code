package toolpolicy

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubPosturesSource struct{}

func (stubPosturesSource) RulesPaths(api.SessionPosture) ([]string, error) { return nil, nil }

func TestEvaluateNativeOperationEnforcesProjectRulesByTypedIdentity(t *testing.T) {
	t.Parallel()
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	testutil.FailErr(t, "build conditions registry", err)

	projectDir := t.TempDir()
	rulesDir := rules.ProjectRulesDir(projectDir)
	testutil.FailErr(t, "create rules dir", os.MkdirAll(rulesDir, 0o755))
	testutil.FailErr(t, "write project rule", os.WriteFile(filepath.Join(rulesDir, "rules.yaml"), []byte(`
rules:
  - when: tool_is_write
    code: PROJECT_DENY_WRITE
    message: native write denied
`), 0o644))

	overlay := rules.NewProjectRulesOverlay(reg, declaringCatalog("sess-1", "PROJECT_DENY_WRITE"))
	ruleEngine, err := rules.NewPostureRuleEngine(stubPosturesSource{}, map[string]*rules.RulesConfig{"noop": {}}, reg)
	testutil.FailErr(t, "build posture rule engine", err)
	ruleEngine.Overlay = overlay
	trusted := true
	ruleEngine.ProjectSettingsApply = func(context.Context, string) bool { return trusted }

	eng := NewEngine(EngineDeps{
		ToolLister: overlayTestToolLister(),
		Rules:      ruleEngine,
		WorkspaceRoots: func(context.Context, *api.Session) ([]projectroot.RootRef, error) {
			return []projectroot.RootRef{{ID: "r1", Path: projectDir, IsPrimary: true}}, nil
		},
		OverlayRootPaths: func(context.Context, *api.Session) []string {
			return []string{projectDir}
		},
	})
	nativeEval, ok := eng.(NativeOperationRuleEvaluator)
	if !ok {
		t.Fatal("engine does not implement NativeOperationRuleEvaluator")
	}

	sess := &api.Session{
		ID:            "sess-1",
		ProjectID:     "proj-1",
		Posture:       api.SessionPostureBuild,
		WorkspacePath: projectDir,
		AgentType:     "implementer",
	}
	inv := toolcontract.OperationInvocation{
		Kind:          toolcontract.ProgramChildInvocation,
		Identity:      toolcontract.ExecutionIdentity{ProgramID: "prog", NodeID: "node", ExecutionID: "exec"},
		ActorID:       "actor",
		SessionID:     sess.ID,
		Scope:         toolcontract.OperationScope{Kind: toolcontract.SessionOperationScope},
		SourceUnitID:  "src",
		Span:          toolcontract.SourceSpan{StartByte: 0, EndByte: 1, Line: 1, Column: 1},
		CatalogDigest: toolcontract.LanguageCatalogDigest(),
	}

	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "load language catalog", err)
	readOnly, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "build read-only effect", err)
	mutation, err := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	testutil.FailErr(t, "build mutation effect", err)

	assertDecision := func(label string, bound toolcontract.BoundOperation, wantDenied bool) {
		t.Helper()
		err := nativeEval.EvaluateNativeOperation(t.Context(), sess, bound, map[string]any{"path": "out.txt"})
		if wantDenied {
			refusal, ok := guidance.RefusalFromError(err)
			if !ok || refusal.Code().String() != "PROJECT_DENY_WRITE" {
				t.Fatalf("mutating native op %s: got err=%v, want PROJECT_DENY_WRITE refusal", label, err)
			}
			if tr := toolrejection.AsToolReject(err); tr == nil || tr.Code.String() != "PROJECT_DENY_WRITE" {
				t.Fatalf("mutating native op %s: missing ToolReject cause: %v", label, err)
			}
			return
		}
		if err != nil {
			t.Fatalf("non-mutating native op %s: unexpected err=%v", label, err)
		}
	}

	deniedCount := 0
	allowedCount := 0
	for _, spec := range catalog.Commands {
		def, err := toolcontract.CatalogCommandOperation(spec, catalog.Language.Limits)
		testutil.FailErr(t, "compile catalog command "+spec.Name, err)
		for _, eff := range spec.Effects {
			baseMutates := slices.ContainsFunc(eff.Requires, func(req string) bool {
				return req == "write" || req == "managed-jar-write" || req == "session-owned-process-control"
			})
			if slices.Contains(eff.Requires, "bound-child-effect-set") {
				boundRead, err := toolcontract.BindOperation(def, inv, spec.Name, eff.Mode, &readOnly)
				testutil.FailErr(t, "bind composed read "+spec.Name+"/"+eff.Mode, err)
				assertDecision(spec.Name+"/"+eff.Mode+"[child=read_only]", boundRead, baseMutates)
				if baseMutates {
					deniedCount++
				} else {
					allowedCount++
				}
				boundMut, err := toolcontract.BindOperation(def, inv, spec.Name, eff.Mode, &mutation)
				testutil.FailErr(t, "bind composed mutation "+spec.Name+"/"+eff.Mode, err)
				assertDecision(spec.Name+"/"+eff.Mode+"[child=mutation]", boundMut, true)
				deniedCount++
				continue
			}
			bound, err := toolcontract.BindOperation(def, inv, spec.Name, eff.Mode, nil)
			testutil.FailErr(t, "bind "+spec.Name+"/"+eff.Mode, err)
			assertDecision(spec.Name+"/"+eff.Mode, bound, baseMutates)
			if baseMutates {
				deniedCount++
			} else {
				allowedCount++
			}
		}
	}
	if deniedCount == 0 || allowedCount == 0 {
		t.Fatalf("insufficient class coverage: denied=%d allowed=%d", deniedCount, allowedCount)
	}

	// Redirect publication (>) is denied when trusted, and allowed when project settings do not apply.
	writeContract, ok := toolcontract.Lookup("write")
	if !ok {
		t.Fatal("missing write contract")
	}
	writeDef, err := toolcontract.ToolOperation("write", json.RawMessage(`{"type":"object"}`), writeContract)
	testutil.FailErr(t, "build write def", err)
	redirectBound, err := toolcontract.BindPublication(writeDef, inv, toolcontract.RedirectPublication, ">")
	testutil.FailErr(t, "bind redirect", err)
	if err := nativeEval.EvaluateNativeOperation(t.Context(), sess, redirectBound, map[string]any{"path": "out.txt"}); err == nil {
		t.Fatal("expected redirect publication to be denied when project settings apply")
	}
	trusted = false
	if err := nativeEval.EvaluateNativeOperation(t.Context(), sess, redirectBound, map[string]any{"path": "out.txt"}); err != nil {
		t.Fatalf("expected redirect publication allowed when project settings do not apply, got %v", err)
	}

	// Overlay remediation write still bypasses ErrFormatInvalid for .paintedwolf/format.yaml.
	trusted = true
	testutil.FailErr(t, "write invalid format", os.WriteFile(filepath.Join(projectDir, settingsoverlay.Rel(settingsoverlay.FormatFileName)), []byte("other: true\n"), 0o644))
	if err := nativeEval.EvaluateNativeOperation(t.Context(), sess, redirectBound, map[string]any{"path": settingsoverlay.Rel(settingsoverlay.FormatFileName)}); err != nil {
		t.Fatalf("expected overlay remediation write allowed on ErrFormatInvalid, got %v", err)
	}
	if err := nativeEval.EvaluateNativeOperation(t.Context(), sess, redirectBound, map[string]any{"path": "out.txt"}); err == nil {
		t.Fatal("expected non-remediation write to fail on ErrFormatInvalid")
	}
}

func TestEvaluateProjectOverlayPropagatesCallerContext(t *testing.T) {
	t.Parallel()
	type ctxKey struct{}

	var observed any
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{
		DoomLoopExceeded: func(ctx context.Context, _ string) (bool, error) {
			if ctx == nil {
				return false, nil
			}
			observed = ctx.Value(ctxKey{})
			return observed == "caller-token", nil
		},
	})
	testutil.FailErr(t, "build conditions registry", err)

	projectDir := t.TempDir()
	rulesDir := rules.ProjectRulesDir(projectDir)
	testutil.FailErr(t, "create rules dir", os.MkdirAll(rulesDir, 0o755))
	testutil.FailErr(t, "write project rule", os.WriteFile(filepath.Join(rulesDir, "rules.yaml"), []byte(`
rules:
  - when: doom_loop_exceeded
    code: PROJECT_CTX_PROPAGATED
    message: context value observed
`), 0o644))

	ruleEngine, err := rules.NewPostureRuleEngine(stubPosturesSource{}, map[string]*rules.RulesConfig{"noop": {}}, reg)
	testutil.FailErr(t, "build posture rule engine", err)
	ruleEngine.Overlay = rules.NewProjectRulesOverlay(reg, declaringCatalog("sess-ctx", "PROJECT_CTX_PROPAGATED"))
	ruleEngine.ProjectSettingsApply = func(context.Context, string) bool { return true }

	callerCtx := context.WithValue(t.Context(), ctxKey{}, "caller-token")
	outcome, err := ruleEngine.EvaluateProjectOverlay(callerCtx, rules.EvalContext{
		SessionID:        "sess-ctx",
		ProjectID:        "proj-ctx",
		ProjectDir:       projectDir,
		OverlayRootPaths: []string{projectDir},
	})
	testutil.FailErr(t, "EvaluateProjectOverlay", err)
	if outcome == nil || outcome.Allowed || outcome.Code.String() != "PROJECT_CTX_PROPAGATED" {
		t.Fatalf("expected PROJECT_CTX_PROPAGATED refusal with propagated ctx, got outcome=%+v observed=%v", outcome, observed)
	}
}
