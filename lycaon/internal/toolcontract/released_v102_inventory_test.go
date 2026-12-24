package toolcontract_test

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestDeriveReleasedInventoryBehavioral(t *testing.T) {
	t.Parallel()

	paths := toolcontract.ReleasedV102SourcePaths()
	catalogYAML := []byte("tools:\n  - handoff_reserve\n  - state_update\n  - ask_user\n")
	nativeYAML := []byte("native:\n  filesystem:\n    - write\n    - read\n  git:\n    - git_status\n")
	retirementsJSON := []byte(`{"format_version":1,"vocabularies":{"tools":{"legacy_tool":{"successors":["read"]}}}}`)

	inputs := []toolcontract.ReleasedInventoryInput{
		{Path: paths[0], Content: catalogYAML},
		{Path: paths[1], Content: nativeYAML},
		{Path: paths[2], Content: retirementsJSON},
	}

	doc, err := toolcontract.DeriveReleasedInventory("v1.0.2", "v1.0.2", "commit-sha", "tree-sha", inputs)
	if err != nil {
		t.Fatalf("DeriveReleasedInventory: %v", err)
	}
	wantTools := []string{"ask_user", "git_status", "handoff_reserve", "legacy_tool", "read", "state_update", "write"}
	if !slices.Equal(doc.Tools, wantTools) {
		t.Fatalf("derived tools = %v, want %v", doc.Tools, wantTools)
	}

	// Deterministic JSON marshaling across reversed input ordering.
	revInputs := []toolcontract.ReleasedInventoryInput{inputs[2], inputs[1], inputs[0]}
	docRev, err := toolcontract.DeriveReleasedInventory("v1.0.2", "v1.0.2", "commit-sha", "tree-sha", revInputs)
	if err != nil {
		t.Fatalf("DeriveReleasedInventory (reversed): %v", err)
	}
	b1, err := toolcontract.MarshalReleasedInventory(doc)
	if err != nil {
		t.Fatalf("MarshalReleasedInventory(doc): %v", err)
	}
	b2, err := toolcontract.MarshalReleasedInventory(docRev)
	if err != nil {
		t.Fatalf("MarshalReleasedInventory(docRev): %v", err)
	}
	if !bytes.Equal(b1, b2) {
		t.Fatalf("MarshalReleasedInventory is not deterministic across input order")
	}

	if err := toolcontract.VerifyReleasedInventory(doc, inputs); err != nil {
		t.Fatalf("VerifyReleasedInventory(valid): %v", err)
	}

	// Tampering with the tool list without matching source inputs must fail.
	tampered := doc
	tampered.Tools = append(slices.Clone(doc.Tools), "invented_tool")
	if err := toolcontract.VerifyReleasedInventory(tampered, inputs); err == nil {
		t.Fatal("VerifyReleasedInventory accepted an extra tool not present in inputs")
	}

	// Changing a source input without regenerating the artifact must fail.
	modifiedInputs := slices.Clone(inputs)
	modifiedInputs[0] = toolcontract.ReleasedInventoryInput{
		Path:    paths[0],
		Content: []byte("tools:\n  - handoff_reserve\n  - state_update\n"),
	}
	if err := toolcontract.VerifyReleasedInventory(doc, modifiedInputs); err == nil {
		t.Fatal("VerifyReleasedInventory accepted modified source inputs")
	}

	// Missing required input or malformed YAML/JSON must fail.
	if _, err := toolcontract.DeriveReleasedInventory("v1.0.2", "v1.0.2", "commit-sha", "tree-sha", inputs[:2]); err == nil {
		t.Fatal("DeriveReleasedInventory accepted missing source input")
	}
	badInputs := slices.Clone(inputs)
	badInputs[2] = toolcontract.ReleasedInventoryInput{Path: paths[2], Content: []byte("{not json")}
	if _, err := toolcontract.DeriveReleasedInventory("v1.0.2", "v1.0.2", "commit-sha", "tree-sha", badInputs); err == nil {
		t.Fatal("DeriveReleasedInventory accepted malformed retirements JSON")
	}
}

func TestReleasedV102EmbeddedInventoryOfflineBehavior(t *testing.T) {
	t.Parallel()

	doc := toolcontract.ReleasedV102InventoryDocument()
	inv := toolcontract.ReleasedV102ToolInventory()
	if !slices.Equal(inv, doc.Tools) {
		t.Fatalf("ReleasedV102ToolInventory (%d) != embedded document (%d)", len(inv), len(doc.Tools))
	}

	// Defensive copy checks.
	inv[0] = "mutated"
	if toolcontract.ReleasedV102ToolInventory()[0] == "mutated" {
		t.Fatal("ReleasedV102ToolInventory exposed mutable backing slice")
	}
	docCopy := toolcontract.ReleasedV102InventoryDocument()
	docCopy.Tools[0] = "mutated"
	if toolcontract.ReleasedV102InventoryDocument().Tools[0] == "mutated" {
		t.Fatal("ReleasedV102InventoryDocument exposed mutable backing slice")
	}

	// Membership and exclusion behavior.
	for _, name := range doc.Tools {
		if !toolcontract.IsReleasedV102Tool(name) {
			t.Fatalf("IsReleasedV102Tool(%q) = false, want true", name)
		}
	}
	if toolcontract.IsReleasedV102Tool("command") || toolcontract.IsReleasedV102Tool("handoff_preview_future") {
		t.Fatal("IsReleasedV102Tool accepted non-v1.0.2 tool")
	}

	// Canonical encoding matches the single checked-in embedded JSON file.
	wantJSON, err := toolcontract.MarshalReleasedInventory(doc)
	if err != nil {
		t.Fatalf("MarshalReleasedInventory: %v", err)
	}
	checkedInPath := filepath.Join(configlayout.FindModuleRoot(), "internal", "toolcontract", "released_v102_inventory.json")
	gotJSON, err := os.ReadFile(checkedInPath)
	if err != nil {
		t.Fatalf("read %s: %v", checkedInPath, err)
	}
	if !bytes.Equal(gotJSON, wantJSON) {
		t.Fatalf("%s is not in canonical deterministic JSON form", checkedInPath)
	}
}
