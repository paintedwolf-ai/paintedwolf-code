package conditions

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/blueprintfile"
	"github.com/lycaon/lycaon/internal/pongoplain"
)

// PlanStubTitleLabel is the agent-facing requirement for a declared blueprint name.
const PlanStubTitleLabel = "`title:` in frontmatter (a name, not the host placeholder)"

// PlanStubValidText reports whether plan markdown satisfies plan_stub_valid.
func PlanStubValidText(text string) bool {
	return BlueprintMaterializedText(text) && len(PlanStubMissingRequired(text)) == 0
}

// PlanSection is one ## section the host reads from a plan. Heading is the title
// the agent is told to write; Accepted are titles evaluation takes in its place.
type PlanSection struct {
	Heading  string
	Accepted []string
}

var (
	PlanScope       = PlanSection{"## Plan implementation scope", []string{"## Scope"}}
	PlanBreaking    = PlanSection{"## Plan breaking changes", []string{"## Breaking changes", "## Breaking"}}
	PlanReviewDepth = PlanSection{Heading: "## Plan review depth"}
)

// planStubSections is the sections plan_stub_valid enforces.
var planStubSections = []PlanSection{
	{Heading: "## Goal"},
	{Heading: "## Assumptions"},
	PlanScope,
	PlanBreaking,
	{"## Approach", []string{"## Expand", "## Expansion scope"}},
}

// Content returns the body of the first of the section's titles that has one.
func (s PlanSection) Content(text string) string {
	for _, heading := range append([]string{s.Heading}, s.Accepted...) {
		if body := planSectionContent(text, heading); body != "" {
			return body
		}
	}
	return ""
}

// Missing reports whether the section is absent or empty under every title.
func (s PlanSection) Missing(text string) bool {
	return s.Content(text) == ""
}

// PlanStubRequiredLabels is everything a valid stub must carry: the canonical ##
// headings plus each structured frontmatter field, rendered the way the agent
// must write it.
func PlanStubRequiredLabels() []string {
	out := make([]string, 0, len(planStubSections))
	for _, section := range planStubSections {
		out = append(out, section.Heading)
	}
	out = append(out, PlanStubTitleLabel)
	fields, _ := PlanBlueprintFields()
	for _, field := range fields {
		out = append(out, field.Prompt())
	}
	return out
}

// PlanStubMissingRequired returns required stub labels that are still absent —
// a heading missing or empty, or a structured field whose frontmatter value is
// absent or outside its declared vocabulary.
func PlanStubMissingRequired(text string) []string {
	if strings.TrimSpace(text) == "" {
		return PlanStubRequiredLabels()
	}
	var missing []string
	for _, section := range planStubSections {
		if section.Missing(text) {
			missing = append(missing, section.Heading)
		}
	}
	if _, ok := blueprintfile.DeclaredTitle(text); !ok {
		missing = append(missing, PlanStubTitleLabel)
	}
	fields, _ := PlanBlueprintFields()
	for _, field := range fields {
		if _, ok := PlanFieldDeclared(text, field.Key); !ok {
			missing = append(missing, field.Prompt())
		}
	}
	return missing
}

// MarkdownH2Headings returns non-empty ## headings present in markdown (ATX H2 only).
func MarkdownH2Headings(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "## ") || strings.HasPrefix(line, "### ") {
			continue
		}
		h := strings.TrimSpace(strings.TrimPrefix(line, "## "))
		if h == "" {
			continue
		}
		out = append(out, "## "+h)
	}
	return out
}

// planCopyValues are what a plan must carry, as evaluation reads it, for copy
// that tells the agent to write it.
func planCopyValues() map[string]any {
	return map[string]any{
		"required_stub_labels": strings.Join(PlanStubRequiredLabels(), ", "),
		"review_depth_heading": PlanReviewDepth.Heading,
	}
}

// ValidatePlanCopy refuses a template that does not compile or names a value
// planCopyValues does not hold.
func ValidatePlanCopy(text string) error {
	if text == "" {
		return nil
	}
	if _, err := pongoplain.Compile(text); err != nil {
		return err
	}
	values := planCopyValues()
	for _, ref := range pongoplain.VariableReferences(text) {
		if _, ok := values[ref]; !ok {
			return fmt.Errorf("copy names unknown host value %q", ref)
		}
	}
	return nil
}

// RenderPlanCopy fills plan copy with planCopyValues.
func RenderPlanCopy(ctx context.Context, text string) (string, error) {
	tpl, err := pongoplain.Compile(text)
	if err != nil {
		return "", err
	}
	return pongoplain.Execute(ctx, tpl, planCopyValues())
}

// planSectionContent returns the trimmed body under a heading.
func planSectionContent(text, heading string) string {
	idx := strings.Index(text, heading)
	if idx < 0 {
		return ""
	}
	rest := text[idx+len(heading):]
	if nl := strings.Index(rest, "\n"); nl >= 0 {
		rest = rest[nl+1:]
	}
	end := len(rest)
	for _, h := range []string{"\n## ", "\n# "} {
		if i := strings.Index(rest, h); i >= 0 && i < end {
			end = i
		}
	}
	return strings.TrimSpace(rest[:end])
}

// ResearchRequiredText is true when a valid stub declares a depth that opens research.
func ResearchRequiredText(text string) bool {
	if !PlanStubValidText(text) {
		return false
	}
	declared, ok := PlanFieldDeclared(text, ResearchDepthFieldKey)
	if !ok {
		return true
	}
	return declared.OpensResearch
}
