package composition

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/extpacks"
	workflowdrafts "github.com/lycaon/lycaon/internal/workflow/drafts"
	"github.com/lycaon/lycaon/pkg/api"
)

var templateParamRef = regexp.MustCompile(`\$\{params\.([a-zA-Z0-9_]+)\}`)

// WorkflowTemplate is a bundled compose starting point with parameter substitution.
type WorkflowTemplate struct {
	ID          string
	Description string
	Parameters  map[string]WorkflowTemplateParameter
	ManifestRaw string
}

// WorkflowTemplateParameter describes one template parameter.
type WorkflowTemplateParameter struct {
	Type     string
	Required bool
	Default  any
}

// TemplateCatalog is a loaded workflow template library.
type TemplateCatalog map[string]*WorkflowTemplate

// LoadTemplatesEffective compiles workflows/_templates units from the resolved
// winners' captured bytes; the view never rereads pack files after resolve.
func LoadTemplatesEffective(catalog *extpacks.EffectiveCatalog) (TemplateCatalog, error) {
	if catalog == nil {
		return nil, fmt.Errorf("workflow templates: effective catalog required")
	}
	out := TemplateCatalog{}
	for _, id := range catalog.LoadedUnitIDs() {
		if !strings.HasPrefix(id, extpacks.WorkflowTemplateUnitIDPrefix) {
			continue
		}
		content, _, ok := catalog.UnitContent(id)
		if !ok {
			continue
		}
		at, _ := catalog.UnitPath(id)
		if err := addWorkflowTemplate(out, at.String(), content); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func addWorkflowTemplate(out TemplateCatalog, origin string, data []byte) error {
	t, err := parseWorkflowTemplate(data)
	if err != nil {
		return fmt.Errorf("%s: %w", origin, err)
	}
	if strings.TrimSpace(t.ID) == "" {
		return fmt.Errorf("%s: template id required", origin)
	}
	if prev, dup := out[t.ID]; dup && prev != nil {
		return fmt.Errorf("%s: duplicate workflow template id %q", origin, t.ID)
	}
	out[t.ID] = t
	return nil
}

func parseWorkflowTemplate(data []byte) (*WorkflowTemplate, error) {
	var raw struct {
		ID          string                               `yaml:"id"`
		Description string                               `yaml:"description"`
		Parameters  map[string]workflowTemplateParamYAML `yaml:"parameters"`
		Manifest    yaml.Node                            `yaml:"manifest"`
	}
	if err := config.DecodeYAML(data, &raw); err != nil {
		return nil, err
	}
	manifestBytes, err := yaml.Marshal(&raw.Manifest)
	if err != nil {
		return nil, err
	}
	params := map[string]WorkflowTemplateParameter{}
	for name, p := range raw.Parameters {
		params[name] = WorkflowTemplateParameter{
			Type:     strings.TrimSpace(p.Type),
			Required: p.Required,
			Default:  p.Default,
		}
	}
	return &WorkflowTemplate{
		ID:          strings.TrimSpace(raw.ID),
		Description: strings.TrimSpace(raw.Description),
		Parameters:  params,
		ManifestRaw: string(manifestBytes),
	}, nil
}

type workflowTemplateParamYAML struct {
	Type     string `yaml:"type"`
	Required bool   `yaml:"required"`
	Default  any    `yaml:"default"`
}

// List returns template metadata for catalog HTTP responses.
func (c TemplateCatalog) List() []api.WorkflowTemplateSummary {
	if len(c) == 0 {
		return nil
	}
	out := make([]api.WorkflowTemplateSummary, 0, len(c))
	for _, t := range c {
		if t == nil {
			continue
		}
		out = append(out, t.Summary())
	}
	return out
}

// Summary returns API metadata for one template.
func (t *WorkflowTemplate) Summary() api.WorkflowTemplateSummary {
	if t == nil {
		return api.WorkflowTemplateSummary{}
	}
	params := map[string]api.WorkflowTemplateParameter{}
	for name, p := range t.Parameters {
		params[name] = api.WorkflowTemplateParameter{
			Type:     p.Type,
			Required: p.Required,
			Default:  p.Default,
		}
	}
	return api.WorkflowTemplateSummary{
		ID:          t.ID,
		Description: t.Description,
		Parameters:  params,
	}
}

// Expand substitutes ${params.name} placeholders and returns manifest YAML bytes.
func (t *WorkflowTemplate) Expand(params map[string]any) ([]byte, error) {
	if t == nil {
		return nil, fmt.Errorf("template required")
	}
	resolved := map[string]any{}
	for name, spec := range t.Parameters {
		if v, ok := params[name]; ok && v != nil && fmt.Sprint(v) != "" {
			resolved[name] = v
			continue
		}
		if spec.Required {
			return nil, fmt.Errorf("required template parameter %q missing", name)
		}
		if spec.Default != nil {
			resolved[name] = spec.Default
		}
	}
	for name, spec := range t.Parameters {
		if spec.Required {
			if _, ok := resolved[name]; !ok {
				return nil, fmt.Errorf("required template parameter %q missing", name)
			}
		}
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(t.ManifestRaw), &doc); err != nil {
		return nil, fmt.Errorf("parse template manifest: %w", err)
	}
	if err := expandTemplateNode(&doc, resolved); err != nil {
		return nil, err
	}
	out, err := yaml.Marshal(&doc)
	if err != nil {
		return nil, fmt.Errorf("marshal expanded template manifest: %w", err)
	}
	return out, nil
}

func expandTemplateNode(node *yaml.Node, resolved map[string]any) error {
	if node == nil {
		return nil
	}
	switch node.Kind {
	case yaml.DocumentNode, yaml.MappingNode, yaml.SequenceNode:
		for _, child := range node.Content {
			if err := expandTemplateNode(child, resolved); err != nil {
				return err
			}
		}
		return nil
	case yaml.ScalarNode:
		return expandTemplateScalar(node, resolved)
	default:
		return nil
	}
}

func expandTemplateScalar(node *yaml.Node, resolved map[string]any) error {
	raw := node.Value
	if !strings.Contains(raw, "${params.") {
		return nil
	}
	matches := templateParamRef.FindAllStringSubmatchIndex(raw, -1)
	if len(matches) == 1 && matches[0][0] == 0 && matches[0][1] == len(raw) {
		name := raw[matches[0][2]:matches[0][3]]
		v, ok := resolved[name]
		if !ok {
			return fmt.Errorf("unresolved template parameter placeholder %q", raw)
		}
		if s, isString := v.(string); isString {
			node.Value = s
			node.Tag = "!!str"
			node.Style = 0
			return nil
		}
		var encoded yaml.Node
		if err := encoded.Encode(v); err != nil {
			return fmt.Errorf("encode template parameter %q: %w", name, err)
		}
		*node = encoded
		return nil
	}
	var b strings.Builder
	cursor := 0
	for _, m := range matches {
		literal := raw[cursor:m[0]]
		if strings.Contains(literal, "${params.") {
			return fmt.Errorf("unresolved template parameter placeholder")
		}
		b.WriteString(literal)
		name := raw[m[2]:m[3]]
		v, ok := resolved[name]
		if !ok {
			return fmt.Errorf("unresolved template parameter placeholder %q", raw[m[0]:m[1]])
		}
		fmt.Fprint(&b, v)
		cursor = m[1]
	}
	tail := raw[cursor:]
	if strings.Contains(tail, "${params.") {
		return fmt.Errorf("unresolved template parameter placeholder")
	}
	b.WriteString(tail)
	node.Value = b.String()
	node.Tag = "!!str"
	node.Style = 0
	return nil
}

// ComposeFromTemplateRequest is input to template-based compose.
type ComposeFromTemplateRequest struct {
	SessionID      string
	ProjectDir     string
	TemplateID     string
	Params         map[string]any
	SessionPosture api.SessionPosture
	CreatedBy      workflowdrafts.Actor
	DryRun         bool
}

// ComposeFromTemplate expands a template and runs the compose pipeline.
func (c *Composer) ComposeFromTemplate(ctx context.Context, req ComposeFromTemplateRequest) (*ComposeResult, error) {
	manifestYAML, err := c.ExpandTemplate(req.TemplateID, req.Params)
	if err != nil {
		return nil, err
	}
	return c.Compose(ctx, ComposeRequest{
		SessionID:      req.SessionID,
		ProjectDir:     req.ProjectDir,
		ManifestYAML:   manifestYAML,
		SessionPosture: req.SessionPosture,
		CreatedBy:      req.CreatedBy,
		DryRun:         req.DryRun,
	})
}

// ExpandTemplate writes the manifest of a template with the given parameters.
func (c *Composer) ExpandTemplate(id string, params map[string]any) ([]byte, error) {
	if c == nil || c.Templates == nil {
		return nil, fmt.Errorf("workflow templates not configured")
	}
	id = strings.TrimSpace(id)
	t, ok := c.Templates[id]
	if !ok {
		return nil, &ComposeValidationFailed{Errors: []api.ComposeValidationError{{
			Field:   "template_id",
			Code:    "unknown_template",
			Message: fmt.Sprintf("unknown workflow template %q", id),
		}}}
	}
	manifestYAML, err := t.Expand(params)
	if err != nil {
		return nil, &ComposeValidationFailed{Errors: []api.ComposeValidationError{{
			Field:   "params",
			Code:    "template_param_error",
			Message: err.Error(),
		}}}
	}
	return manifestYAML, nil
}
