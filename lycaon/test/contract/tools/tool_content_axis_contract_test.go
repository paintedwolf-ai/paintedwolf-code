package contract

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// A call that names the destination its tool declares changes files, and only such a call.
func TestCallsThatNameAFileDestinationAreWrites(t *testing.T) {
	t.Parallel()
	cfg, schemas := loadToolEfficiencyCatalog(t)
	contractcheck.FailErr(t, "validate tool contracts", cfg.ValidateToolContracts())
	if len(cfg.FileChanges.WhenArg) == 0 {
		t.Fatal("file_changes.when_arg is empty")
	}
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	contractcheck.FailErr(t, "build conditions registry", err)
	for _, tool := range sortedMapKeys(cfg.FileChanges.WhenArg) {
		arg := cfg.FileChanges.WhenArg[tool]
		meta, ok := schemas.ToolMeta(tool)
		if !ok {
			t.Fatalf("%s has no schema", tool)
		}
		requireSchemaProperty(t, meta.ArgsSchema, tool, arg)
		if schemaRequires(meta.ArgsSchema, arg) {
			t.Errorf("%s.%s is required, so every call changes files", tool, arg)
		}
		if !slices.Contains(cfg.PathMutatingTools(), tool) {
			t.Errorf("%q can change files but is absent from mutates_path", tool)
		}
		for _, call := range []struct {
			args map[string]any
			want bool
		}{
			{nil, false}, {map[string]any{arg: "  "}, false}, {map[string]any{arg: "saved"}, true},
		} {
			got, err := reg.Evaluate("tool_is_write", conditions.EvalContext{ToolName: tool, ToolArgs: call.args})
			contractcheck.FailErr(t, "evaluate tool_is_write for "+tool, err)
			if got != call.want {
				t.Errorf("%s with %v: tool_is_write = %t, want %t", tool, call.args, got, call.want)
			}
		}
	}
}

func TestContentAxisIsContainedInPathAxis(t *testing.T) {
	t.Parallel()
	cfg, err := nativemanifest.Load()
	contractcheck.FailErr(t, "load native manifest", err)

	pathMutating := cfg.PathMutatingTools()
	for _, tool := range cfg.ContentMutatingTools() {
		if !contractcheck.ContainsString(pathMutating, tool) {
			t.Errorf("%q authors file content but is absent from mutates_path", tool)
		}
	}
	if len(cfg.ContentMutatingTools()) >= len(pathMutating) {
		t.Fatal("mutates_content must stay strictly narrower than mutates_path")
	}
}
