package conditions_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
)

func TestPlanStubMissingRequiredWrongHeadings(t *testing.T) {
	body := "---\ntitle: x\n---\n\n# Plan\n\n## Scope\n\nBuild a CLI.\n\n## API design\n\nUse Open-Meteo.\n"
	missing := conditions.PlanStubMissingRequired(body)
	joined := strings.Join(missing, ",")
	for _, want := range []string{"## Goal", "## Assumptions", "research_depth", "## Approach"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing=%v want %q", missing, want)
		}
	}
	// ## Scope aliases ## Plan implementation scope — should not be listed as missing.
	for _, m := range missing {
		if m == "## Plan implementation scope" {
			t.Fatalf("## Scope should satisfy implementation scope; missing=%v", missing)
		}
	}
	present := conditions.MarkdownH2Headings(body)
	if len(present) < 2 {
		t.Fatalf("present=%v", present)
	}
}

func TestPlanStubMissingRequiredComplete(t *testing.T) {
	body := conditionstest.PlanStub
	if got := conditions.PlanStubMissingRequired(body); len(got) != 0 {
		t.Fatalf("complete stub missing=%v", got)
	}
}

// A plan section is a heading of its level outside a code block, with its own
// text: a subsection of the same name or an example in a fence is none.
func TestPlanSectionsAreHeadingsOfTheirLevel(t *testing.T) {
	cases := []struct {
		name, plan, want string
	}{
		{"own text up to the next section", "## Goal\n\nship\n\n### Detail\n\nmore\n\n## Approach\n\nx\n", "ship\n\n### Detail\n\nmore"},
		{"subsection", "## Notes\n\n### Goal\n\nship\n", ""},
		{"longer heading", "## Goals and more\n\nship\n", ""},
		{"mentioned in a sentence", "Write ## Goal\n\nship\n", ""},
		{"fenced", "```\n## Goal\n\nship\n```\n", ""},
		{"fence inside the section", "## Goal\n\n```\n## Approach\n```\n", "```\n## Approach\n```"},
		{"title ends the section", "## Goal\n\n# Plan\n\nship\n", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := (conditions.PlanSection{Heading: "## Goal"}).Content(tc.plan); got != tc.want {
				t.Fatalf("content = %q, want %q", got, tc.want)
			}
		})
	}
}
