package conditions

import (
	"strings"

	"github.com/lycaon/lycaon/internal/blueprintfile"
)

// PlanStubTitleLabel is the agent-facing requirement for a declared blueprint name.
const PlanStubTitleLabel = "`title:` in frontmatter (a name, not the host placeholder)"

// blueprintRequirement is one thing a blueprint must carry.
type blueprintRequirement struct {
	// name is what a reader sees it called in the document.
	name string
	// label is how the agent must write it.
	label string
	met   func(text string) bool
}

// blueprintRequirements holds what each blueprint condition requires, by
// condition id.
var blueprintRequirements = map[string]func() []blueprintRequirement{
	"plan_stub_valid":         planStubRequirements,
	"options_selection_valid": optionsSelectionRequirements,
}

// BlueprintMissing names what text still needs for a blueprint condition to
// hold. It is empty for a condition that declares no requirements.
func BlueprintMissing(conditionID, text string) []string {
	requirements := blueprintRequirements[conditionID]
	if requirements == nil {
		return nil
	}
	var missing []string
	for _, requirement := range requirements() {
		if !requirement.met(text) {
			missing = append(missing, requirement.name)
		}
	}
	return missing
}

// blueprintValidText reports whether an authored draft meets every requirement
// of a blueprint condition.
func blueprintValidText(conditionID, text string) bool {
	return BlueprintMaterializedText(text) && len(BlueprintMissing(conditionID, text)) == 0
}

// PlanStubValidText reports whether plan markdown satisfies plan_stub_valid.
func PlanStubValidText(text string) bool {
	return blueprintValidText("plan_stub_valid", text)
}

// planStubHeadings is the ## sections plan_stub_valid enforces. The first entry
// of each row is the canonical title the agent should write; the rest are titles
// evaluation also accepts.
var planStubHeadings = [][]string{
	{"## Goal"},
	{"## Assumptions"},
	{"## Plan implementation scope", "## Scope"},
	{"## Plan breaking changes", "## Breaking changes", "## Breaking"},
	{"## Approach", "## Expand", "## Expansion scope"},
}

func planStubRequirements() []blueprintRequirement {
	out := make([]blueprintRequirement, 0, len(planStubHeadings)+1)
	for _, row := range planStubHeadings {
		out = append(out, blueprintRequirement{
			name:  strings.TrimPrefix(row[0], "## "),
			label: row[0],
			met:   func(text string) bool { return !PlanSectionMissing(text, row...) },
		})
	}
	out = append(out, blueprintRequirement{name: "title", label: PlanStubTitleLabel, met: func(text string) bool {
		_, ok := blueprintfile.DeclaredTitle(text)
		return ok
	}})
	fields, _ := PlanBlueprintFields()
	for _, field := range fields {
		out = append(out, blueprintRequirement{name: field.Key, label: field.Prompt(), met: func(text string) bool {
			_, ok := PlanFieldDeclared(text, field.Key)
			return ok
		}})
	}
	return out
}

// PlanStubRequiredLabels is everything a valid stub must carry: the canonical ##
// headings plus each structured frontmatter field, rendered the way the agent
// must write it.
func PlanStubRequiredLabels() []string {
	return planStubLabels(func(blueprintRequirement) bool { return true })
}

// PlanStubMissingRequired returns required stub labels that are still absent —
// a heading missing or empty, or a structured field whose frontmatter value is
// absent or outside its declared vocabulary.
func PlanStubMissingRequired(text string) []string {
	return planStubLabels(func(requirement blueprintRequirement) bool { return !requirement.met(text) })
}

func planStubLabels(keep func(blueprintRequirement) bool) []string {
	var labels []string
	for _, requirement := range planStubRequirements() {
		if keep(requirement) {
			labels = append(labels, requirement.label)
		}
	}
	return labels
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

// PlanSectionContent returns the trimmed body under a heading.
func PlanSectionContent(text, heading string) string {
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

// PlanSectionMissing reports whether every listed heading is absent or empty.
func PlanSectionMissing(text string, headings ...string) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return true
	}
	for _, heading := range headings {
		if !strings.Contains(text, heading) {
			continue
		}
		if PlanSectionContent(text, heading) != "" {
			return false
		}
	}
	return true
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
