package toolvocabtest_test

import (
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
)

func TestCheckPlainToolArgsControlAndBoundaries(t *testing.T) {
	schemas, err := toolvocabtest.StockToolSchemas()
	testutil.FailErr(t, "load stock tool schemas", err)

	// Control: putting `command background:true` back must fail.
	controlText := "Start its server with command background:true and pass process_handle."
	viols := toolvocabtest.CheckPlainToolArgs("schemas/capture_page.yaml", controlText, schemas)
	if len(viols) != 1 {
		t.Fatalf("expected 1 violation for control text, got %+v", viols)
	}
	if viols[0].Tool != "command" || viols[0].Field != "background" || viols[0].Line != 1 {
		t.Fatalf("unexpected violation: %+v", viols[0])
	}
	formatted := toolvocabtest.FormatPlainToolArgViolations(viols)
	if !strings.Contains(formatted, "schemas/capture_page.yaml:1:") || !strings.Contains(formatted, "background") {
		t.Fatalf("unexpected formatted diagnostic: %q", formatted)
	}

	// Declared fields, English colons with space, URLs, fenced code blocks, and
	// adjacent Jinja branches must not trigger false positives.
	cleanSamples := []struct {
		name string
		text string
	}{
		{"declared colon arg", "Run command until_complete:false when starting a server."},
		{"declared equals arg", "Call watch_control operation=set_delivery on an active watch."},
		{"english colon with space", "Invalid command syntax: close the quote before retrying."},
		{"url scheme", "Use read https://example.com/docs for reference."},
		{"jinja branch boundary", "{% if paintedwolf.can_update_progress %}retry update_progress{% else %}Branch on Code{% endif %}"},
		{"fenced code block", "```sh\ncommand background:true\n```"},
	}
	for _, tc := range cleanSamples {
		t.Run(tc.name, func(t *testing.T) {
			if got := toolvocabtest.CheckPlainToolArgs(tc.name, tc.text, schemas); len(got) != 0 {
				t.Fatalf("expected 0 violations for %q, got %+v", tc.text, got)
			}
		})
	}

<<<<<<< HEAD
	t.Run("nested properties array items defs and combinators", func(t *testing.T) {
		nestedSchemas := map[string]map[string]any{
			"my_tool": {
				"type": "object",
				"properties": map[string]any{
					"nested": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"nested_field": map[string]any{"type": "string"},
						},
					},
					"entries": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"item_field": map[string]any{"type": "integer"},
							},
						},
					},
				},
				"$defs": map[string]any{
					"ref_obj": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"def_field": map[string]any{"type": "boolean"},
						},
					},
				},
				"definitions": map[string]any{
					"legacy_obj": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"legacy_def_field": map[string]any{"type": "string"},
						},
					},
				},
				"oneOf": []any{
					map[string]any{
						"type": "object",
						"properties": map[string]any{
							"branch_field": map[string]any{"type": "string"},
						},
					},
				},
			},
		}
		allowed := "Use my_tool nested_field:ok, my_tool item_field=1, my_tool def_field:true, my_tool legacy_def_field=x, and my_tool branch_field:y."
		if got := toolvocabtest.CheckPlainToolArgs("nested.md", allowed, nestedSchemas); len(got) != 0 {
			t.Fatalf("expected 0 violations for flattened nested schema fields, got %+v", got)
		}
		rejected := toolvocabtest.CheckPlainToolArgs("nested.md", "Avoid my_tool ref_obj:bad and my_tool undeclared_field=1.", nestedSchemas)
		if len(rejected) != 2 || rejected[0].Field != "ref_obj" || rejected[1].Field != "undeclared_field" {
			t.Fatalf("expected violations for def name and undeclared field, got %+v", rejected)
		}
	})
=======
	nestedSchemas := map[string]map[string]any{
		"demo": {
			"type": "object",
			"properties": map[string]any{
				"top": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"nested_only": map[string]any{"type": "string"},
					},
				},
			},
		},
	}
	if got := toolvocabtest.CheckPlainToolArgs("nested.md", "Call demo nested_only:value.", nestedSchemas); len(got) != 1 || got[0].Field != "nested_only" {
		t.Fatalf("nested property accepted as top-level arg: %+v", got)
	}
	if got := toolvocabtest.CheckPlainToolArgs("slash.md", "Call demo missing:/etc/hosts.", nestedSchemas); len(got) != 1 || got[0].Field != "missing" {
		t.Fatalf("non-URL slash value was skipped: %+v", got)
	}
>>>>>>> a9fbfe5c7d5 (fix(toolvocabtest): scope plain tool args to top-level schema properties and URL schemes only)
}

func TestPlainToolArgsCorpusClean(t *testing.T) {
	eff, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "load catalog for consumers", err)
	cfg, _, err := extpacks.LoadEffectiveToolSchemas(eff)
	testutil.FailErr(t, "load effective tool schemas", err)
	schemas := toolvocabtest.SchemasFromConfig(cfg)

	var all []toolvocabtest.PlainToolArgViolation

	// 1. Host-authored tool and schema descriptions via the product's schema loader.
	toolNames := make([]string, 0, len(cfg.Tools))
	for name := range cfg.Tools {
		toolNames = append(toolNames, name)
	}
	sort.Strings(toolNames)
	metas := make([]tools.ToolMeta, 0, len(toolNames))
	for _, name := range toolNames {
		if m, ok := cfg.ToolMeta(name); ok {
			metas = append(metas, tools.ToolMeta{
				Name:               m.Name,
				Description:        m.Description,
				DescriptionEffects: m.DescriptionEffects,
				ArgsSchema:         m.ArgsSchema,
			})
			for effectKey, effectText := range m.DescriptionEffects {
				source := "tool:" + m.Name + ".description_effects." + effectKey
				all = append(all, toolvocabtest.CheckPlainToolArgs(source, effectText, schemas)...)
			}
		}
	}
	for _, desc := range toolvocabtest.HostAuthoredToolDescriptions(metas) {
		source := "tool:" + desc.Tool
		if desc.FieldPath != "" {
			source += "." + desc.FieldPath
		}
		all = append(all, toolvocabtest.CheckPlainToolArgs(source, desc.Text, schemas)...)
	}

	// 2. Stock OAR policy rules via the product's OAR loader.
	loader, err := oar.NewLoader(filepath.Join("..", "..", "..", "..", "schemas"))
	testutil.FailErr(t, "oar.NewLoader", err)
	rs, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "LoadEffectivePolicy", err)
	for _, rule := range rs.All() {
		fields := []struct {
			name string
			text string
		}{
			{"what", rule.Copy.What},
			{"cause", rule.Copy.Cause},
			{"why", rule.Copy.Why},
			{"fix", rule.Copy.Fix},
			{"instead", rule.Copy.Instead},
		}
		for _, f := range fields {
			source := "policy:" + rule.ID + "." + f.name
			all = append(all, toolvocabtest.CheckPlainToolArgs(source, f.text, schemas)...)
		}
	}

	// 3. Rendered worker personas and coordinator prompts via the product's prompt template engine.
	contract, err := prompts.LoadPersonaContractWithCatalog(eff)
	testutil.FailErr(t, "load persona contract", err)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{Catalog: eff})
	policyVars := spawn.PolicyTemplateVars()
	agentIDs := make([]string, 0, len(contract.Agents))
	for id := range contract.Agents {
		agentIDs = append(agentIDs, id)
	}
	sort.Strings(agentIDs)
	for _, id := range agentIDs {
		reader, rErr := prompts.DeclaredReader(eff, id)
		testutil.FailErr(t, "declared reader "+id, rErr)
		rendered, renErr := prompts.RenderPersona(t.Context(), engine, id, reader, policyVars)
		testutil.FailErr(t, "render persona "+id, renErr)
		all = append(all, toolvocabtest.CheckPlainToolArgs("agent:"+id, rendered, schemas)...)
	}
	coordReader, err := prompts.DeclaredReader(eff, "coordinator")
	testutil.FailErr(t, "declared reader coordinator", err)
	coordVars, err := prompts.Vars(coordReader, policyVars)
	testutil.FailErr(t, "coordinator prompt vars", err)
	for _, tmpl := range []string{"agents/coordinator-core.md", "agents/coordinator-surface-ask.md"} {
		rendered, renErr := engine.Render(t.Context(), tmpl, coordVars)
		testutil.FailErr(t, "render "+tmpl, renErr)
		all = append(all, toolvocabtest.CheckPlainToolArgs("prompt:"+tmpl, rendered, schemas)...)
	}

	if len(all) > 0 {
		t.Fatalf("plain tool argument violations in host-authored corpus:\n%s", toolvocabtest.FormatPlainToolArgViolations(all))
	}
}
