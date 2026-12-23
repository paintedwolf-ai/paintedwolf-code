package guidance_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWorkerSummaryRendersDistinctFactsInOrder(t *testing.T) {
	const code = "REPORT"
	hints := &guidance.HintConfig{HintCodes: map[string]guidance.HintEntry{
		code: {
			What: "{{ paintedwolf.offenders_sample }}",
			Why:  "{{ paintedwolf.observed_paths_sample }}",
			Fix:  "{{ paintedwolf.next_steps }}",
		},
	}}
	for _, tc := range []struct {
		name string
		path string
		want string
	}{
		{"distinct", "pkg/main.go", "read#9\npkg/main.go\ninspect#2"},
		{"same after rendering", "  read#9  ", "read#9\ninspect#2"},
		{"empty after rendering", "  ", "read#9\ninspect#2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := guidance.FormatWorkerSummaryFeedback(hints, "  "+code+" ", map[string]any{
				"offenders_sample":      "read#9",
				"observed_paths_sample": tc.path,
				"next_steps":            "inspect#2",
			})
			testutil.FailErr(t, "render worker facts", err)
			if !strings.Contains(out, tc.want) || strings.Count(out, "read#9") != 1 || strings.Count(out, "inspect#2") != 1 {
				t.Fatalf("want distinct facts %q in order, got %q", tc.want, out)
			}
		})
	}
}

func TestWorkerSummaryRejectsUnresolvedHints(t *testing.T) {
	hints := &guidance.HintConfig{HintCodes: map[string]guidance.HintEntry{"REPORT": {What: "fact"}}}
	for _, tc := range []struct {
		name  string
		hints *guidance.HintConfig
		code  string
	}{
		{"missing registry", nil, "REPORT"},
		{"blank code", hints, "  "},
		{"unknown code", hints, "OTHER"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := guidance.FormatWorkerSummaryFeedback(tc.hints, tc.code, nil)
			if err == nil || out != "" {
				t.Fatalf("unresolved hint returned output %q, error %v", out, err)
			}
		})
	}
}
