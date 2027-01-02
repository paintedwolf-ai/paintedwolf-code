package toolcontract

import (
	"crypto/sha1" //nolint:gosec // Git blob OIDs use SHA-1.
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

//go:generate go run ../../cmd/codegen-released-inventory --tag v1.0.2 --out released_v102_inventory.json

//go:embed released_v102_inventory.json
var releasedV102InventoryJSON []byte

// ReleasedV102Tag, ReleasedV102Commit, and ReleasedV102Tree pin the git release
// from which the embedded v1.0.2 shipped tool inventory was derived.
const (
	ReleasedV102Tag    = "v1.0.2"
	ReleasedV102Commit = "b6120abc30359d6ea98b6f32a3d10deed80066be"
	ReleasedV102Tree   = "fc3319a6ca8c1d63be828caaccc678679148d9e5"

	// ReleasedV102SourcePath names the released tool manifest. Its owner table
	// has one entry for every tool the release shipped, wherever the tool was
	// registered.
	ReleasedV102SourcePath = "lycaon/config/packs/painted-wolf/platform/tools/native-tools.yaml"
)

// ReleasedInventorySource records the pinned release file a frozen tool
// inventory is derived from.
type ReleasedInventorySource struct {
	Path    string `json:"path"`
	GitBlob string `json:"git_blob"`
	SHA256  string `json:"sha256"`
}

// ReleasedInventoryProvenance identifies the pinned git tag, commit, tree, and
// source file behind a frozen tool inventory.
type ReleasedInventoryProvenance struct {
	GitTag    string                  `json:"git_tag"`
	GitCommit string                  `json:"git_commit"`
	GitTree   string                  `json:"git_tree"`
	Source    ReleasedInventorySource `json:"source"`
}

// ReleasedInventoryDocument is the canonical JSON representation of a frozen
// released tool inventory.
type ReleasedInventoryDocument struct {
	FormatVersion int                         `json:"format_version"`
	Release       string                      `json:"release"`
	Provenance    ReleasedInventoryProvenance `json:"provenance"`
	Tools         []string                    `json:"tools"`
}

var releasedV102Tools []string

func init() {
	var doc ReleasedInventoryDocument
	if err := json.Unmarshal(releasedV102InventoryJSON, &doc); err != nil {
		panic(fmt.Sprintf("toolcontract: parse embedded released_v102_inventory.json: %v", err))
	}
	if doc.FormatVersion != 1 {
		panic(fmt.Sprintf("toolcontract: unsupported released_v102_inventory.json format_version %d", doc.FormatVersion))
	}
	if doc.Release != ReleasedV102Tag ||
		doc.Provenance.GitTag != ReleasedV102Tag ||
		doc.Provenance.GitCommit != ReleasedV102Commit ||
		doc.Provenance.GitTree != ReleasedV102Tree {
		panic("toolcontract: embedded released_v102_inventory.json provenance does not match pinned v1.0.2 constants")
	}
	if len(doc.Tools) == 0 {
		panic("toolcontract: embedded released_v102_inventory.json contains no tools")
	}
	for i, name := range doc.Tools {
		if strings.TrimSpace(name) == "" || name != strings.TrimSpace(name) {
			panic(fmt.Sprintf("toolcontract: embedded released_v102_inventory.json contains invalid tool %q", name))
		}
		if i > 0 && doc.Tools[i-1] >= name {
			panic(fmt.Sprintf("toolcontract: embedded released_v102_inventory.json tools are not strictly sorted at %q", name))
		}
	}
	releasedV102Tools = doc.Tools
}

// ReleasedV102ToolInventory returns a sorted defensive copy of the frozen
// v1.0.2 shipped tool inventory. Neither newly added live contracts nor
// future retirements alter this set.
func ReleasedV102ToolInventory() []string {
	return slices.Clone(releasedV102Tools)
}

// DeriveReleasedInventory derives the frozen tool inventory and its provenance
// from the raw bytes of the released tool manifest.
func DeriveReleasedInventory(release, gitTag, gitCommit, gitTree string, manifest []byte) (ReleasedInventoryDocument, error) {
	if strings.TrimSpace(release) == "" || strings.TrimSpace(gitTag) == "" ||
		strings.TrimSpace(gitCommit) == "" || strings.TrimSpace(gitTree) == "" {
		return ReleasedInventoryDocument{}, fmt.Errorf("release, git_tag, git_commit, and git_tree are required")
	}
	tools, err := releasedToolNames(manifest)
	if err != nil {
		return ReleasedInventoryDocument{}, fmt.Errorf("parse %s: %w", ReleasedV102SourcePath, err)
	}
	return ReleasedInventoryDocument{
		FormatVersion: 1,
		Release:       release,
		Provenance: ReleasedInventoryProvenance{
			GitTag:    gitTag,
			GitCommit: gitCommit,
			GitTree:   gitTree,
			Source: ReleasedInventorySource{
				Path:    ReleasedV102SourcePath,
				GitBlob: gitBlobOID(manifest),
				SHA256:  sha256Hex(manifest),
			},
		},
		Tools: tools,
	}, nil
}

// MarshalReleasedInventory encodes a derived inventory document as canonical
// indented JSON with a trailing newline.
func MarshalReleasedInventory(doc ReleasedInventoryDocument) ([]byte, error) {
	body, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(body, '\n'), nil
}

func releasedToolNames(manifest []byte) ([]string, error) {
	var cfg struct {
		Owner map[string]string `yaml:"owner"`
	}
	if err := yaml.Unmarshal(manifest, &cfg); err != nil {
		return nil, err
	}
	if len(cfg.Owner) == 0 {
		return nil, fmt.Errorf("the owner table lists no tools")
	}
	for name := range cfg.Owner {
		if name == "" || name != strings.TrimSpace(name) {
			return nil, fmt.Errorf("invalid tool name %q", name)
		}
	}
	return slices.Sorted(maps.Keys(cfg.Owner)), nil
}

func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func gitBlobOID(raw []byte) string {
	h := sha1.New() //nolint:gosec // Git blob OIDs use SHA-1.
	_, _ = h.Write([]byte("blob "))
	_, _ = h.Write([]byte(strconv.Itoa(len(raw))))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(raw)
	return hex.EncodeToString(h.Sum(nil))
}
