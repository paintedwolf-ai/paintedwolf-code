package llm

import (
	"fmt"

	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
)

// ProviderCatalogDiagnosticCode identifies a non-fatal local settings issue
// recorded while loading providers.local.yaml.
type ProviderCatalogDiagnosticCode string

const (
	// DiagnosticLegacyModelMatchRule records that a local model rule still uses
	// the retired `match:` key and was skipped during catalog reload.
	DiagnosticLegacyModelMatchRule ProviderCatalogDiagnosticCode = "legacy_model_match_rule"
)

// ProviderCatalogDiagnostic is a typed settings diagnostic emitted when a
// durable local provider configuration entry is skipped during catalog load.
type ProviderCatalogDiagnostic struct {
	Code    ProviderCatalogDiagnosticCode
	Table   string
	Index   int
	Message string
}

func filterLocalThinkingRules(rules []modelinfo.ThinkingRule) ([]modelinfo.ThinkingRule, []ProviderCatalogDiagnostic) {
	kept := make([]modelinfo.ThinkingRule, 0, len(rules))
	var diags []ProviderCatalogDiagnostic
	for i, rule := range rules {
		if len(rule.LegacyMatch) > 0 {
			diags = append(diags, legacyMatchDiagnostic("model_thinking", i))
			continue
		}
		kept = append(kept, rule)
	}
	return kept, diags
}

func filterLocalCutoffRules(rules []CutoffRule) ([]CutoffRule, []ProviderCatalogDiagnostic) {
	kept := make([]CutoffRule, 0, len(rules))
	var diags []ProviderCatalogDiagnostic
	for i, rule := range rules {
		if len(rule.LegacyMatch) > 0 {
			diags = append(diags, legacyMatchDiagnostic("model_cutoff", i))
			continue
		}
		kept = append(kept, rule)
	}
	return kept, diags
}

func filterLocalPromptCacheRules(rules []providerprofile.PromptCacheRule) ([]providerprofile.PromptCacheRule, []ProviderCatalogDiagnostic) {
	kept := make([]providerprofile.PromptCacheRule, 0, len(rules))
	var diags []ProviderCatalogDiagnostic
	for i, rule := range rules {
		if len(rule.LegacyMatch) > 0 {
			diags = append(diags, legacyMatchDiagnostic("model_prompt_cache", i))
			continue
		}
		kept = append(kept, rule)
	}
	return kept, diags
}

func legacyMatchDiagnostic(table string, index int) ProviderCatalogDiagnostic {
	return ProviderCatalogDiagnostic{
		Code:    DiagnosticLegacyModelMatchRule,
		Table:   table,
		Index:   index,
		Message: fmt.Sprintf("local %s[%d] uses retired match:; replace with models: or prefixes: (rule skipped)", table, index),
	}
}

func collectProviderNamespaces(providers []ProviderEntry) []modelinfo.ModelIDNamespace {
	out := make([]modelinfo.ModelIDNamespace, 0, len(providers))
	for _, p := range providers {
		if p.ModelIDNamespace != modelinfo.ModelIDNamespaceNone {
			out = append(out, p.ModelIDNamespace)
		}
	}
	return out
}
