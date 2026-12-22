package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/catalogload"
)

const (
	configRoot   = "lycaon/config/"
	platformPack = configRoot + "packs/painted-wolf/platform/"
	hostConfig   = platformPack + "host/"
	toolConfig   = platformPack + "tools/"
	toolSchemas  = toolConfig + "schemas/"
)

func catalogPair(name, input string, line int, key, bad, good string, support map[string]string) inputPair {
	return inputPair{
		name: name, files: support, input: input, invalid: bad, valid: good,
		sites: []invariants.Finding{{File: input, Line: line, Key: key}},
	}
}

func TestCatalogInputs(t *testing.T) {
	const scopes = hostConfig + "path-scopes.yaml"
	const scanners = configRoot + "runtime/scanners/scanners.yaml"
	const binaries = "licensing/bundled-binaries.yaml"
	const scanner = "scanners:\n  - {id: lint, categories: [lint], driver: internal"
	const tool = "description: Scan\nschema: {type: object}\n"
	const chrome = "binaries:\n  - {name: opengrep, artifact: opengrep}\n  - {name: chrome-headless-shell, version: '1', license: BSD"
	levels := []string{}
	for _, v := range api.AllFindingLevelValues() {
		levels = append(levels, string(v))
	}
	categories := []string{"all"}
	for _, v := range api.AllScanCategoryValues() {
		categories = append(categories, string(v))
	}
	pack := "schema: {properties: {categories: {items: {enum: [" + strings.Join(categories, ", ")
	checkInputs(t, catalogload.Family, []inputPair{
		catalogPair("config-yaml-is-syntactically-valid", scopes, 1, "yaml", "scopes: [", "scopes: {}", nil),
		catalogPair("config-yaml-parses-strictly-against-its-type", scopes, 1, "path-scopes", "scopse: {}", "scopes: {}", map[string]string{
			toolConfig + "profiles/basic.yaml": "id: basic", toolConfig + "lycaon-tools.yaml": "{}",
			toolConfig + "native-tools.yaml": "{}", platformPack + "agents/prompts/_persona-contract.yaml": "{}",
			platformPack + "policy/start.yaml": "{}", hostConfig + "user-notices/test.yaml": "{}",
			hostConfig + "compose-policy.yaml": "{}", hostConfig + "prompt-budgets.yaml": "{}",
		}),
		catalogPair("scanner-config-loads", scanners, 2, "scanner:lint", scanner+"}", scanner+", impl: lint}", map[string]string{
			"lycaon/internal/scan/catalog/config.go": "package catalog\nfunc LoadScannerConfig() {}\n",
		}),
		catalogPair("bundled-binaries-are-attributed", binaries, 3, "binary:chrome-headless-shell", chrome+"}", chrome+", source_path: chrome}", nil),
		catalogPair("scan-tools-are-catalog-owned", toolSchemas+"scan_pack.yaml", 1, "scan_pack", "description: Scan", tool, map[string]string{
			toolSchemas + "scan_list.yaml": tool, toolSchemas + "scan_summary.yaml": tool,
			toolSchemas + "scan_query.yaml": tool, toolSchemas + "scan_compare.yaml": tool,
		}),
		catalogPair("scan-tool-catalog-enums-match-the-wire", toolSchemas+"scan_pack.yaml", 1, "unknown", pack+", unknown]}}}}", pack+"]}}}}", map[string]string{
			"lycaon/pkg/api/scan.go":        "package api\nfunc AllScanCategoryValues() {}\nfunc AllFindingLevelValues() {}\n",
			toolSchemas + "scan_query.yaml": "schema: {properties: {level: {enum: [" + strings.Join(levels, ", ") + "]}}}",
		}),
	})
}

func TestProviderInputs(t *testing.T) {
	const providers = hostConfig + "providers.yaml"
	const retry = "providers:\n  - id: custom\n    http_retry: {statuses: [429]"
	const kinds = `providers:
  - {id: anthropic, kind: anthropic, label: Anthropic, base_url: 'https://api.anthropic.com/v1', api_key_env: ANTHROPIC_API_KEY}
  - {id: together, kind: together, base_url: 'https://api.together.xyz/v1', api_key_env: TOGETHER_API_KEY}
  - {id: doubleword, kind: doubleword, label: Doubleword, base_url: 'https://api.doubleword.ai/v1', api_key_env: DOUBLEWORD_API_KEY}
  - {id: azure, kind: azure, api_key_env: AZURE_OPENAI_API_KEY}
  - {id: bedrock, kind: bedrock, ambient_auth: aws-sdk-chain, api_key_env: AWS_BEARER_TOKEN_BEDROCK}
  - {id: vertex, kind: vertex, ambient_auth: google-adc}
  - {id: vertex-express, kind: vertex-express, base_url: 'https://aiplatform.googleapis.com/v1', api_key_env: GOOGLE_API_KEY}
  - {id: cerebras, kind: cerebras, base_url: 'https://api.cerebras.ai/v1', api_key_env: CEREBRAS_API_KEY, label: Cerebras, reasoning_wire: reasoning_content}
  - {id: cloudflare-workers-ai, kind: cloudflare-workers-ai, base_url: 'https://api.cloudflare.com/client/v4/accounts/YOUR_ACCOUNT_ID/ai/v1', api_key_env: CLOUDFLARE_API_TOKEN, label: Cloudflare Workers AI}
  - {id: deepinfra, kind: deepinfra, base_url: 'https://api.deepinfra.com/v1/openai', api_key_env: DEEPINFRA_API_KEY, label: DeepInfra, reasoning_wire: reasoning_content}
  - {id: gemini, kind: gemini, base_url: 'https://generativelanguage.googleapis.com/v1beta/openai', api_key_env: GEMINI_API_KEY}
  - {id: mistral, kind: mistral, base_url: 'https://api.mistral.ai/v1', api_key_env: MISTRAL_API_KEY, label: Mistral}
`
	checkInputs(t, catalogload.Family, []inputPair{
		catalogPair("bundled-providers-ship-kind-templates", providers, 2, "anthropic", strings.Replace(kinds, "Anthropic", "Mismatch", 1), kinds, map[string]string{
			"lycaon/internal/llm/config.go": "package llm\nfunc LoadProviderConfig() {}\n",
		}),
		catalogPair("bundled-providers-declare-http-retry", providers, 2, "custom", retry+"}", retry+", capacity: {statuses: [503]}}", map[string]string{
			"lycaon/internal/llm/providerretry/config.go": "package providerretry\nfunc ValidateHTTPRetry() {}\n",
		}),
	})
}
