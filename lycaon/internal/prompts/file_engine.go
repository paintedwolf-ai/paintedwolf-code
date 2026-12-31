package prompts

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/pongoplain"
)

// FileTemplateEngine loads markdown templates from layered prompt_files roots.
type FileTemplateEngine struct {
	layers     PromptLayers
	registered map[string]string
}

// NewFileTemplateEngineLayers creates an engine with site/project/bundled overlay order.
func NewFileTemplateEngineLayers(layers PromptLayers) *FileTemplateEngine {
	layers.ModuleRoot = strings.TrimSpace(layers.ModuleRoot)
	return &FileTemplateEngine{
		layers:     layers,
		registered: make(map[string]string),
	}
}

// WithProjectOverlay returns an engine scoped to projectDir.
func (e *FileTemplateEngine) WithProjectOverlay(projectDir string) *FileTemplateEngine {
	if strings.TrimSpace(projectDir) == "" {
		return e
	}
	return e.WithProjectOverlays([]string{projectDir})
}

// WithProjectOverlays replaces the project overlay set.
func (e *FileTemplateEngine) WithProjectOverlays(rootPaths []string) *FileTemplateEngine {
	if e == nil {
		return nil
	}
	derived := *e
	derived.layers.overlaySnapshot = nil
	derived.layers.revision = ""
	derived.layers.ProjectPrimary = ""
	derived.layers.ProjectActive = ""
	var primary, active string
	switch len(rootPaths) {
	case 0:
		return e
	case 1:
		derived.layers.ProjectPrimary = ProjectPromptFilesDir(rootPaths[0])
	default:
		primary = ProjectPromptFilesDir(rootPaths[0])
		active = ProjectPromptFilesDir(rootPaths[len(rootPaths)-1])
		derived.layers.ProjectPrimary = primary
		derived.layers.ProjectActive = active
		if primary == active {
			derived.layers.ProjectActive = ""
		}
	}
	return &derived
}

// WithWorkflowArchive returns an engine that resolves guidance from the sealed
// workflow version named by archiveKey before any other layer.
func (e *FileTemplateEngine) WithWorkflowArchive(archiveKey string) *FileTemplateEngine {
	if e == nil || strings.TrimSpace(archiveKey) == "" {
		return e
	}
	derived := *e
	derived.layers.WorkflowArchive = strings.TrimSpace(archiveKey)
	derived.layers.overlaySnapshot = nil
	derived.layers.revision = ""
	return &derived
}

// WithEffectiveCatalog returns an engine bound to eff.
func (e *FileTemplateEngine) WithEffectiveCatalog(eff *extpacks.EffectiveCatalog) *FileTemplateEngine {
	if e == nil {
		return nil
	}
	derived := *e
	derived.layers.Catalog = eff
	derived.layers.overlaySnapshot = nil
	derived.layers.revision = ""
	return &derived
}

// Snapshot returns an engine bound to one immutable prompt source revision.
func (e *FileTemplateEngine) Snapshot() (*FileTemplateEngine, error) {
	if e == nil {
		return nil, fmt.Errorf("prompt engine not configured")
	}
	layers, err := e.layers.Snapshot()
	if err != nil {
		return nil, err
	}
	derived := *e
	derived.layers = layers
	derived.registered = maps.Clone(e.registered)
	encoded, err := json.Marshal(derived.registered)
	if err != nil {
		return nil, err
	}
	derived.layers.revision = fmt.Sprintf("%x", sha256.Sum256(append([]byte(layers.Revision()+"\x00"), encoded...)))
	return &derived, nil
}

// Revision identifies the exact prompt source bound to this engine snapshot.
func (e *FileTemplateEngine) Revision() string {
	if e == nil {
		return ""
	}
	return e.layers.Revision()
}

// Render resolves and executes templateRef.
func (e *FileTemplateEngine) Render(ctx context.Context, templateRef string, data map[string]any) (string, error) {
	ref := strings.TrimSpace(templateRef)
	if ref == "" {
		return "", fmt.Errorf("empty template ref")
	}
	return e.executeTemplate(ctx, ref, data)
}

// Shows reports whether the template, or one that it includes, reads the variable.
func (e *FileTemplateEngine) Shows(templateRef, variable string) (bool, error) {
	loader := newLayeredLoader(e.layers, e.registered)
	if _, err := loader.Preflight(templateRef); err != nil {
		return false, err
	}
	for _, source := range loader.sources {
		if slices.ContainsFunc(pongoplain.VariableReferences(source), func(selector string) bool {
			root, _, _ := strings.Cut(selector, ".")
			return root == variable
		}) {
			return true, nil
		}
	}
	return false, nil
}

// RenderUnit renders one unit template with data.
func (e *FileTemplateEngine) RenderUnit(ctx context.Context, ref string, data map[string]any) (string, error) {
	return e.Render(ctx, ref, data)
}

// Register stores an in-memory template.
func (e *FileTemplateEngine) Register(name, template string) error {
	if e.layers.Revision() != "" {
		return fmt.Errorf("cannot register a template on an immutable prompt snapshot")
	}
	ref := strings.TrimSpace(name)
	if ref == "" {
		return fmt.Errorf("empty template name")
	}
	e.registered = maps.Clone(e.registered)
	if e.registered == nil {
		e.registered = make(map[string]string)
	}
	e.registered[ref] = template
	return nil
}

// ModuleRoot returns the lycaon module root the engine was wired with.
func (e *FileTemplateEngine) ModuleRoot() string {
	if e == nil {
		return ""
	}
	return e.layers.ModuleRoot
}

// Layers returns a copy of the configured overlay layers.
// Layers returns the engine's prompt layer configuration.
func (e *FileTemplateEngine) Layers() PromptLayers {
	if e == nil {
		return PromptLayers{}
	}
	return e.layers
}

// HasCustomTemplates reports whether this engine can render any non-stock
// prompt source (registered custom templates, a workflow archive, a site or
// project overlay, or a contributing non-bundled extension pack).
func (e *FileTemplateEngine) HasCustomTemplates() bool {
	if e == nil {
		return false
	}
	if len(e.registered) > 0 {
		return true
	}
	l := e.layers
	if strings.TrimSpace(l.WorkflowArchive) != "" {
		return true
	}
	if l.overlaySnapshot != nil {
		if len(l.overlaySnapshot) > 0 {
			return true
		}
	} else {
		for _, root := range l.roots() {
			if root == "" {
				continue
			}
			if _, err := os.Stat(root); err == nil {
				return true
			}
		}
	}
	if l.Catalog != nil {
		for _, pack := range l.Catalog.Packs {
			if pack.Contributing && !pack.Bundled {
				return true
			}
		}
	}
	return false
}
