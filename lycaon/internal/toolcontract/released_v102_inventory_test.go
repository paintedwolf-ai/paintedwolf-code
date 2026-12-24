package toolcontract_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestDeriveReleasedInventoryListsEveryOwnedTool(t *testing.T) {
	t.Parallel()

	derive := func(manifest string) (toolcontract.ReleasedInventoryDocument, error) {
		return toolcontract.DeriveReleasedInventory("v1.0.2", "v1.0.2", "commit-sha", "tree-sha", []byte(manifest))
	}
	manifest := "native:\n  filesystem: [write]\nowner:\n  write: files\n  task: workers\n  ask_user: checkpoints\n"
	doc, err := derive(manifest)
	if err != nil {
		t.Fatalf("DeriveReleasedInventory: %v", err)
	}
	if want := []string{"ask_user", "task", "write"}; !slices.Equal(doc.Tools, want) {
		t.Fatalf("derived tools = %v, want %v", doc.Tools, want)
	}
	changed, err := derive(manifest + "  wait: await\n")
	if err != nil {
		t.Fatalf("DeriveReleasedInventory: %v", err)
	}
	if changed.Provenance.Source == doc.Provenance.Source {
		t.Fatal("two manifests share one provenance")
	}
	for name, bad := range map[string]string{
		"no owner table":   "native:\n  filesystem: [write]\n",
		"empty tool name":  "owner:\n  \"\": files\n",
		"spaced tool name": "owner:\n  \" write\": files\n",
		"malformed":        "owner: [",
	} {
		if _, err := derive(bad); err == nil {
			t.Errorf("%s: DeriveReleasedInventory accepted the manifest", name)
		}
	}
}

func TestReleasedV102ToolInventoryIsACopy(t *testing.T) {
	t.Parallel()

	first := toolcontract.ReleasedV102ToolInventory()[0]
	toolcontract.ReleasedV102ToolInventory()[0] = "changed"
	if got := toolcontract.ReleasedV102ToolInventory()[0]; got != first {
		t.Fatalf("first released tool = %q, want %q", got, first)
	}
}
