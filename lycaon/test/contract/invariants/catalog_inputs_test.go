package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/catalogload"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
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
		catalogPair("tool-schemas-describe-their-tool", toolSchemas+"added.yaml", 1, "added", "description: Scan", tool, nil),
		{
			name: "scan-tool-catalog-enums-match-the-wire", input: toolSchemas + "scan_pack.yaml",
			valid: pack + "]}}}}", invalid: pack + ", unknown]}}}}",
			files: map[string]string{
				"lycaon/internal/scan/categories.go": "package scan\nconst CategoryAll = \"all\"\n",
				"lycaon/pkg/api/scan.go": "package api\ntype ScanCategory string\ntype FindingLevel string\n" +
					"var allScanCategoryValues = []ScanCategory{\"" + strings.Join(categories[1:], `", "`) + "\"}\n" +
					"var allFindingLevelValues = []FindingLevel{\"" + strings.Join(levels, `", "`) + "\"}\n" +
					"func AllScanCategoryValues() []ScanCategory { return append([]ScanCategory(nil), allScanCategoryValues...) }\n" +
					"func AllFindingLevelValues() []FindingLevel { return append([]FindingLevel(nil), allFindingLevelValues...) }\n",
				toolSchemas + "scan_query.yaml": "schema: {properties: {level: {enum: [" + strings.Join(levels, ", ") + "]}}}",
			},
			sites: []invariants.Finding{{Call: "agree_1", Name: "only_in_registered", File: toolSchemas + "scan_pack.yaml", Line: 1, Key: "unknown"}},
		},
	})
}

func TestProviderInputs(t *testing.T) {
	const providers = hostConfig + "providers.yaml"
	const retry = "providers:\n  - id: custom\n    http_retry: {statuses: [429]"
	const kind = "providers:\n  - {id: anthropic, kind: anthropic, base_url: 'https://api.anthropic.com/v1', api_key_env: ANTHROPIC_API_KEY"
	const capacity = "provider_capacity:\n  retry: {window_ms: 300000, initial_backoff_ms: 2000, max_backoff_ms: 60000}\n  cooldown: {overloaded_ms: 30000, silent_ms: 60000}\n"
	checkInputs(t, catalogload.Family, []inputPair{
		catalogPair("bundled-providers-ship-kind-templates", providers, 2, "anthropic", kind+", models: [{id: claude}]}\n", kind+"}\n", map[string]string{
			"lycaon/internal/llm/config.go": "package llm\nfunc LoadProviderConfig() {}\n",
		}),
		catalogPair("bundled-providers-declare-http-retry", providers, 2, "custom", retry+"}\n"+capacity, retry+", capacity: {statuses: [503]}}\n"+capacity, map[string]string{
			"lycaon/internal/llm/providerretry/config.go": "package providerretry\nfunc ValidateHTTPRetry() {}\n",
		}),
	})
}

func TestScanToolCatalogEnumsReadSelectedCorpus(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, catalogload.Family, "scan-tool-catalog-enums-match-the-wire")
	corpus := invariantstest.Fixture(t, map[string]string{
		"lycaon/internal/scan/categories.go": `package scan
const CategoryAll = "everything"
`,
		"lycaon/pkg/api/scan.go": `package api
type ScanCategory string
type FindingLevel string
const (
	ScanCategoryAlpha ScanCategory = "alpha"
	FindingLevelSevere FindingLevel = "severe"
)
var allScanCategoryValues = []ScanCategory{ScanCategoryAlpha}
var allFindingLevelValues = []FindingLevel{FindingLevelSevere}
func AllScanCategoryValues() []ScanCategory { return append([]ScanCategory(nil), allScanCategoryValues...) }
func AllFindingLevelValues() []FindingLevel { return append([]FindingLevel(nil), allFindingLevelValues...) }
`,
		toolSchemas + "scan_pack.yaml":  "schema: {properties: {categories: {items: {enum: [everything, alpha]}}}}\n",
		toolSchemas + "scan_query.yaml": "schema: {properties: {level: {enum: [severe]}}}\n",
	})
	invariantstest.Expect(t, invariants.Evaluate(corpus, rule), invariantstest.Passes, 0)
}
