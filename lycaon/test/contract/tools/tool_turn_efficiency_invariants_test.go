package contract

import (
	"path/filepath"
	"slices"
	"sort"
	"testing"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolschema"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// Catalog batch caps fit within the process-wide ceiling.
func TestToolBatchCapsStayWithinTheHostCeiling(t *testing.T) {
	t.Parallel()
	cfg, _ := loadToolEfficiencyCatalog(t)
	tools := sortedMapKeys(cfg.BatchConcurrencyLimit)
	if len(tools) == 0 {
		t.Fatal("native catalog has no batch caps — this contract is checking nothing")
	}
	for _, tool := range tools {
		limit := cfg.BatchConcurrencyLimit[tool]
		if limit < 2 || limit > spawn.MaxConcurrentToolCalls {
			t.Errorf("%s batch_concurrency_limit = %d, want 2..%d", tool, limit, spawn.MaxConcurrentToolCalls)
		}
		compiled, ok := toolcontract.Lookup(tool)
		if !ok {
			t.Errorf("%s has no compiled tool contract — run ./task codegen:native-tool-contracts", tool)
			continue
		}
		if compiled.BatchConcurrencyLimit != limit {
			t.Errorf("%s compiled batch cap = %d, catalog = %d — run ./task codegen:native-tool-contracts", tool, compiled.BatchConcurrencyLimit, limit)
		}
	}
}

// Durable job summary modes are optional and bounded.
func TestDurableJobSummaryModesStayOptionalAndBounded(t *testing.T) {
	t.Parallel()
	cfg, schemas := loadToolEfficiencyCatalog(t)
	var checked int
	for _, row := range cfg.ToolContractRows() {
		if row.Lifecycle != nativemanifest.LifecycleDurableJob {
			continue
		}
		meta, ok := schemas.ToolMeta(row.Tool)
		if !ok {
			continue
		}
		completion, ok := schemaProperty(meta.ArgsSchema, "completion")
		if !ok || !schemaEnumContains(completion, "enqueue") || !schemaEnumContains(completion, "summary") {
			continue
		}
		checked++
		if got := completion["default"]; got != "enqueue" {
			t.Errorf("%s.completion default = %v, want enqueue", row.Tool, got)
		}
		if schemaRequires(meta.ArgsSchema, "completion") {
			t.Errorf("%s.completion is required; durable jobs must remain non-blocking by omission", row.Tool)
		}

		timeout := requireSchemaProperty(t, meta.ArgsSchema, row.Tool, "timeout_ms")
		minimum, minOK := timeout["minimum"].(int)
		maximum, maxOK := timeout["maximum"].(int)
		defaultValue, defaultOK := timeout["default"].(int)
		if timeout["type"] != "integer" || !minOK || !maxOK || !defaultOK || minimum < 1 || maximum < minimum || defaultValue < minimum || defaultValue > maximum {
			t.Errorf("%s.timeout_ms must be a positive bounded integer with an in-range default; got %v", row.Tool, timeout)
		}
		if schemaRequires(meta.ArgsSchema, "timeout_ms") {
			t.Errorf("%s.timeout_ms is required; the host default must remain usable", row.Tool)
		}
		for _, arg := range []string{"completion", "timeout_ms"} {
			if !slices.Contains(cfg.Properties.GrantIdentityNeutralArgs[row.Tool], arg) {
				t.Errorf("%s.%s changes waiting or presentation, not authority; add it to grant_identity_neutral_args", row.Tool, arg)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no durable job exposes enqueue/summary completion modes — this contract is checking nothing")
	}
}

func loadToolEfficiencyCatalog(t *testing.T) (nativemanifest.Config, *toolschema.Config) {
	t.Helper()
	cfg, err := nativemanifest.Load()
	contractcheck.FailErr(t, "load native tool manifest", err)
	schemas, err := toolschema.LoadSchemaDir(filepath.Join(
		contractcheck.RepoRoot(t), "lycaon", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	contractcheck.FailErr(t, "load native tool schemas", err)
	return cfg, schemas
}

func sortedMapKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func requireSchemaProperty(t *testing.T, schema map[string]any, tool, property string) map[string]any {
	t.Helper()
	value, ok := schemaProperty(schema, property)
	if !ok {
		t.Fatalf("%s invocation metadata names absent schema property %q", tool, property)
	}
	return value
}

func schemaProperty(schema map[string]any, property string) (map[string]any, bool) {
	properties, _ := schema["properties"].(map[string]any)
	value, ok := properties[property].(map[string]any)
	return value, ok
}

func schemaRequires(schema map[string]any, property string) bool {
	required, _ := schema["required"].([]any)
	for _, value := range required {
		if value == property {
			return true
		}
	}
	return false
}

func schemaEnumContains(property map[string]any, want string) bool {
	values, _ := property["enum"].([]any)
	return slices.Contains(values, any(want))
}
