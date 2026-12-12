package contract

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestSecretVariablesFactsDeclared_Card05(t *testing.T) {
	t.Parallel()
	scalars := prompts.DeclaredReaderFactScalars()
	for _, fact := range []string{
		"runner_secret_variable_tools",
		"can_name_secret_variable",
		"secret_process_env_admitted",
	} {
		if _, ok := scalars[fact]; !ok {
			t.Errorf("reader fact %q is not declared in reader-facts.yaml", fact)
		}
	}
	factsFile := filepath.Join(contractcheck.RepoRoot(t), "lycaon", "internal", "oar", "occurrence_facts.go")
	factsSource, err := os.ReadFile(factsFile)
	if err != nil {
		t.Fatalf("read OAR occurrence_facts.go: %v", err)
	}
	factsText := string(factsSource)
	for _, fact := range []string{
		"secret_variable_admitted",
		"secret_variables",
		"secret_variables_omitted",
		"secret_variable",
		"secret_place",
		"secret_sink_options",
		"secret_refused_external",
		"secret_other_references_resolve",
		"secret_use_entry_kind",
		"secret_use_origin_example",
		"unset_variable",
		"prefix_assignment_unseen",
		"opaque_operation",
		"secret_variable_holder",
	} {
		if !strings.Contains(factsText, `"`+fact+`"`) {
			t.Errorf("host fact %q is not declared in OAR occurrence_facts.go", fact)
		}
	}
}

func TestSecretUsageForTurnRespectsOfferedTools_Card05(t *testing.T) {
	t.Parallel()
	var tcCmdOnly tools.ToolContext
	tcCmdOnly.Turn.TurnOfferedToolNames = []string{"command", "secret_generate"}
	usage := native.SecretUsageForTurn(tcCmdOnly, "GRAFANA_PASS")
	if !strings.Contains(usage, `"$GRAFANA_PASS"`) || !strings.Contains(usage, "command") {
		t.Fatalf("command-only usage should mention command and $GRAFANA_PASS: %q", usage)
	}
	if strings.Contains(usage, "verify") || strings.Contains(usage, "terminal") || strings.Contains(usage, "argument tools") {
		t.Fatalf("command-only usage must not name unoffered tools: %q", usage)
	}

	var tcEditOnly tools.ToolContext
	tcEditOnly.Turn.TurnOfferedToolNames = []string{"edit", "write", "secret_generate"}
	usageEdit := native.SecretUsageForTurn(tcEditOnly, "GRAFANA_PASS")
	if strings.Contains(usageEdit, "command") || strings.Contains(usageEdit, "verify") || strings.Contains(usageEdit, "terminal") {
		t.Fatalf("edit-only usage must not name unoffered command/verify/terminal: %q", usageEdit)
	}
	if !strings.Contains(usageEdit, "reference token") {
		t.Fatalf("edit-only usage should mention reference token: %q", usageEdit)
	}
}

func TestSecretGuidanceProfileMatrix_Card05(t *testing.T) {
	t.Parallel()
	eff := extpackstest.StockCatalog(t)
	profiles, err := sandbox.LoadToolProfilesWithCatalog(eff)
	contractcheck.FailErr(t, "load tool profiles", err)
	schemas, _, err := extpacks.LoadEffectiveToolSchemas(eff)
	contractcheck.FailErr(t, "load effective schemas", err)
	engine := bundledPromptEngine()
	byID := make(map[string]sandbox.ToolProfile, len(profiles))
	for _, p := range profiles {
		byID[p.ID] = p
	}

	// Assert projected secret_use.services descriptions across all four tools retain
	// a concrete HTTP origin example (Card 05 / Decision 037), and terminal_open.env
	// preserves the reference-vs-$NAME distinction.
	for _, toolName := range []string{"command", "verify", "terminal_open", "terminal_send"} {
		sc, ok := schemas.Tools[toolName]
		if !ok {
			t.Fatalf("schema %q missing from catalog", toolName)
		}
		props, _ := sc.Schema["properties"].(map[string]any)
		su, _ := props["secret_use"].(map[string]any)
		suProps, _ := su["properties"].(map[string]any)
		svcs, _ := suProps["services"].(map[string]any)
		desc, _ := svcs["description"].(string)
		if !strings.Contains(desc, "http://") {
			t.Errorf("%s secret_use.services description must include a concrete origin example, got %q", toolName, desc)
		}
		if toolName == "terminal_open" {
			envProp, _ := props["env"].(map[string]any)
			envDesc, _ := envProp["description"].(string)
			if !strings.Contains(envDesc, "{{paintedwolf-secret:") || !strings.Contains(envDesc, "$NAME") {
				t.Errorf("terminal_open.env description must preserve reference vs $NAME distinction, got %q", envDesc)
			}
		}
	}

	// Assert required shipped profiles all exist and render cleanly without skipping errors.
	requiredProfiles := []string{"coordinator", "implement", "plan_write_only"}
	for _, id := range requiredProfiles {
		profile, ok := byID[id]
		if !ok {
			t.Fatalf("required profile %q missing from catalog", id)
		}
		reader, err := prompts.NewReader(prompts.HostFacts{
			Profiles:  profiles,
			Schemas:   schemas,
			RootCount: 1,
		}, prompts.TurnProjection{
			ProfileID: profile.ID,
			Declared:  true,
		})
		contractcheck.FailErr(t, "NewReader for "+profile.ID, err)
		vars := reader.Facts()
		rendered, err := engine.Render(context.Background(), "units/managed-secret-tools", vars)
		contractcheck.FailErr(t, "render managed-secret-tools for "+profile.ID, err)
		if strings.Contains(rendered, "command.env") || strings.Contains(rendered, "verify.env") {
			t.Errorf("profile %q rendered forbidden env field: %q", profile.ID, rendered)
		}
		if strings.Contains(rendered, `services: ["{{paintedwolf-secret:`) {
			t.Errorf("profile %q rendered reference token inside secret_use example", profile.ID)
		}
		hasVarTool := profile.ToolAllowed("command") || profile.ToolAllowed("verify")
		if hasVarTool && !strings.Contains(rendered, `"$NAME"`) {
			t.Errorf("profile %q with command/verify must render variable form \"$NAME\": %q", profile.ID, rendered)
		}
		if !hasVarTool && strings.Contains(rendered, `"$NAME"`) {
			t.Errorf("profile %q without command/verify must not render variable form: %q", profile.ID, rendered)
		}
	}

	// Explicit synthetic matrices required by Card 05 / Decision 009:
	// 1. command + ask_user with external exec -> positive variable, secret.variable, KEY="$NAME"
	// 2. ask_user only (no command/verify) -> negative variable form, no KEY="$NAME"
	// 3. command with restricted external execution -> positive "$NAME", negative KEY="$NAME"
	// 4. variable-feature-absent build -> negative "$NAME", negative secret.variable, negative KEY="$NAME"
	cases := []struct {
		name           string
		vars           map[string]any
		wantContains   []string
		wantNotContain []string
	}{
		{
			name: "command_and_ask_user_with_external_exec",
			vars: map[string]any{
				"runner_secret_variable_tools": []string{"command"},
				"can_name_secret_variable":     true,
				"secret_process_env_admitted":  true,
				"can_ask_user_secret":          true,
				"profile_has_secret_generate":  true,
				"runner_secret_use_tools":      []string{"command"},
			},
			wantContains:   []string{`"$NAME"`, `KEY="$NAME" ./program`, `secret.variable`, `http://127.0.0.1:8080`},
			wantNotContain: []string{"command.env", "verify.env"},
		},
		{
			name: "ask_user_only_without_command",
			vars: map[string]any{
				"runner_secret_variable_tools": []string{},
				"can_name_secret_variable":     true,
				"secret_process_env_admitted":  false,
				"can_ask_user_secret":          true,
				"profile_has_secret_generate":  false,
				"runner_secret_use_tools":      []string{},
			},
			wantContains:   []string{`ask_user`, `{{paintedwolf-secret:`},
			wantNotContain: []string{`"$NAME"`, `KEY="$NAME"`, `secret_use.services`},
		},
		{
			name: "command_with_restricted_external_exec",
			vars: map[string]any{
				"runner_secret_variable_tools": []string{"command"},
				"can_name_secret_variable":     false,
				"secret_process_env_admitted":  false,
				"can_ask_user_secret":          false,
				"profile_has_secret_generate":  true,
				"runner_secret_use_tools":      []string{},
			},
			wantContains:   []string{`"$NAME"`, `auth/header/data flags`},
			wantNotContain: []string{`KEY="$NAME"`, `secret.variable`, `ask_user`},
		},
		{
			name: "variable_feature_absent_build",
			vars: map[string]any{
				"runner_secret_variable_tools": []string{},
				"can_name_secret_variable":     false,
				"secret_process_env_admitted":  false,
				"can_ask_user_secret":          true,
				"profile_has_secret_generate":  true,
				"runner_secret_use_tools":      []string{},
			},
			wantContains:   []string{`{{paintedwolf-secret:`, `secret_generate`},
			wantNotContain: []string{`"$NAME"`, `KEY="$NAME"`, `secret.variable`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rendered, err := engine.Render(context.Background(), "units/managed-secret-tools", tc.vars)
			contractcheck.FailErr(t, "render "+tc.name, err)
			for _, want := range tc.wantContains {
				if !strings.Contains(rendered, want) {
					t.Errorf("%s: expected %q in rendered unit:\n%s", tc.name, want, rendered)
				}
			}
			for _, forbid := range tc.wantNotContain {
				if strings.Contains(rendered, forbid) {
					t.Errorf("%s: forbidden %q appeared in rendered unit:\n%s", tc.name, forbid, rendered)
				}
			}
		})
	}
}
