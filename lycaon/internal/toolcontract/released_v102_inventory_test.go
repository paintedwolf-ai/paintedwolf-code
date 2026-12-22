package toolcontract_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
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

func TestReleasedV102EmbeddedInventoryMatchesPinnedGitSources(t *testing.T) {
	t.Parallel()

	doc := toolcontract.ReleasedV102InventoryDocument()
	inv := toolcontract.ReleasedV102ToolInventory()
	if !slices.Equal(inv, doc.Tools) {
		t.Fatalf("ReleasedV102ToolInventory (%d) != embedded document (%d)", len(inv), len(doc.Tools))
	}
	// Defensive copy check.
	inv[0] = "mutated"
	if toolcontract.ReleasedV102ToolInventory()[0] == "mutated" {
		t.Fatal("ReleasedV102ToolInventory exposed mutable backing slice")
	}
	for _, name := range doc.Tools {
		if !toolcontract.IsReleasedV102Tool(name) {
			t.Fatalf("IsReleasedV102Tool(%q) = false, want true", name)
		}
	}
	if toolcontract.IsReleasedV102Tool("command") || toolcontract.IsReleasedV102Tool("handoff_preview_future") {
		t.Fatal("IsReleasedV102Tool accepted non-v1.0.2 tool")
	}

	// When the pinned v1.0.2 git tag is present in the checkout, verify the
	// embedded artifact directly against the actual git objects and checked-in
	// file bytes.
	repoRoot := filepath.Dir(configlayout.FindModuleRoot())
	ctx := context.Background()
	commitRaw, err := exec.CommandContext(ctx, "git", "-C", repoRoot, "rev-parse", "--verify", toolcontract.ReleasedV102Tag+"^{commit}").Output()
	if err != nil {
		// Tarball or shallow checkout without tag history: offline build/test still works.
		return
	}
	commit := strings.TrimSpace(string(commitRaw))
	if commit != toolcontract.ReleasedV102Commit {
		t.Fatalf("git tag %s commit = %q, want %q", toolcontract.ReleasedV102Tag, commit, toolcontract.ReleasedV102Commit)
	}
	treeRaw, err := exec.CommandContext(ctx, "git", "-C", repoRoot, "rev-parse", "--verify", toolcontract.ReleasedV102Tag+"^{tree}").Output()
	if err != nil {
		t.Fatalf("git rev-parse %s^{tree}: %v", toolcontract.ReleasedV102Tag, err)
	}
	if tree := strings.TrimSpace(string(treeRaw)); tree != toolcontract.ReleasedV102Tree {
		t.Fatalf("git tag %s tree = %q, want %q", toolcontract.ReleasedV102Tag, tree, toolcontract.ReleasedV102Tree)
	}

	paths := toolcontract.ReleasedV102SourcePaths()
	inputs := make([]toolcontract.ReleasedInventoryInput, 0, len(paths))
	for _, rel := range paths {
		raw, err := exec.CommandContext(ctx, "git", "-C", repoRoot, "show", toolcontract.ReleasedV102Tag+":"+rel).Output()
		if err != nil {
			t.Fatalf("git show %s:%s: %v", toolcontract.ReleasedV102Tag, rel, err)
		}
		inputs = append(inputs, toolcontract.ReleasedInventoryInput{Path: rel, Content: raw})
	}
	if err := toolcontract.VerifyReleasedInventory(doc, inputs); err != nil {
		t.Fatalf("embedded v1.0.2 inventory does not match pinned git sources: %v", err)
	}

	derived, err := toolcontract.DeriveReleasedInventory(doc.Release, doc.Provenance.GitTag, commit, toolcontract.ReleasedV102Tree, inputs)
	if err != nil {
		t.Fatalf("DeriveReleasedInventory(v1.0.2): %v", err)
	}
	wantJSON, err := toolcontract.MarshalReleasedInventory(derived)
	if err != nil {
		t.Fatalf("MarshalReleasedInventory: %v", err)
	}
	checkedInPath := filepath.Join(configlayout.FindModuleRoot(), "internal", "toolcontract", "released_v102_inventory.json")
	gotJSON, err := os.ReadFile(checkedInPath)
	if err != nil {
		t.Fatalf("read %s: %v", checkedInPath, err)
	}
	if !bytes.Equal(gotJSON, wantJSON) {
		t.Fatalf("%s differs from deterministic derivation of %s", checkedInPath, toolcontract.ReleasedV102Tag)
	}
}
