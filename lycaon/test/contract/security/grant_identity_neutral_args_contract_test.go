package contract

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolscope"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// An argument named in grant_identity_neutral_args but absent from the tool's
// schema silently does nothing: the grant keeps hashing the real argument and the
// human keeps re-answering the same action. Bind the catalog to the schema.
func TestGrantIdentityNeutralArgsExistInToolSchemas(t *testing.T) {
	t.Parallel()
	cfg, err := nativemanifest.Load()
	contractcheck.FailErr(t, "nativemanifest.Load", err)
	if len(cfg.Properties.GrantIdentityNeutralArgs) == 0 {
		t.Fatal("grant_identity_neutral_args is empty — the grant identity hashes every argument again")
	}
	schemas, err := toolschema.LoadSchemaDirWithOperations(filepath.Join(
		contractcheck.RepoRoot(t), "lycaon", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	contractcheck.FailErr(t, "load tool schemas", err)

	for _, row := range cfg.GrantIdentityNeutralArgRows() {
		meta, ok := schemas.ToolMeta(row.Tool)
		if !ok {
			t.Errorf("grant_identity_neutral_args names %q, which has no tool schema", row.Tool)
			continue
		}
		properties, _ := meta.ArgsSchema["properties"].(map[string]any)
		for _, arg := range row.Args {
			if _, present := properties[arg]; !present {
				t.Errorf("%s schema has no %q property — the neutral-argument entry is dead", row.Tool, arg)
			}
		}
	}
}

// The compiled table is what GrantKey reads; a codegen skew would ship a policy
// nobody wrote.
func TestGrantIdentityNeutralArgsCompileFromTheCatalog(t *testing.T) {
	t.Parallel()
	cfg, err := nativemanifest.Load()
	contractcheck.FailErr(t, "nativemanifest.Load", err)
	for _, row := range cfg.GrantIdentityNeutralArgRows() {
		compiled := toolcontract.GrantIdentityNeutralArgs(row.Tool)
		if len(compiled) != len(row.Args) {
			t.Errorf("%s: catalog has %d neutral arguments, compiled table has %d — run ./task codegen:native-tool-contracts",
				row.Tool, len(row.Args), len(compiled))
			continue
		}
		for i, arg := range row.Args {
			if compiled[i] != arg {
				t.Errorf("%s: catalog %q vs compiled %q — run ./task codegen:native-tool-contracts", row.Tool, arg, compiled[i])
			}
		}
	}
}

// A rootless argument absent from the tool's schema, or a scoped tool that is
// not callable without a folder, is a dead catalog entry.
func TestRootlessCallArgsBindToSchemasAndTheAllowlist(t *testing.T) {
	t.Parallel()
	cfg, err := nativemanifest.Load()
	contractcheck.FailErr(t, "nativemanifest.Load", err)
	schemas, err := toolschema.LoadSchemaDirWithOperations(filepath.Join(
		contractcheck.RepoRoot(t), "lycaon", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	contractcheck.FailErr(t, "load tool schemas", err)
	for _, row := range cfg.RootlessCallArgRows() {
		if !toolscope.AllowedWithNoFolder(row.Tool) {
			t.Errorf("rootless_call_args names %q, which no_folder_allowlist omits", row.Tool)
		}
		meta, ok := schemas.ToolMeta(row.Tool)
		if !ok {
			t.Errorf("rootless_call_args names %q, which has no tool schema", row.Tool)
			continue
		}
		properties, _ := meta.ArgsSchema["properties"].(map[string]any)
		compiled, scoped := toolcontract.RootlessCallArgs(row.Tool)
		if !scoped || len(compiled) != len(row.Args) {
			t.Errorf("%s: compiled rootless arguments %v differ from the catalog %v — run ./task codegen:native-tool-contracts", row.Tool, compiled, row.Args)
		}
		for i, arg := range row.Args {
			if _, present := properties[arg]; !present {
				t.Errorf("%s schema has no %q property — the rootless-argument entry is dead", row.Tool, arg)
			}
			if i < len(compiled) && compiled[i] != arg {
				t.Errorf("%s: catalog %q vs compiled %q — run ./task codegen:native-tool-contracts", row.Tool, arg, compiled[i])
			}
		}
	}
}
