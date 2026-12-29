package session

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native"
)

func TestReplaceLinesBeyondEOFAdviceWorksForAllFileShapes(t *testing.T) {
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load stock hints", err)
	formatter := guidance.NewStaticRejectFormatter(hints)

	cases := []struct {
		name       string
		content    string
		wantLines  int
		wantResult string
	}{
		{
			name:       "no final line end",
			content:    "one\ntwo",
			wantLines:  2,
			wantResult: "one\nREPLACED",
		},
		{
			name:       "final line end",
			content:    "one\ntwo\n",
			wantLines:  2,
			wantResult: "one\nREPLACED\n",
		},
		{
			name:       "empty file",
			content:    "",
			wantLines:  0,
			wantResult: "REPLACED",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := native.ReplaceLineRange("sample.txt", tc.content, 1, 5, "REPLACED")
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code != policycode.ReplaceLinesBeyondEof {
				t.Fatalf("expected REPLACE_LINES_BEYOND_EOF, got %v", err)
			}
			data := map[string]any{
				"operation":            "replace_lines",
				"rejection_code":       reject.Code.String(),
				"command_wc_reachable": true,
			}
			for k, v := range reject.Data {
				data[k] = v
			}
			rendered, fmtErr := formatter.Format(reject.Code.String(), data)
			testutil.FailErr(t, "format refusal", fmtErr)

			// Follow the rendered advice: if it tells us to use `wc -l`, compute
			// the wc -l line count (newline count); otherwise use total_lines from the refusal.
			var start, end int
			if strings.Contains(rendered, "wc -l") {
				wcCount := strings.Count(tc.content, "\n")
				start, end = wcCount, wcCount
			} else {
				totalLines, _ := reject.Data["total_lines"].(int)
				if totalLines != tc.wantLines {
					t.Fatalf("total_lines = %d, want %d", totalLines, tc.wantLines)
				}
				if totalLines == 0 {
					start, end = 1, 1
				} else {
					start, end = totalLines, totalLines
				}
			}

			got, retryErr := native.ReplaceLineRange("sample.txt", tc.content, start, end, "REPLACED")
			testutil.FailErr(t, "retry following rendered advice", retryErr)
			if got != tc.wantResult {
				t.Fatalf("retry result = %q, want %q (rendered advice:\n%s)", got, tc.wantResult, rendered)
			}
		})
	}
}
