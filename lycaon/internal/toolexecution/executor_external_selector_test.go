package toolexecution_test

import (
	"context"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
)

type fixedEffectsPolicy struct {
	effects toolcontract.CommandEffects
}

func (p fixedEffectsPolicy) Evaluate(context.Context, platform.PolicyContext) (*platform.PolicyDecision, error) {
	return &platform.PolicyDecision{Allowed: true}, nil
}

func (p fixedEffectsPolicy) CommandEffects(context.Context, string) (toolcontract.CommandEffects, error) {
	return p.effects, nil
}

var prunedCommandArgs = []string{
	"capability_request",
	"secret_use",
	"snapshot_capture",
	"socks_proxy",
	"terminal_capture",
	"verification",
}

func effectsOf(t *testing.T, classes ...toolcontract.CommandEffectClass) toolcontract.CommandEffects {
	t.Helper()
	eff, err := toolcontract.NewCommandEffects(classes...)
	testutil.FailErr(t, "NewCommandEffects", err)
	return eff
}

// The command schema offers the external selector only while the host
// setting leaves it offered.
func TestCommandSchemaOffersExternalOnlyWhenNotHidden(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	content, err := extpacks.DiscoverStockContent()
	testutil.FailErr(t, "DiscoverStockContent", err)
	eff := extpacks.Resolve(t.Context(), extpacks.ResolveInput{Packs: content, Desired: extpacks.EmptyDesired()})
	rt, err := toolhost.NewRuntime(toolhost.RuntimeConfig{ConfigRoot: filepath.Join(filepath.Dir(file), "..", ".."), Catalog: eff})
	testutil.FailErr(t, "toolhost.NewRuntime", err)
	parts := func() []string {
		metas, err := rt.Executor.Metadata.List(t.Context(), platform.ToolFilter{ProfileID: "implement", ProjectRootCount: 1})
		testutil.FailErr(t, "list tools", err)
		for _, meta := range metas {
			if meta.Name == "command" {
				return meta.DescriptionParts
			}
		}
		t.Fatal("command not listed")
		return nil
	}
	if !slices.Contains(parts(), "external_exec_selector") {
		t.Fatalf("offered selector missing from DescriptionParts: %v", parts())
	}
	hasProgressUpdate := func(profileID, surfaceID string) bool {
		metas, err := rt.Executor.Metadata.List(t.Context(), platform.ToolFilter{ProfileID: profileID, SurfaceID: surfaceID, ProjectRootCount: 1})
		testutil.FailErr(t, "list tools for "+profileID+"/"+surfaceID, err)
		for _, meta := range metas {
			if meta.Name == "command" {
				props, _ := meta.ArgsSchema["properties"].(map[string]any)
				_, ok := props["progress_update"]
				return ok
			}
		}
		t.Fatalf("command not listed for %s/%s", profileID, surfaceID)
		return false
	}
	if !hasProgressUpdate("coordinator", "implement_investigate") {
		t.Fatal("coordinator implement_investigate command schema must offer progress_update")
	}
	for _, restrictedSurface := range []string{"await_user", "observe_plan", "unknown_surface"} {
		if hasProgressUpdate("coordinator", restrictedSurface) {
			t.Fatalf("coordinator %s command schema must prune progress_update", restrictedSurface)
		}
	}
	if hasProgressUpdate("implement", "") {
		t.Fatal("implement command schema must prune progress_update when update_progress is unoffered")
	}
	if hasProgressUpdate("explore_readonly", "") {
		t.Fatal("explore_readonly command schema must prune progress_update when update_progress is unoffered")
	}
	readOnlyMetas, err := rt.Executor.Metadata.List(t.Context(), platform.ToolFilter{ProfileID: "explore_readonly", ProjectRootCount: 1})
	testutil.FailErr(t, "list read-only tools", err)
	for _, meta := range readOnlyMetas {
		if meta.Name == "command" {
			if slices.Contains(meta.DescriptionParts, "external_exec_selector") {
				t.Fatalf("read-only command schema must not include external_exec_selector: %v", meta.DescriptionParts)
			}
			props, _ := meta.ArgsSchema["properties"].(map[string]any)
			for _, forbidden := range prunedCommandArgs {
				if _, ok := props[forbidden]; ok {
					t.Fatalf("read-only command schema must prune %s: %v", forbidden, props)
				}
			}
		}
	}
	rt.Executor.Metadata.SetCommandExternalHidden(true)
	if got := parts(); slices.Contains(got, "external_exec_selector") {
		t.Fatalf("hidden selector still in DescriptionParts: %v", got)
	}
}

func TestCommandMetaProjectionMatchesAdmittedEffects(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	schemaDir := filepath.Join(filepath.Dir(file), "..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas")
	schemas, err := toolschema.LoadSchemaDir(schemaDir)
	testutil.FailErr(t, "LoadSchemaDir", err)
	reg, err := tools.NewCatalogRegistry(schemas)
	testutil.FailErr(t, "NewCatalogRegistry", err)
	testutil.FailErr(t, "Register command", reg.Register("command", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return "", nil
	}))

	cases := []struct {
		name           string
		effects        toolcontract.CommandEffects
		surfaceID      string
		externalHidden bool
		wantParts      []string
		wantArgs       bool
	}{
		{
			name:      "none",
			effects:   0,
			wantParts: []string{"base"},
			wantArgs:  false,
		},
		{
			name:      "read_only",
			effects:   effectsOf(t, toolcontract.CommandReadOnly),
			wantParts: []string{"base"},
			wantArgs:  false,
		},
		{
			name:      "mutation_only",
			effects:   effectsOf(t, toolcontract.CommandMutation),
			wantParts: []string{"base", "mutation"},
			wantArgs:  false,
		},
		{
			name:      "external_exec_only",
			effects:   effectsOf(t, toolcontract.CommandExternalExec),
			wantParts: []string{"base", "external_exec", "external_exec_selector"},
			wantArgs:  true,
		},
		{
			name:           "external_exec_selector_hidden",
			effects:        effectsOf(t, toolcontract.CommandExternalExec),
			externalHidden: true,
			wantParts:      []string{"base", "external_exec"},
			wantArgs:       true,
		},
		{
			name:      "network_egress_only",
			effects:   effectsOf(t, toolcontract.CommandNetworkEgress),
			wantParts: []string{"base", "network_egress"},
			wantArgs:  false,
		},
		{
			name:    "full",
			effects: effectsOf(t, toolcontract.CommandReadOnly, toolcontract.CommandMutation, toolcontract.CommandExternalExec, toolcontract.CommandNetworkEgress),
			wantParts: []string{
				"base",
				"mutation",
				"external_exec",
				"external_exec_selector",
				"network_egress",
			},
			wantArgs: true,
		},
		{
			name:           "full_selector_hidden",
			effects:        effectsOf(t, toolcontract.CommandReadOnly, toolcontract.CommandMutation, toolcontract.CommandExternalExec, toolcontract.CommandNetworkEgress),
			externalHidden: true,
			wantParts: []string{
				"base",
				"mutation",
				"external_exec",
				"network_egress",
			},
			wantArgs: true,
		},
		{
			name:      "surface_intersection_narrows_full_profile",
			effects:   effectsOf(t, toolcontract.CommandReadOnly, toolcontract.CommandMutation, toolcontract.CommandExternalExec, toolcontract.CommandNetworkEgress),
			surfaceID: "observe_investigate",
			wantParts: []string{"base"},
			wantArgs:  false,
		},
		{
			name:      "unknown_surface_claims_no_effects",
			effects:   effectsOf(t, toolcontract.CommandReadOnly, toolcontract.CommandMutation, toolcontract.CommandExternalExec, toolcontract.CommandNetworkEgress),
			surfaceID: "unknown_surface",
			wantParts: []string{"base"},
			wantArgs:  false,
		},
	}

	t.Run("nil_policy_claims_no_effects", func(t *testing.T) {
		exec := toolexecution.NewExecutor(nil, reg, "implement")
		metas, err := exec.Metadata.List(t.Context(), platform.ToolFilter{ProfileID: "implement"})
		testutil.FailErr(t, "Metadata.List", err)
		if len(metas) != 1 || !slices.Equal(metas[0].DescriptionParts, []string{"base"}) {
			t.Fatalf("nil policy DescriptionParts = %v, want [base]", metas)
		}
	})

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exec := toolexecution.NewExecutor(fixedEffectsPolicy{effects: tc.effects}, reg, "implement")
			exec.Metadata.SetCommandExternalHidden(tc.externalHidden)
			metas, err := exec.Metadata.List(t.Context(), platform.ToolFilter{
				ProfileID: "implement",
				SurfaceID: tc.surfaceID,
			})
			testutil.FailErr(t, "Metadata.List", err)
			if len(metas) != 1 || metas[0].Name != "command" {
				t.Fatalf("listed = %v, want [command]", metas)
			}
			got := metas[0]
			if !slices.Equal(got.DescriptionParts, tc.wantParts) {
				t.Fatalf("DescriptionParts = %v, want %v", got.DescriptionParts, tc.wantParts)
			}
			props, _ := got.ArgsSchema["properties"].(map[string]any)
			for _, arg := range prunedCommandArgs {
				_, present := props[arg]
				if present != tc.wantArgs {
					t.Errorf("argument %q present = %v, want %v", arg, present, tc.wantArgs)
				}
			}
		})
	}
}

type parkProjectionPolicy struct {
	allowWait      bool
	waitConditions []string
}

func (p parkProjectionPolicy) Evaluate(_ context.Context, eval platform.PolicyContext) (*platform.PolicyDecision, error) {
	if eval.ToolName == "wait" && !p.allowWait {
		return &platform.PolicyDecision{Blocked: true}, nil
	}
	return &platform.PolicyDecision{Allowed: true}, nil
}

func (p parkProjectionPolicy) EvaluateForList(ctx context.Context, eval platform.PolicyContext) (*platform.PolicyDecision, error) {
	return p.Evaluate(ctx, eval)
}

func (p parkProjectionPolicy) WaitConditions(string) []string {
	return p.waitConditions
}

func TestCommandSchemaProjectsUntilCompleteByProfileParking(t *testing.T) {
	schemas, err := toolschema.LoadSchemaDirWithOperations(filepath.Join("..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "LoadSchemaDirWithOperations", err)
	cmdMeta, ok := schemas.ToolMeta("command")
	if !ok {
		t.Fatal("command schema missing")
	}

	var ran int
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register command", reg.RegisterDerived(tools.ToolMeta{
		Name:               cmdMeta.Name,
		Description:        cmdMeta.Description,
		DescriptionEffects: cmdMeta.DescriptionEffects,
		ArgsSchema:         cmdMeta.ArgsSchema,
	}, func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		ran++
		return "ok", nil
	}))

	newExec := func(policy platform.PolicyEngine, asProgramEntry bool) *toolexecution.Executor {
		exec := toolexecution.NewExecutor(policy, reg, "test-profile")
		exec.Metadata.SetToolSchemas(schemas)
		if asProgramEntry {
			exec.SetProgramEntry("command", nil)
		}
		return exec
	}

	hasUntilComplete := func(t *testing.T, policy platform.PolicyEngine) bool {
		t.Helper()
		exec := newExec(policy, true)
		listed, err := exec.Metadata.List(t.Context(), platform.ToolFilter{ProfileID: "test-profile"})
		testutil.FailErr(t, "Metadata.List", err)
		for _, item := range listed {
			if item.Name != "command" {
				continue
			}
			props, _ := item.ArgsSchema["properties"].(map[string]any)
			_, exists := props["until_complete"]
			return exists
		}
		t.Fatal("command tool missing from Metadata.List")
		return false
	}

	allowPolicy := parkProjectionPolicy{allowWait: true, waitConditions: []string{"process_done"}}
	noWaitPolicy := parkProjectionPolicy{allowWait: false, waitConditions: []string{"process_done"}}
	noProcessDonePolicy := parkProjectionPolicy{allowWait: true, waitConditions: []string{"http_ready"}}

	if !hasUntilComplete(t, allowPolicy) {
		t.Fatal("expected until_complete for profile that can park")
	}
	if hasUntilComplete(t, noWaitPolicy) {
		t.Fatal("expected until_complete to be pruned when wait is disallowed")
	}
	if hasUntilComplete(t, noProcessDonePolicy) {
		t.Fatal("expected until_complete to be pruned without process_done wait condition")
	}

	for _, asEntry := range []bool{true, false} {
		ran = 0
		tc := tools.ToolContext{Identity: tools.InvocationIdentity{Agent: "test-profile", SessionID: "sess-park"}}
		out, err := newExec(allowPolicy, asEntry).Invoke(t.Context(), "command", map[string]any{"command": "echo hi", "until_complete": true}, tc)
		testutil.FailErr(t, "invoke allowed until_complete", err)
		if out != "ok" || ran != 1 {
			t.Fatalf("allowed invoke (entry=%v): out=%q ran=%d", asEntry, out, ran)
		}

		for _, blockedPolicy := range []platform.PolicyEngine{noWaitPolicy, noProcessDonePolicy} {
			for _, flagVal := range []bool{true, false} {
				ran = 0
				_, err := newExec(blockedPolicy, asEntry).Invoke(t.Context(), "command", map[string]any{"command": "echo hi", "until_complete": flagVal}, tc)
				tr := toolrejection.AsToolReject(err)
				if tr == nil || tr.Code != "TOOL_ARGS_INVALID" {
					t.Fatalf("expected TOOL_ARGS_INVALID when profile cannot park (entry=%v, val=%v), got err=%v", asEntry, flagVal, err)
				}
				if ran != 0 {
					t.Fatalf("command ran despite unsupported until_complete (entry=%v, val=%v)", asEntry, flagVal)
				}
			}
		}
	}
}

func TestPythonSchemaPublishesManagedReferencesForCurrentRequest(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	schemas, err := toolschema.LoadSchemaDir(filepath.Join(filepath.Dir(file), "..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load schema", err)
	registry, err := tools.NewCatalogRegistry(schemas)
	testutil.FailErr(t, "create registry", err)
	err = registry.Register("command", func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "", nil })
	testutil.FailErr(t, "register command", err)
	secretsClause := strings.TrimSpace(schemas.Tools["command"].DescriptionEffects["python_resolves_secrets"])
	if secretsClause == "" {
		t.Fatal("command schema missing python_resolves_secrets description effect")
	}
	if strings.Contains(schemas.Tools["command"].Description, secretsClause) {
		t.Fatal("base command schema exposes managed secret guidance")
	}
	cases := []struct {
		name            string
		offered         bool
		offer           *toolcontract.CommandPythonOfferView
		wantSecretPart  bool
		wantImportsPart bool
	}{
		{
			name:    "unoffered",
			offered: false,
		},
		{
			name:    "no_python_offer",
			offered: true,
		},
		{
			name:    "bundled_without_secrets",
			offered: true,
			offer: &toolcontract.CommandPythonOfferView{
				BundledAvailable: true,
				PublicImports:    []string{"json", "requests"},
			},
			wantImportsPart: true,
		},
		{
			name:    "bundled_with_secrets",
			offered: true,
			offer: &toolcontract.CommandPythonOfferView{
				BundledAvailable: true,
				ResolvesSecrets:  true,
				PublicImports:    []string{"json", "requests"},
			},
			wantSecretPart:  true,
			wantImportsPart: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			classes := []toolcontract.CommandEffectClass{
				toolcontract.CommandReadOnly,
				toolcontract.CommandMutation,
				toolcontract.CommandNetworkEgress,
			}
			policy := pythonOfferPolicy{fixedEffectsPolicy: fixedEffectsPolicy{effects: effectsOf(t, classes...)}, offered: tc.offered}
			exec := toolexecution.NewExecutor(policy, registry, "implement")
			metas, err := exec.Metadata.List(t.Context(), platform.ToolFilter{
				ProfileID: "implement",
			})
			testutil.FailErr(t, "list tool schema", err)
			if tc.offer != nil {
				metas = tools.ApplyCommandPythonOffer(metas, *tc.offer)
			}
			if !tc.offered {
				if len(metas) != 0 {
					t.Fatal("unoffered command schema published")
				}
				return
			}
			if len(metas) != 1 || metas[0].Name != "command" {
				t.Fatalf("expected command schema, got %+v", metas)
			}
			hasSecret := slices.Contains(metas[0].DescriptionParts, "python_resolves_secrets")
			if hasSecret != tc.wantSecretPart {
				t.Fatalf("python_resolves_secrets part = %t, want %t (parts=%v)", hasSecret, tc.wantSecretPart, metas[0].DescriptionParts)
			}
			hasImports := slices.Contains(metas[0].DescriptionParts, "bundled_python_public_imports")
			if hasImports != tc.wantImportsPart {
				t.Fatalf("bundled_python_public_imports part = %t, want %t (parts=%v)", hasImports, tc.wantImportsPart, metas[0].DescriptionParts)
			}
		})
	}
}

type pythonOfferPolicy struct {
	fixedEffectsPolicy
	offered bool
}

func (p pythonOfferPolicy) Evaluate(context.Context, platform.PolicyContext) (*platform.PolicyDecision, error) {
	return &platform.PolicyDecision{Allowed: p.offered}, nil
}
