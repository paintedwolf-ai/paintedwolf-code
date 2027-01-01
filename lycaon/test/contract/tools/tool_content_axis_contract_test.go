package contract

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestContentMutationFactHasOneSource(t *testing.T) {
	t.Parallel()
	cfg, err := nativemanifest.Load()
	contractcheck.FailErr(t, "load native manifest", err)

	catalog := cfg.ContentMutatingTools()
	if len(catalog) == 0 {
		t.Fatal("mutates_content axis is empty")
	}

	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	contractcheck.FailErr(t, "build conditions registry", err)

	for _, tool := range catalog {
		if !toolcontract.MutatesContent(tool) {
			t.Errorf("catalog names %q on mutates_content but the compiled axis does not", tool)
		}

		ok, err := reg.Evaluate("tool_is_write", conditions.EvalContext{ToolName: tool})
		contractcheck.FailErr(t, "evaluate tool_is_write for "+tool, err)
		if !ok {
			t.Errorf("condition tool_is_write is false for %q, which the catalog says authors content", tool)
		}
	}

	// Writing a path is not authoring its bytes, though file-changing operations
	// still satisfy tool_is_write through CapabilityFileChange.
	for _, tool := range []string{"copy", "move", "extract_archive", "mkdir", "chmod", "chown", "delete"} {
		if toolcontract.MutatesContent(tool) {
			t.Errorf("%q moves or stamps bytes without authoring them — it must not be on mutates_content", tool)
		}
		ok, err := reg.Evaluate("tool_is_write", conditions.EvalContext{ToolName: tool})
		contractcheck.FailErr(t, "evaluate tool_is_write for "+tool, err)
		if !ok {
			t.Errorf("condition tool_is_write is false for %q, which declares file_change", tool)
		}
	}
}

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

// An offered tool that changes a path declares when it does so. A retired
// operation runs as a command form, whose own effect the catalog declares.
func TestPathMutatingToolsDeclareTheirWrites(t *testing.T) {
	t.Parallel()
	cfg, err := nativemanifest.Load()
	contractcheck.FailErr(t, "load native manifest", err)
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	contractcheck.FailErr(t, "build conditions registry", err)
	for _, tool := range append(cfg.PathMutatingTools(), cfg.FileChanges.LandsWorkerFiles...) {
		if _, retired := toolcontract.Retired(tool); retired {
			continue
		}
		args := map[string]any{}
		if arg := cfg.FileChanges.WhenArg[tool]; arg != "" {
			args[arg] = "saved"
		}
		writes, err := reg.Evaluate("tool_is_write", conditions.EvalContext{ToolName: tool, ToolArgs: args})
		contractcheck.FailErr(t, "evaluate tool_is_write for "+tool, err)
		if !writes {
			t.Errorf("%q can change files, but no call of it is a write", tool)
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
