package contract

import (
	"path/filepath"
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
