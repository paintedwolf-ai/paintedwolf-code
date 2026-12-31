package conditions

import (
	"strings"

	"github.com/lycaon/lycaon/internal/blueprintfile"
)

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
	sections := parsePlanSections(text)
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

func planStubRequirements() []blueprintRequirement {
	out := make([]blueprintRequirement, 0, len(planStubSections)+1)
	for _, row := range planStubSections {
		out = append(out, blueprintRequirement{
			name:  strings.TrimPrefix(row.Heading, "## "),
			label: row.Heading,
			met:   func(text string) bool { return !row.Missing(text) },
		})
	}
	out = append(out, blueprintRequirement{name: "title", label: PlanStubTitleLabel(), met: func(text string) bool {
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

type planSection struct {
	heading string
	body    string
}

// stripUpToThreeSpaces removes 0–3 leading ASCII spaces and rejects tabs or 4+ spaces.
func stripUpToThreeSpaces(line string) (string, bool) {
	spaces := 0
	for spaces < len(line) && line[spaces] == ' ' {
		spaces++
		if spaces > 3 {
			return "", false
		}
	}
	if spaces < len(line) && line[spaces] == '\t' {
		return "", false
	}
	return line[spaces:], true
}

func normalizeHeading(line string) (string, bool) {
	rest, ok := stripUpToThreeSpaces(line)
	if !ok {
		return "", false
	}
	if strings.HasPrefix(rest, "## ") && !strings.HasPrefix(rest, "###") {
		title := strings.TrimSpace(strings.TrimPrefix(rest, "## "))
		if title == "" {
			return "", false
		}
		return "## " + title, true
	}
	if strings.HasPrefix(rest, "# ") && !strings.HasPrefix(rest, "##") {
		title := strings.TrimSpace(strings.TrimPrefix(rest, "# "))
		if title == "" {
			return "", false
		}
		return "# " + title, true
	}
	return "", false
}

func openFence(line string) (byte, int, bool) {
	rest, ok := stripUpToThreeSpaces(line)
	if !ok || len(rest) < 3 {
		return 0, 0, false
	}
	ch := rest[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(rest) && rest[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	if ch == '`' && strings.ContainsRune(rest[n:], '`') {
		return 0, 0, false
	}
	return ch, n, true
}

func closesFence(line string, ch byte, minLen int) bool {
	rest, ok := stripUpToThreeSpaces(line)
	if !ok || len(rest) < minLen {
		return false
	}
	n := 0
	for n < len(rest) && rest[n] == ch {
		n++
	}
	return n >= minLen && strings.TrimSpace(rest[n:]) == ""
}

// parsePlanSections parses whole H1/H2 heading lines and their bodies in one pass
// from the markdown body (after any YAML frontmatter), ignoring indented code lines
// (4+ spaces or tab) and lines inside fenced code blocks.
func parsePlanSections(text string) []planSection {
	_, body := blueprintfile.SplitMarkdownFrontmatter(text)
	var sections []planSection
	var currentHeading string
	var bodyLines []string
	var inFence bool
	var fenceChar byte
	var fenceLen int
	flush := func() {
		if currentHeading == "" {
			return
		}
		sections = append(sections, planSection{
			heading: currentHeading,
			body:    strings.TrimSpace(strings.Join(bodyLines, "\n")),
		})
		bodyLines = nil
	}
	for _, rawLine := range strings.Split(body, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if inFence {
			if closesFence(line, fenceChar, fenceLen) {
				inFence = false
			}
			if currentHeading != "" {
				bodyLines = append(bodyLines, line)
			}
			continue
		}
		if ch, n, ok := openFence(line); ok {
			inFence = true
			fenceChar = ch
			fenceLen = n
			if currentHeading != "" {
				bodyLines = append(bodyLines, line)
			}
			continue
		}
		if heading, ok := normalizeHeading(line); ok {
			flush()
			currentHeading = heading
			continue
		}
		if currentHeading != "" {
			bodyLines = append(bodyLines, line)
		}
	}
	flush()
	return sections
}

// MarkdownH2Headings returns non-empty ## headings present in markdown (ATX H2 only).
func MarkdownH2Headings(text string) []string {
	var out []string
	for _, sec := range parsePlanSections(text) {
		if strings.HasPrefix(sec.heading, "## ") {
			out = append(out, sec.heading)
		}
	}
	return out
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
