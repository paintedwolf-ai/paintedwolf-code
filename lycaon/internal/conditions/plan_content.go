package conditions

import (
	"strings"

	"github.com/lycaon/lycaon/internal/blueprintfile"
)

// PlanStubTitleLabel is the agent-facing requirement for a declared blueprint name.
const PlanStubTitleLabel = "`title:` in frontmatter (a name, not the host placeholder)"

// PlanStubValidText reports whether plan markdown satisfies plan_stub_valid.
func PlanStubValidText(text string) bool {
	return BlueprintMaterializedText(text) && len(PlanStubMissingRequired(text)) == 0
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

// PlanStubRequiredLabels is everything a valid stub must carry: the canonical ##
// headings plus each structured frontmatter field, rendered the way the agent
// must write it.
func PlanStubRequiredLabels() []string {
	out := make([]string, 0, len(planStubHeadings))
	for _, row := range planStubHeadings {
		out = append(out, row[0])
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
	for _, row := range planStubHeadings {
		if PlanSectionMissing(text, row...) {
			missing = append(missing, row[0])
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

type planSection struct {
	heading string
	body    string
}

func normalizeHeading(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if strings.HasPrefix(trimmed, "## ") && !strings.HasPrefix(trimmed, "###") {
		title := strings.TrimSpace(strings.TrimPrefix(trimmed, "## "))
		if title == "" {
			return "", false
		}
		return "## " + title, true
	}
	if strings.HasPrefix(trimmed, "# ") && !strings.HasPrefix(trimmed, "##") {
		title := strings.TrimSpace(strings.TrimPrefix(trimmed, "# "))
		if title == "" {
			return "", false
		}
		return "# " + title, true
	}
	return "", false
}

// parsePlanSections parses whole H1/H2 heading lines and their bodies in one pass.
func parsePlanSections(text string) []planSection {
	var sections []planSection
	var currentHeading string
	var bodyLines []string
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
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimRight(rawLine, "\r")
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

// PlanSectionContent returns the trimmed body under an exact H1/H2 heading line.
func PlanSectionContent(text, heading string) string {
	want, ok := normalizeHeading(heading)
	if !ok {
		return ""
	}
	for _, sec := range parsePlanSections(text) {
		if sec.heading == want {
			return sec.body
		}
	}
	return ""
}

// PlanSectionMissing reports whether every listed heading is absent or empty.
func PlanSectionMissing(text string, headings ...string) bool {
	if strings.TrimSpace(text) == "" {
		return true
	}
	accepted := make(map[string]struct{}, len(headings))
	for _, heading := range headings {
		if norm, ok := normalizeHeading(heading); ok {
			accepted[norm] = struct{}{}
		}
	}
	if len(accepted) == 0 {
		return true
	}
	for _, sec := range parsePlanSections(text) {
		if _, ok := accepted[sec.heading]; ok && sec.body != "" {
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
