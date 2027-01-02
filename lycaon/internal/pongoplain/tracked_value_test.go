package pongoplain

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestMissingValueObservationAndColumnPreservation(t *testing.T) {
	src := `Up to {{ max_in_flight }} run at once. {% if flag %}yes{% else %}no{% endif %} {{ zero }} {{ empty }} {% if absent %}{{ absent }}{% endif %} {{ absent|default:"fallback" }}`

	analysis, err := Inspect(src, Isolated)
	testutil.FailErr(t, "inspect", err)

	tpl, err := Compile(src)
	testutil.FailErr(t, "compile", err)

	rec := &BranchRecorder{
		ObserveMissingValues: true,
		Aliases:              map[string]string{InlineTemplateID(src): "start.md"},
		Label:                func() string { return "case-1" },
	}
	ActiveBranchRecorder.Store(rec)
	defer ActiveBranchRecorder.Store(nil)

	out, err := Execute(t.Context(), tpl, map[string]any{
		"flag":  true,
		"zero":  0,
		"empty": "",
	})
	testutil.FailErr(t, "execute", err)
	if out != "Up to  run at once. yes 0   fallback" {
		t.Fatalf("rendered = %q", out)
	}

	if len(rec.MissingValues) != 2 {
		t.Fatalf("MissingValues = %+v, want 2 hits (max_in_flight and empty)", rec.MissingValues)
	}
	seen := map[string]bool{}
	for _, hit := range rec.MissingValues {
		seen[hit.Expr] = true
		if hit.Template != "start.md" || hit.Label != "case-1" {
			t.Fatalf("unexpected hit metadata: %+v", hit)
		}
	}
	if !seen["max_in_flight"] || !seen["empty"] {
		t.Fatalf("seen missing exprs = %v, want max_in_flight and empty", seen)
	}

	// Verify {% if flag %} column after {{ max_in_flight }} on line 1 matches Inspect.
	wantIf := analysis.Branches[0]
	key := branchKey("start.md", wantIf.Line, wantIf.Col, wantIf.Kind)
	if hit := rec.Hits[key]; hit == nil || hit.TakenTrue != 1 {
		t.Fatalf("branch hit at inspected site %s missing or wrong; hits=%+v", key, rec.Hits)
	}
}
