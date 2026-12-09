package website

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/workflowdiag"
	"gopkg.in/yaml.v3"
)

// workflowDiagCopy is one shared/workflow-diagnostics/<code>.yaml document.
type workflowDiagCopy struct {
	Code        string `yaml:"code"`
	Message     string `yaml:"message"`
	Replacement string `yaml:"replacement"`
}

// loadTutorialPack projects the tutorial fixture pack's file bodies. The
// manifest sorts first because that is the order the page walks the reader
// through; the rest are lexical so a new file lands somewhere predictable.
// Conformance fixtures are included — the tutorial teaches writing them.
func loadTutorialPack(moduleRoot string) ([]SDKTutorialFile, error) {
	root := filepath.Join(moduleRoot, "config", "fixtures", "tutorial-pack")
	var rel []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		r, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = append(rel, filepath.ToSlash(r))
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk tutorial pack: %w", err)
	}
	if len(rel) == 0 {
		return nil, fmt.Errorf("%s: tutorial pack has no files", root)
	}
	sort.Slice(rel, func(i, j int) bool {
		if (rel[i] == "extension.yaml") != (rel[j] == "extension.yaml") {
			return rel[i] == "extension.yaml"
		}
		return rel[i] < rel[j]
	})
	out := make([]SDKTutorialFile, 0, len(rel))
	for _, r := range rel {
		body, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(r))) // #nosec G304 -- bundled fixture path
		if err != nil {
			return nil, fmt.Errorf("read tutorial file %s: %w", r, err)
		}
		if len(strings.TrimSpace(string(body))) == 0 {
			return nil, fmt.Errorf("tutorial file %s is empty", r)
		}
		out = append(out, SDKTutorialFile{Path: r, Body: string(body)})
	}
	return out, nil
}

// loadNativeToolCatalog joins the native tool manifest (ids and families) with
// the per-tool schema descriptions. A manifest id with no schema unit is an
// error. command is absent from the manifest and is not synthesized here.
func loadNativeToolCatalog(moduleRoot string) ([]SDKTool, error) {
	toolsDir := filepath.Join(moduleRoot, "config", "packs", "painted-wolf", "platform", "tools")

	manifestPath := filepath.Join(toolsDir, "native-tools.yaml")
	manifestData, err := os.ReadFile(manifestPath) // #nosec G304 -- bundled catalog path
	if err != nil {
		return nil, fmt.Errorf("read native tool manifest: %w", err)
	}
	var manifest struct {
		Native yaml.Node `yaml:"native"`
	}
	if err := yaml.Unmarshal(manifestData, &manifest); err != nil {
		return nil, fmt.Errorf("%s: %w", manifestPath, err)
	}
	if manifest.Native.Kind != yaml.MappingNode || len(manifest.Native.Content) == 0 {
		return nil, fmt.Errorf("%s: native must be a non-empty mapping", manifestPath)
	}

	// Tool copy lives in one unit per tool: tools/schemas/<name>.yaml.
	schemaDir := filepath.Join(toolsDir, "schemas")
	entries, err := os.ReadDir(schemaDir)
	if err != nil {
		return nil, fmt.Errorf("read tool schema units: %w", err)
	}
	descriptions := make(map[string]string, len(entries))
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".yaml") {
			continue
		}
		path := filepath.Join(schemaDir, ent.Name())
		data, err := os.ReadFile(path) // #nosec G304 -- bundled catalog path
		if err != nil {
			return nil, fmt.Errorf("read tool schema unit: %w", err)
		}
		var unit struct {
			Description string `yaml:"description"`
		}
		if err := yaml.Unmarshal(data, &unit); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		descriptions[strings.TrimSuffix(ent.Name(), ".yaml")] = unit.Description
	}

	var out []SDKTool
	seen := map[string]string{}
	for i := 0; i+1 < len(manifest.Native.Content); i += 2 {
		family := strings.TrimSpace(manifest.Native.Content[i].Value)
		var ids []string
		if err := manifest.Native.Content[i+1].Decode(&ids); err != nil {
			return nil, fmt.Errorf("%s: family %q: %w", manifestPath, family, err)
		}
		for _, id := range ids {
			id = strings.TrimSpace(id)
			if id == "" {
				return nil, fmt.Errorf("%s: family %q has an empty tool id", manifestPath, family)
			}
			if prev, dup := seen[id]; dup {
				return nil, fmt.Errorf("%s: native tool %q is listed in both %q and %q", manifestPath, id, prev, family)
			}
			seen[id] = family
			desc := strings.TrimSpace(descriptions[id])
			if desc == "" {
				return nil, fmt.Errorf("native tool %q has no tools/schemas/%s.yaml description", id, id)
			}
			out = append(out, SDKTool{Name: id, Family: family, Description: desc})
		}
	}
	return out, nil
}

// anchorCatalogRow is the docs-facing subset of an anchor catalog entry; the
// envelope and dedup blocks are engine wiring the website does not render.
type anchorCatalogRow struct {
	ID           string   `yaml:"id"`
	Title        string   `yaml:"title"`
	Description  string   `yaml:"description"`
	TriggerClass string   `yaml:"trigger_class"`
	Surface      string   `yaml:"surface"`
	Planes       []string `yaml:"planes"`
}

// loadAnchorCatalog projects the host anchor catalog in file order — the same
// grouping the catalog author chose, which is the order the docs read best in.
// The catalog is decoded as plain YAML rather than through the coordinator
// packages so the website projection stays a leaf.
func loadAnchorCatalog(moduleRoot string) ([]SDKAnchor, error) {
	path := filepath.Join(moduleRoot, "config", "packs", "painted-wolf", "platform", "host", "anchors", "catalog.yaml")
	data, err := os.ReadFile(path) // #nosec G304 -- bundled catalog path
	if err != nil {
		return nil, fmt.Errorf("read anchor catalog: %w", err)
	}
	var doc struct {
		Anchors []anchorCatalogRow `yaml:"anchors"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(doc.Anchors) == 0 {
		return nil, fmt.Errorf("%s: anchors must be a non-empty list", path)
	}
	var out []SDKAnchor
	seen := map[string]bool{}
	for _, row := range doc.Anchors {
		id := strings.TrimSpace(row.ID)
		if id == "" {
			return nil, fmt.Errorf("%s: anchor row has no id", path)
		}
		if seen[id] {
			return nil, fmt.Errorf("%s: anchor %q is declared twice", path, id)
		}
		seen[id] = true
		for field, value := range map[string]string{
			"title":         row.Title,
			"description":   row.Description,
			"trigger_class": row.TriggerClass,
			"surface":       row.Surface,
		} {
			if strings.TrimSpace(value) == "" {
				return nil, fmt.Errorf("%s: anchor %q has no %s", path, id, field)
			}
		}
		out = append(out, SDKAnchor{
			ID:           id,
			Title:        strings.TrimSpace(row.Title),
			Description:  strings.TrimSpace(row.Description),
			TriggerClass: strings.TrimSpace(row.TriggerClass),
			Surface:      strings.TrimSpace(row.Surface),
			Planes:       row.Planes,
		})
	}
	return out, nil
}

// loadCoordinatorSurfaces projects the surface catalog in declaration order —
// the routing-to-authoring order the file is written in. Descriptions are
// merged in by the caller from the website overlay: the catalog carries tool
// lists only.
func loadCoordinatorSurfaces(moduleRoot string) ([]SDKSurface, error) {
	path := filepath.Join(moduleRoot, "config", "packs", "painted-wolf", "platform", "host", "coordinator-surfaces.yaml")
	data, err := os.ReadFile(path) // #nosec G304 -- bundled catalog path
	if err != nil {
		return nil, fmt.Errorf("read coordinator surfaces: %w", err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s: expected a top-level mapping of surfaces", path)
	}
	root := doc.Content[0]
	var out []SDKSurface
	seen := map[string]bool{}
	for i := 0; i+1 < len(root.Content); i += 2 {
		id := strings.TrimSpace(root.Content[i].Value)
		if id == "" {
			return nil, fmt.Errorf("%s: surface entry has an empty id", path)
		}
		if seen[id] {
			return nil, fmt.Errorf("%s: surface %q is declared twice", path, id)
		}
		seen[id] = true
		var entry struct {
			Exit     string   `yaml:"exit"`
			Floor    []string `yaml:"floor"`
			Loadable []string `yaml:"loadable"`
		}
		if err := root.Content[i+1].Decode(&entry); err != nil {
			return nil, fmt.Errorf("%s: surface %q: %w", path, id, err)
		}
		if len(entry.Floor) == 0 {
			return nil, fmt.Errorf("%s: surface %q lists no floor tools", path, id)
		}
		// The SDK lists every tool the surface can offer: the floor on every
		// call plus what the turn may load.
		tools := append(append([]string(nil), entry.Floor...), entry.Loadable...)
		out = append(out, SDKSurface{ID: id, Exit: strings.TrimSpace(entry.Exit), Tools: tools})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s: no surfaces declared", path)
	}
	return out, nil
}

// loadPostureCatalog projects session-postures.yaml in declaration order, the
// lifecycle order (spec → build → orchestrate → vet). It decodes through the
// mapping node because a map[string] loses that order.
func loadPostureCatalog(moduleRoot string) ([]SDKPosture, error) {
	path := filepath.Join(moduleRoot, "config", "packs", "painted-wolf", "platform", "host", "session-postures.yaml")
	data, err := os.ReadFile(path) // #nosec G304 -- bundled catalog path
	if err != nil {
		return nil, fmt.Errorf("read session postures: %w", err)
	}
	var doc struct {
		Postures yaml.Node `yaml:"postures"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if doc.Postures.Kind != yaml.MappingNode || len(doc.Postures.Content) == 0 {
		return nil, fmt.Errorf("%s: postures must be a non-empty mapping", path)
	}
	var out []SDKPosture
	for i := 0; i+1 < len(doc.Postures.Content); i += 2 {
		id := strings.TrimSpace(doc.Postures.Content[i].Value)
		var entry postureEntryCopy
		if err := doc.Postures.Content[i+1].Decode(&entry); err != nil {
			return nil, fmt.Errorf("%s: posture %q: %w", path, id, err)
		}
		if strings.TrimSpace(entry.Description) == "" {
			return nil, fmt.Errorf("%s: posture %q has no description", path, id)
		}
		out = append(out, SDKPosture{
			ID:          id,
			Label:       strings.TrimSpace(entry.Label),
			Description: strings.TrimSpace(entry.Description),
		})
	}
	return out, nil
}

// postureEntryCopy is the docs-facing subset of a session-postures.yaml entry;
// the rules list is engine wiring the website does not render.
type postureEntryCopy struct {
	Description string `yaml:"description"`
	Label       string `yaml:"label"`
}

// loadWorkflowDiagCopy reads the human copy for every registered workflow
// diagnostic code from the platform pack catalog. The registry and the catalog
// are already bijection-checked in engine CI; missing copy fails here too so
// the website build cannot ship a bare code.
func loadWorkflowDiagCopy(moduleRoot string) ([]SDKDiagnostic, error) {
	dir := filepath.Join(moduleRoot, "config", "packs", "painted-wolf", "platform", "shared", "workflow-diagnostics")
	var out []SDKDiagnostic
	for _, code := range workflowdiag.AllCodes() {
		path := filepath.Join(dir, string(code)+".yaml")
		data, err := os.ReadFile(path) // #nosec G304 -- bundled catalog path
		if err != nil {
			return nil, fmt.Errorf("workflow diagnostic %q has no catalog copy: %w", code, err)
		}
		var doc workflowDiagCopy
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if doc.Code != string(code) {
			return nil, fmt.Errorf("%s: code %q does not match filename", path, doc.Code)
		}
		out = append(out, SDKDiagnostic{
			Code:        doc.Code,
			Message:     strings.TrimSpace(doc.Message),
			Replacement: strings.TrimSpace(doc.Replacement),
		})
	}
	return out, nil
}
