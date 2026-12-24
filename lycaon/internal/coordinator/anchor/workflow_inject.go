package anchor

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"gopkg.in/yaml.v3"
)

// WorkflowInject is a workflow-tier Anchor Binding authored in workflow.yaml.
type WorkflowInject struct {
	On           string    `yaml:"on" json:"on"`
	Selector     Selector  `yaml:"selector" json:"selector"`
	Effect       string    `yaml:"effect" json:"effect"`
	When         string    `yaml:"when,omitempty" json:"when,omitempty"`
	Render       string    `yaml:"render,omitempty" json:"render,omitempty"`
	HintCode     string    `yaml:"hint_code,omitempty" json:"hint_code,omitempty"`
	Tier         string    `yaml:"tier,omitempty" json:"tier,omitempty"`
	Parts        string    `yaml:"parts,omitempty" json:"parts,omitempty"`
	CurrentRoots bool      `yaml:"current_roots,omitempty" json:"current_roots,omitempty"`
	Dedup        yaml.Node `yaml:"dedup,omitempty" json:"-"`
}

// NewWorkflowBinding validates and binds the inject to its containing workflow and exact version.
func NewWorkflowBinding(in WorkflowInject, workflowID, version string) (*Binding, error) {
	on := ID(strings.TrimSpace(in.On))
	if on == "" {
		return nil, fmt.Errorf("inject missing on")
	}
	effect := strings.TrimSpace(in.Effect)
	if effect == "" {
		return nil, fmt.Errorf("inject on %s: missing effect", on)
	}
	if tier := strings.TrimSpace(in.Tier); tier != "" && BindingTier(tier) != BindingTierWorkflow {
		return nil, fmt.Errorf("inject on %s: tier must be workflow (got %q)", on, tier)
	}
	wf := strings.TrimSpace(workflowID)
	if wf == "" {
		return nil, fmt.Errorf("inject on %s: workflow id required", on)
	}
	ver := strings.TrimSpace(version)
	if ver == "" {
		return nil, fmt.Errorf("inject on %s: workflow version required", on)
	}
	b := &Binding{
		On: on, Selector: in.Selector, Effect: effect,
		When: strings.TrimSpace(in.When), Render: strings.TrimSpace(in.Render),
		HintCode: strings.TrimSpace(in.HintCode), Tier: BindingTierWorkflow,
		CurrentRoots: in.CurrentRoots, workflowVersion: ver,
	}
	if err := b.setTemplate(in.Parts); err != nil {
		return nil, fmt.Errorf("inject on %s: %w", on, err)
	}
	if b.Selector.Workflow == nil || strings.TrimSpace(*b.Selector.Workflow) == "" {
		b.Selector.Workflow = &wf
	}
	if b.Selector.Workflow == nil || strings.TrimSpace(*b.Selector.Workflow) == "" {
		return nil, fmt.Errorf("inject on %s: selector.workflow required for workflow-tier bindings", on)
	}
	return b, nil
}

type workflowInjectDocument struct {
	ID      string           `yaml:"id"`
	Version string           `yaml:"version"`
	Injects []WorkflowInject `yaml:"injects"`
}

func (r *Registry) loadWorkflowInjects(unitID string, content []byte) error {
	var doc workflowInjectDocument
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return fmt.Errorf("%s: %w", unitID, err)
	}
	workflowID := strings.TrimSpace(doc.ID)
	if workflowID == "" {
		return fmt.Errorf("%s: workflow id required", unitID)
	}
	version := strings.TrimSpace(doc.Version)
	if version == "" {
		return fmt.Errorf("%s: workflow version required", unitID)
	}
	for i, inject := range doc.Injects {
		b, err := NewWorkflowBinding(inject, workflowID, version)
		if err != nil {
			return fmt.Errorf("%s injects[%d]: %w", unitID, i, err)
		}
		if err := anchorcatalog.Require(string(b.On)); err != nil {
			return fmt.Errorf("%s injects[%d]: %w", unitID, i, err)
		}
		if r.loader != nil && b.When != "" {
			if err := r.loader.ValidateCondition(b.When); err != nil {
				return fmt.Errorf("%s injects[%d] when: %w", unitID, i, err)
			}
		}
		if err := r.checkWorkflowDuplicate(b); err != nil {
			return fmt.Errorf("%s injects[%d]: %w", unitID, i, err)
		}
		r.add(b)
	}
	return nil
}
