package contract

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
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
		if !oar.IsDeclaredFact(fact) {
			t.Errorf("host fact %q is not declared in OAR host_facts", fact)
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
	profiles, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "load tool profiles", err)
	engine := bundledPromptEngine()
	for _, profile := range profiles {
		if profile.ID == "" {
			continue
		}
		reader, err := prompts.NewReader(prompts.HostFacts{}, prompts.TurnProjection{
			ProfileID: profile.ID,
			Declared:  true,
		})
		if err != nil {
			continue
		}
		vars := reader.Facts()
		for _, tmpl := range []string{
			"shared/units/managed-secret-tools.md",
			"shared/units/secure-by-default-run.md",
			"shared/units/secure-by-default-read.md",
			"shared/units/secure-by-default.md",
			"skills/use-secrets-without-reading-them/SKILL.md",
		} {
			rendered, err := engine.Render(context.Background(), tmpl, vars)
			contractcheck.FailErr(t, "render "+tmpl+" for "+profile.ID, err)
			if strings.Contains(rendered, "command.env") || strings.Contains(rendered, "verify.env") {
				t.Errorf("profile %q (%s) rendered forbidden env field", profile.ID, tmpl)
			}
			if strings.Contains(rendered, `services: ["{{paintedwolf-secret:`) {
				t.Errorf("profile %q (%s) rendered reference token inside secret_use example", profile.ID, tmpl)
			}
			if !profile.ToolAllowed("command") && !profile.ToolAllowed("verify") && strings.Contains(rendered, `"$NAME"`) {
				t.Errorf("profile %q (%s) without command/verify rendered variable form", profile.ID, tmpl)
			}
		}
	}
}
