package toolvocabtest_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestExtractToolDescriptionsDistinguishesProvenanceAndWalksSchemas(t *testing.T) {
	eff, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "load catalog for consumers", err)
	schemas, _, err := extpacks.LoadEffectiveToolSchemas(eff)
	testutil.FailErr(t, "load effective tool schemas", err)

	cmdDecl, ok := schemas.ToolMeta("command")
	if !ok {
		t.Fatal("missing command tool schema")
	}
	cmdBase := tools.ToolMeta{
		Name:               "command",
		Description:        cmdDecl.Description,
		DescriptionEffects: cmdDecl.DescriptionEffects,
		ArgsSchema:         cmdDecl.ArgsSchema,
	}

	readOnlyMeta := toolexecution.ProjectCommandMeta(cmdBase, 0, true, false)
	fullEffects, err := toolcontract.NewCommandEffects(
		toolcontract.CommandMutation,
		toolcontract.CommandExternalExec,
		toolcontract.CommandNetworkEgress,
	)
	testutil.FailErr(t, "build full command effects", err)
	fullMeta := toolexecution.ProjectCommandMeta(cmdBase, fullEffects, false, true)

	readOnlyHost := toolvocabtest.HostAuthoredToolDescriptions([]tools.ToolMeta{readOnlyMeta})
	if len(readOnlyHost) == 0 {
		t.Fatal("expected projected command descriptions")
	}
	for _, d := range readOnlyHost {
		if d.FieldPath == "capability_request" || strings.HasPrefix(d.FieldPath, "capability_request.") {
			t.Fatalf("read-only projected command schema leaked capability_request description at %q", d.FieldPath)
		}
		if d.FieldPath == "" && strings.Contains(d.Text, "external --") {
			t.Fatalf("externalHidden command description leaked external selector: %q", d.Text)
		}
	}

	fullHost := toolvocabtest.HostAuthoredToolDescriptions([]tools.ToolMeta{fullMeta})
	foundCapReq := false
	foundTopDesc := false
	for _, d := range fullHost {
		if d.FieldPath == "" {
			foundTopDesc = true
		}
		if d.FieldPath == "capability_request" || strings.HasPrefix(d.FieldPath, "capability_request.") {
			foundCapReq = true
		}
	}
	if !foundTopDesc || !foundCapReq {
		t.Fatalf("full command projection missing top description (%v) or capability_request (%v)", foundTopDesc, foundCapReq)
	}

	mcpOnlyMeta := tools.ToolMeta{
		Name:              "mcp_github_issue_read",
		Source:            tools.ToolSourceMCP,
		UntrustedMetadata: false,
		Description:       "External MCP description naming `nonexistent_tool`.",
		ArgsSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"filters": map[string]any{
					"type":        "array",
					"description": "Filter list.",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"kind": map[string]any{"type": "string", "description": "Nested item kind."},
						},
					},
				},
			},
			"anyOf": []any{
				map[string]any{"description": "First branch."},
			},
		},
	}
	untrustedOnlyMeta := tools.ToolMeta{
		Name:              "external_untrusted_tool",
		UntrustedMetadata: true,
		Description:       "Untrusted non-MCP description.",
		ArgsSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "Untrusted query."},
			},
		},
	}

	combined := toolvocabtest.ExtractToolDescriptions([]tools.ToolMeta{readOnlyMeta, mcpOnlyMeta, untrustedOnlyMeta})
	sawExternalTop := false
	sawNestedItem := false
	sawAnyOf := false
	sawUntrustedTop := false
	for _, entry := range combined {
		if entry.Tool == "mcp_github_issue_read" {
			if entry.HostAuthored() {
				t.Fatalf("MCP-only tool entry marked host-authored: %+v", entry)
			}
			switch entry.FieldPath {
			case "":
				sawExternalTop = true
			case "filters.items.kind":
				sawNestedItem = true
			case "anyOf[0]":
				sawAnyOf = true
			}
		}
		if entry.Tool == "external_untrusted_tool" {
			if entry.HostAuthored() {
				t.Fatalf("UntrustedMetadata-only tool entry marked host-authored: %+v", entry)
			}
			if entry.FieldPath == "" {
				sawUntrustedTop = true
			}
		}
	}
	if !sawExternalTop || !sawNestedItem || !sawAnyOf || !sawUntrustedTop {
		t.Fatalf("missing expected external schema descriptions: top=%v nested=%v anyOf=%v untrusted=%v", sawExternalTop, sawNestedItem, sawAnyOf, sawUntrustedTop)
	}

	hostOnly := toolvocabtest.HostAuthoredToolDescriptions([]tools.ToolMeta{readOnlyMeta, mcpOnlyMeta, untrustedOnlyMeta})
	for _, entry := range hostOnly {
		if entry.Tool == "mcp_github_issue_read" || entry.Tool == "external_untrusted_tool" || !entry.HostAuthored() {
			t.Fatalf("HostAuthoredToolDescriptions included external entry: %+v", entry)
		}
	}
}

func TestHistoricalObservationRejectsAgentNamesAsRecordFields(t *testing.T) {
	vocab, err := toolvocabtest.StockBacktickVocab()
	testutil.FailErr(t, "load backtick vocab", err)
	evalCtx := toolvocabtest.ClaimEvaluationContext{Vocab: vocab}

	validBlock := toolvocabtest.ClaimBlock{
		Label:   "valid-record-fields",
		Subject: toolvocabtest.SubjectHistoricalObservation(api.MessageOriginHost),
		Text:    "Observed `receipt.tool`, `proof_json.changed_paths`, `proof_json.visual_artifact_ids`, and `report_json.summary`.",
	}
	if violations := toolvocabtest.EvaluateClaimBlock(evalCtx, validBlock); len(violations) != 0 {
		t.Fatalf("valid record fields rejected: %+v", violations)
	}

	for _, invalidClaim := range []string{"receipt.implementer", "proof_json.implementer", "report_json.implementer"} {
		block := toolvocabtest.ClaimBlock{
			Label:   "agent-name-as-field",
			Subject: toolvocabtest.SubjectHistoricalObservation(api.MessageOriginHost),
			Text:    "Observed `" + invalidClaim + "`.",
		}
		violations := toolvocabtest.EvaluateClaimBlock(evalCtx, block)
		if len(violations) != 1 || violations[0].Claim != invalidClaim {
			t.Fatalf("%s: violations = %+v, want 1 violation for %q", invalidClaim, violations, invalidClaim)
		}
	}
}
