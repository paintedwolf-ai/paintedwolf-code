package oar

import "testing"

func TestProjectedSourceNavPolicySuppressesEmptySummary(t *testing.T) {
	t.Parallel()

	for _, policy := range []string{"SOURCE_AREA_CONTEXT", "SOURCE_READ_CONTEXT", "SOURCE_WRITE_CALLS"} {
		gc := &GuardContext{
			Source: SourceFacts{
				SourceNavPolicy:  policy,
				SourceNavSummary: "",
			},
		}
		got := activation(gc)
		if got["paintedwolf.source_nav_policy"] != "" {
			t.Fatalf("%s with empty summary projected %q, want empty", policy, got["paintedwolf.source_nav_policy"])
		}

		gc.Source.SourceNavSummary = "   \t\n"
		got = activation(gc)
		if got["paintedwolf.source_nav_policy"] != "" {
			t.Fatalf("%s with whitespace summary projected %q, want empty", policy, got["paintedwolf.source_nav_policy"])
		}

		gc.Source.SourceNavSummary = "non-empty summary"
		got = activation(gc)
		if got["paintedwolf.source_nav_policy"] != policy {
			t.Fatalf("%s with non-empty summary projected %q, want %q", policy, got["paintedwolf.source_nav_policy"], policy)
		}
		if got["paintedwolf.source_nav_summary"] != "non-empty summary" {
			t.Fatalf("%s summary = %q, want non-empty summary", policy, got["paintedwolf.source_nav_summary"])
		}
	}
}
