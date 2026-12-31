package syntaxhealth

import (
	"testing"

	"github.com/lycaon/lycaon/internal/tsparse"
)

func TestYAMLReportsTextTheGrammarLost(t *testing.T) {
	for name, tc := range map[string]struct {
		text string
		want Status
	}{
		"mapping":    {"a: [x]\n", StatusClean},
		"comment":    {"a: x # unclosed [\n", StatusClean},
		"directive":  {"%YAML 1.2\n---\na: value\n", StatusClean},
		"multiline":  {"key: one\n  two\n", StatusClean},
		"anchored":   {"data: &name [a,b]\nitem: *name\n", StatusClean},
		"quoted":     {"key: \"open [ bar\"\n", StatusClean},
		"open list":  {"a: [x\n", StatusBroken},
		"open quote": {"a: \"missing\n", StatusBroken},
	} {
		t.Run(name, func(t *testing.T) {
			report := Analyze(t.Context(), "yaml", "", []byte(tc.text), tsparse.Analysis)
			if report.Status != tc.want {
				t.Fatalf("status = %q, want %q; %+v", report.Status, tc.want, report.Diagnostics)
			}
			if tc.want == StatusBroken && len(report.Diagnostics) == 0 {
				t.Fatal("a broken file must say where")
			}
		})
	}
}
