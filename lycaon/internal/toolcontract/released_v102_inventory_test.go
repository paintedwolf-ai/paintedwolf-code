package toolcontract_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestReleasedV102ToolInventoryMatchesProvenanceArtifact(t *testing.T) {
	t.Parallel()

	root := configlayout.FindModuleRoot()
	raw, err := os.ReadFile(filepath.Join(configlayout.SchemasDir(root), "released-v1.0.2-tool-inventory.json"))
	if err != nil {
		t.Fatalf("read released-v1.0.2-tool-inventory.json: %v", err)
	}
	var doc struct {
		FormatVersion int    `json:"format_version"`
		Release       string `json:"release"`
		Provenance    struct {
			GitTag    string `json:"git_tag"`
			GitCommit string `json:"git_commit"`
			GitTree   string `json:"git_tree"`
			Sources   []struct {
				Path    string `json:"path"`
				GitBlob string `json:"git_blob"`
				SHA256  string `json:"sha256"`
			} `json:"sources"`
		} `json:"provenance"`
		Tools []string `json:"tools"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal released-v1.0.2-tool-inventory.json: %v", err)
	}
	if doc.Release != toolcontract.ReleasedV102Tag ||
		doc.Provenance.GitCommit != toolcontract.ReleasedV102Commit ||
		doc.Provenance.GitTree != toolcontract.ReleasedV102Tree {
		t.Fatalf("compiled provenance (%s, %s, %s) != artifact (%s, %s, %s)",
			toolcontract.ReleasedV102Tag, toolcontract.ReleasedV102Commit, toolcontract.ReleasedV102Tree,
			doc.Release, doc.Provenance.GitCommit, doc.Provenance.GitTree)
	}
	if len(doc.Provenance.Sources) != 3 {
		t.Fatalf("expected 3 provenance sources, got %d", len(doc.Provenance.Sources))
	}
	for _, src := range doc.Provenance.Sources {
		if src.Path == "" || src.GitBlob == "" || len(src.SHA256) != 64 {
			t.Fatalf("incomplete provenance source entry: %+v", src)
		}
	}
	got := toolcontract.ReleasedV102ToolInventory()
	if !slices.Equal(got, doc.Tools) {
		t.Fatalf("compiled ReleasedV102ToolInventory (%d tools) != artifact (%d tools)", len(got), len(doc.Tools))
	}
	for _, name := range doc.Tools {
		if !toolcontract.IsReleasedV102Tool(name) {
			t.Fatalf("IsReleasedV102Tool(%q) = false, want true", name)
		}
	}
	if toolcontract.IsReleasedV102Tool("command") || toolcontract.IsReleasedV102Tool("handoff_preview_future") {
		t.Fatal("IsReleasedV102Tool accepted non-v1.0.2 tool")
	}
}
