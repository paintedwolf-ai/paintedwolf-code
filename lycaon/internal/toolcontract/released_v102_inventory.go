package toolcontract

import (
	"crypto/sha1" //nolint:gosec // Git blob OIDs use SHA-1.
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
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

	releasedCatalogToolsPath = "lycaon/config/packs/painted-wolf/platform/tools/lycaon-tools.yaml"
	releasedNativeToolsPath  = "lycaon/config/packs/painted-wolf/platform/tools/native-tools.yaml"
	releasedRetirementsPath  = "schemas/agent-public-retirements.json"
)

// ReleasedInventorySource records one pinned release file used to derive a
// frozen tool inventory.
type ReleasedInventorySource struct {
	Path    string `json:"path"`
	GitBlob string `json:"git_blob"`
	SHA256  string `json:"sha256"`
}

// ReleasedInventoryProvenance identifies the pinned git tag, commit, tree, and
// source files behind a frozen tool inventory.
type ReleasedInventoryProvenance struct {
	GitTag    string                    `json:"git_tag"`
	GitCommit string                    `json:"git_commit"`
	GitTree   string                    `json:"git_tree"`
	Sources   []ReleasedInventorySource `json:"sources"`
}

// ReleasedInventoryDocument is the canonical JSON representation of a frozen
// released tool inventory.
type ReleasedInventoryDocument struct {
	FormatVersion int                         `json:"format_version"`
	Release       string                      `json:"release"`
	Provenance    ReleasedInventoryProvenance `json:"provenance"`
	Tools         []string                    `json:"tools"`
}

// ReleasedInventoryInput supplies the raw bytes of one pinned release source
// file for deterministic inventory derivation or verification.
type ReleasedInventoryInput struct {
	Path    string
	Content []byte
}

var (
	releasedV102SourcePaths = []string{
		releasedCatalogToolsPath,
		releasedNativeToolsPath,
		releasedRetirementsPath,
	}
	releasedV102Doc ReleasedInventoryDocument
)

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
	releasedV102Doc = doc
}

// ReleasedV102SourcePaths returns the canonical repository paths read from the
// pinned v1.0.2 git tree when deriving or verifying the frozen tool inventory.
func ReleasedV102SourcePaths() []string {
	return slices.Clone(releasedV102SourcePaths)
}

// ReleasedV102InventoryDocument returns a defensive copy of the embedded v1.0.2
// inventory document and its provenance metadata.
func ReleasedV102InventoryDocument() ReleasedInventoryDocument {
	doc := releasedV102Doc
	doc.Provenance.Sources = slices.Clone(releasedV102Doc.Provenance.Sources)
	doc.Tools = slices.Clone(releasedV102Doc.Tools)
	return doc
}

// ReleasedV102ToolInventory returns a sorted defensive copy of the frozen
// v1.0.2 shipped tool inventory. Neither newly added live contracts nor
// future retirements alter this set.
func ReleasedV102ToolInventory() []string {
	return slices.Clone(releasedV102Doc.Tools)
}

// IsReleasedV102Tool reports whether name is a member of the frozen v1.0.2
// shipped tool inventory.
func IsReleasedV102Tool(name string) bool {
	_, ok := slices.BinarySearch(releasedV102Doc.Tools, name)
	return ok
}

// DeriveReleasedInventory derives the canonical frozen tool inventory and
// source provenance deterministically from the raw bytes of the pinned release
// source files.
func DeriveReleasedInventory(release, gitTag, gitCommit, gitTree string, inputs []ReleasedInventoryInput) (ReleasedInventoryDocument, error) {
	if strings.TrimSpace(release) == "" || strings.TrimSpace(gitTag) == "" ||
		strings.TrimSpace(gitCommit) == "" || strings.TrimSpace(gitTree) == "" {
		return ReleasedInventoryDocument{}, fmt.Errorf("release, git_tag, git_commit, and git_tree are required")
	}

	byPath := make(map[string][]byte, len(inputs))
	for _, in := range inputs {
		if _, dup := byPath[in.Path]; dup {
			return ReleasedInventoryDocument{}, fmt.Errorf("duplicate release inventory input %q", in.Path)
		}
		if !slices.Contains(releasedV102SourcePaths, in.Path) {
			return ReleasedInventoryDocument{}, fmt.Errorf("unexpected release inventory input %q", in.Path)
		}
		byPath[in.Path] = in.Content
	}
	for _, want := range releasedV102SourcePaths {
		if _, ok := byPath[want]; !ok {
			return ReleasedInventoryDocument{}, fmt.Errorf("missing required release inventory input %q", want)
		}
	}

	toolSet := make(map[string]struct{})
	if err := parseCatalogToolsYAML(byPath[releasedCatalogToolsPath], toolSet); err != nil {
		return ReleasedInventoryDocument{}, fmt.Errorf("parse %s: %w", releasedCatalogToolsPath, err)
	}
	if err := parseNativeToolsYAML(byPath[releasedNativeToolsPath], toolSet); err != nil {
		return ReleasedInventoryDocument{}, fmt.Errorf("parse %s: %w", releasedNativeToolsPath, err)
	}
	if err := parseRetiredToolsJSON(byPath[releasedRetirementsPath], toolSet); err != nil {
		return ReleasedInventoryDocument{}, fmt.Errorf("parse %s: %w", releasedRetirementsPath, err)
	}

	tools := make([]string, 0, len(toolSet))
	for name := range toolSet {
		tools = append(tools, name)
	}
	sort.Strings(tools)
	if len(tools) == 0 {
		return ReleasedInventoryDocument{}, fmt.Errorf("derived release inventory contains no tools")
	}

	sources := make([]ReleasedInventorySource, 0, len(releasedV102SourcePaths))
	for _, path := range releasedV102SourcePaths {
		raw := byPath[path]
		sources = append(sources, ReleasedInventorySource{
			Path:    path,
			GitBlob: gitBlobOID(raw),
			SHA256:  sha256Hex(raw),
		})
	}

	return ReleasedInventoryDocument{
		FormatVersion: 1,
		Release:       release,
		Provenance: ReleasedInventoryProvenance{
			GitTag:    gitTag,
			GitCommit: gitCommit,
			GitTree:   gitTree,
			Sources:   sources,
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

// VerifyReleasedInventory re-derives the inventory from the supplied raw
// release source bytes and verifies that doc's sources, digests, and tool list
// match the derivation exactly.
func VerifyReleasedInventory(doc ReleasedInventoryDocument, inputs []ReleasedInventoryInput) error {
	if doc.FormatVersion != 1 {
		return fmt.Errorf("unsupported format_version %d", doc.FormatVersion)
	}
	want, err := DeriveReleasedInventory(doc.Release, doc.Provenance.GitTag, doc.Provenance.GitCommit, doc.Provenance.GitTree, inputs)
	if err != nil {
		return err
	}
	if !slices.Equal(doc.Provenance.Sources, want.Provenance.Sources) {
		return fmt.Errorf("release inventory provenance sources do not match derived inputs")
	}
	if !slices.Equal(doc.Tools, want.Tools) {
		return fmt.Errorf("release inventory tools (%d) do not match derived tools (%d)", len(doc.Tools), len(want.Tools))
	}
	return nil
}

func parseCatalogToolsYAML(raw []byte, dst map[string]struct{}) error {
	var cfg struct {
		Tools []string `yaml:"tools"`
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return err
	}
	seen := make(map[string]struct{}, len(cfg.Tools))
	for _, name := range cfg.Tools {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" || trimmed != name {
			return fmt.Errorf("invalid tool name %q", name)
		}
		if _, dup := seen[trimmed]; dup {
			return fmt.Errorf("duplicate tool name %q", trimmed)
		}
		seen[trimmed] = struct{}{}
		dst[trimmed] = struct{}{}
	}
	return nil
}

func parseNativeToolsYAML(raw []byte, dst map[string]struct{}) error {
	var cfg struct {
		Native map[string][]string `yaml:"native"`
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return err
	}
	seen := make(map[string]struct{})
	for group, names := range cfg.Native {
		if strings.TrimSpace(group) == "" {
			return fmt.Errorf("empty native tool group")
		}
		for _, name := range names {
			trimmed := strings.TrimSpace(name)
			if trimmed == "" || trimmed != name {
				return fmt.Errorf("invalid native tool name %q in group %q", name, group)
			}
			if _, dup := seen[trimmed]; dup {
				return fmt.Errorf("duplicate native tool name %q", trimmed)
			}
			seen[trimmed] = struct{}{}
			dst[trimmed] = struct{}{}
		}
	}
	return nil
}

func parseRetiredToolsJSON(raw []byte, dst map[string]struct{}) error {
	var cfg struct {
		Vocabularies struct {
			Tools map[string]any `json:"tools"`
		} `json:"vocabularies"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return err
	}
	for name := range cfg.Vocabularies.Tools {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" || trimmed != name {
			return fmt.Errorf("invalid retired tool name %q", name)
		}
		dst[trimmed] = struct{}{}
	}
	return nil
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
