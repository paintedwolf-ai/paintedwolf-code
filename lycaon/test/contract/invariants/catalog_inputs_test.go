package invariants_test

import (
	"testing"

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

func TestShownRowInputs(t *testing.T) {
	const module = "github.com/lycaon/lycaon/"
	const relations = toolConfig + "record-relations.yaml"
	wire := map[string]string{
		"lycaon/pkg/api/result.go":       "package api\ntype ToolResult struct {\n\tNotes []string `json:\"notes,omitempty\"`\n\tDrafts []string `json:\"drafts\"`\n}\ntype Message struct { Kind string }\nconst KindCard = \"card\"\n",
		"lycaon/internal/prompt/tool.go": "package prompt\nimport \"" + module + "pkg/api\"\nfunc result(notes []string) *api.ToolResult { tr := &api.ToolResult{}; tr.Notes = notes; return tr }\nfunc card() api.Message { return api.Message{Kind: api.KindCard} }\n",
	}
	relation := func(chat string) string {
		return "relations:\n  notes:\n    write:\n      operations:\n        - id: notes.insert\n          chat: {" + chat + "}\n        - id: notes.drop\n          chat: {step: true}\n"
	}
	const rule = "chat-shows-record-rows-from-facts-the-host-states"
	checkInputs(t, catalogload.Family, []inputPair{
		catalogPair(rule, relations, 6, "notes.insert", relation("result: drafts"), relation("result: notes"), wire),
		catalogPair(rule, relations, 6, "notes.insert", relation("result: absent"), relation("result: notes"), wire),
		catalogPair(rule, relations, 6, "notes.insert", relation("message: letter"), relation("message: card"), wire),
	})
}
