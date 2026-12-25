package conditions

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/blueprintfile"
	"github.com/lycaon/lycaon/internal/pongoplain"
)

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
	PlanScope    = PlanSection{"## Plan implementation scope", []string{"## Scope"}}
	PlanBreaking = PlanSection{"## Plan breaking changes", []string{"## Breaking changes", "## Breaking"}}
	// PlanReviewDepth is read only for project rules that ask for it.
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
	sections := markdownSections(text)
	for _, heading := range append([]string{s.Heading}, s.Accepted...) {
		for _, section := range sections {
			if section.heading == heading && section.body != "" {
				return section.body
			}
		}
	}
	return ""
}

// Missing reports whether the section is absent or empty under every title.
func (s PlanSection) Missing(text string) bool {
	return s.Content(text) == ""
}

// PlanStubHeadings is the canonical ## headings a valid stub must carry.
func PlanStubHeadings() []string {
	out := make([]string, 0, len(planStubSections))
	for _, section := range planStubSections {
		out = append(out, section.Heading)
	}
	return out
}

// PlanStubRequiredLabels is everything a valid stub must carry: the canonical ##
// headings plus each structured frontmatter field, rendered the way the agent
// must write it.
func PlanStubRequiredLabels() []string {
	out := append(PlanStubHeadings(), PlanStubTitleLabel())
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
		missing = append(missing, PlanStubTitleLabel())
	}
	fields, _ := PlanBlueprintFields()
	for _, field := range fields {
		if _, ok := PlanFieldDeclared(text, field.Key); !ok {
			missing = append(missing, field.Prompt())
		}
	}
	return missing
}

// MarkdownH2Headings returns the non-empty ## headings of markdown.
func MarkdownH2Headings(text string) []string {
	var out []string
	for _, section := range markdownSections(text) {
		out = append(out, section.heading)
	}
	return out
}

// planCopyValues are what a plan must carry, as evaluation reads it, and the
// path of the plan the run is bound to, empty without one.
func planCopyValues(blueprintPath string) map[string]any {
	return map[string]any{
		"required_stub_labels": strings.Join(PlanStubRequiredLabels(), ", "),
		"blueprint_path":       blueprintfile.BoundBlueprintRelPath(blueprintPath),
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
	values := planCopyValues("")
	for _, ref := range pongoplain.VariableReferences(text) {
		if _, ok := values[ref]; !ok {
			return fmt.Errorf("copy names unknown host value %q", ref)
		}
	}
	return nil
}

// RenderPlanCopy fills plan copy with planCopyValues.
func RenderPlanCopy(ctx context.Context, text, blueprintPath string) (string, error) {
	tpl, err := pongoplain.Compile(text)
	if err != nil {
		return "", err
	}
	return pongoplain.Execute(ctx, tpl, planCopyValues(blueprintPath))
}

// markdownSection is a ## heading and the trimmed text up to the next heading
// of its level or above.
type markdownSection struct{ heading, body string }

// markdownSections reads the ATX ## headings of markdown. A heading inside a
// fenced code block is code.
func markdownSections(text string) []markdownSection {
	var out []markdownSection
	open, fence := false, ""
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		run := fenceRun(trimmed)
		switch {
		case fence != "":
			if run == trimmed && strings.HasPrefix(run, fence) {
				fence = ""
			}
		case run != "":
			fence = run
		case strings.HasPrefix(trimmed, "# "):
			open = false
		case strings.HasPrefix(trimmed, "## "):
			out = append(out, markdownSection{heading: "## " + strings.TrimSpace(trimmed[len("## "):])})
			open = true
			continue
		}
		if open {
			out[len(out)-1].body += line + "\n"
		}
	}
	for i := range out {
		out[i].body = strings.TrimSpace(out[i].body)
	}
	return out
}

// fenceRun returns the backticks or tildes that open or close a code fence.
func fenceRun(line string) string {
	for _, mark := range []string{"`", "~"} {
		rest := strings.TrimLeft(line, mark)
		if n := len(line) - len(rest); n >= 3 && (mark == "~" || !strings.Contains(rest, mark)) {
			return line[:n]
		}
	}
	return ""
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
