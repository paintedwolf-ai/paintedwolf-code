package session

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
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

func TestGrepStoppedFilesAdvisoryDoesNotClaimUnreadableFilesWereSearched(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	sess := &api.Session{ID: "sess-grep-missing-and-stopped"}
	// 1 stopped file (stopped.txt), 1 missing/unreadable file (missing.txt), 1 matching file (match.txt):
	// searched=1, matched=1, stopped=1.
	const output = `{"status":2,"stderr":"grep: missing.txt: No such file or directory\n"}`
	raised := guidance.ToolResultFacts{}.WithFeedback(policycode.GrepStoppedFiles, map[string]any{
		"grep_input_path":                "stopped.txt",
		"grep_stop_line":                 1,
		"grep_record_bytes":              int64(250000),
		"grep_stop_resource":             "regex_work_steps",
		"grep_stop_memory":               false,
		"grep_lines_emitted_before_stop": 0,
		"grep_pattern_literal":           false,
		"grep_stopped_count":             1,
		"grep_stopped_inputs":            []string{"stopped.txt:1"},
		"grep_searched_files":            1,
		"grep_matched_files":             1,
	}, nil)
	out, facts := mgr.ToolPolicy.AfterTool(context.Background(), sess, "command", map[string]any{"command": "grep needle stopped.txt missing.txt match.txt"}, output, 1, raised)
	if !facts.HasCode(policycode.GrepStoppedFiles) {
		t.Fatalf("expected GREP_STOPPED_FILES fact, got %+v", facts)
	}
	if strings.Contains(out, "Every other file was searched") {
		t.Fatalf("advisory falsely claims every other file was searched when a file was missing:\n%s", out)
	}
	for _, want := range []string{"1 searched", "1 with matches"} {
		if !strings.Contains(out, want) {
			t.Fatalf("advisory missing count %q:\n%s", want, out)
		}
	}
}

func TestSubmitVerdictInventoryUnaccountedReportsOmittedRowsAndLookup(t *testing.T) {
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load stock hints", err)
	formatter := guidance.NewStaticRejectFormatter(hints)

	for _, count := range []int{24, 25, 64, 65} {
		t.Run(fmt.Sprintf("groups_%d", count), func(t *testing.T) {
			groups := make([]scanfindings.InventoryGroup, 0, count)
			for i := range count {
				groups = append(groups, scanfindings.InventoryGroup{
					ID:      fmt.Sprintf("group:%03d", i),
					Scanner: "secrets",
					RuleID:  "token",
					Paths:   []string{"src/a.go"},
				})
			}
			issue := &runstate.InventoryIssue{
				ReportDocumentIssue: guidance.ReportDocumentIssue{
					Code:   policycode.SubmitVerdictInventoryUnaccounted,
					Reason: fmt.Sprintf("%d of %d scanner groups have no assessment and no set-aside", count, count),
					Count:  count,
				},
				Unaccounted: groups,
			}
			details := issue.Details()
			wantRowsOmitted := max(0, count-24)
			wantIDsOmitted := max(0, count-64)
			if details["unaccounted_groups_omitted"] != wantRowsOmitted {
				t.Fatalf("unaccounted_groups_omitted = %v, want %d", details["unaccounted_groups_omitted"], wantRowsOmitted)
			}
			if details["unaccounted_omitted"] != wantIDsOmitted {
				t.Fatalf("unaccounted_omitted = %v, want %d", details["unaccounted_omitted"], wantIDsOmitted)
			}

			data := map[string]any{
				"rejection_code":   policycode.SubmitVerdictInventoryUnaccounted.String(),
				"rejection_reason": issue.Reason,
				"next_steps":       `Use scan_query(view="groups") to inspect omitted rows or read a group's findings.`,
			}
			for k, v := range details {
				data[k] = v
			}
			rendered, fmtErr := formatter.Format(policycode.SubmitVerdictInventoryUnaccounted.String(), data)
			testutil.FailErr(t, "format inventory refusal", fmtErr)

			if wantRowsOmitted > 0 {
				if strings.Contains(rendered, "details.unaccounted_groups carries each group's") {
					t.Fatalf("refusal falsely claims details.unaccounted_groups carries every group when %d rows are omitted:\n%s", wantRowsOmitted, rendered)
				}
				if !strings.Contains(rendered, fmt.Sprintf("%d rows omitted", wantRowsOmitted)) || !strings.Contains(rendered, "scan_query") {
					t.Fatalf("refusal must report %d omitted rows and point to scan_query:\n%s", wantRowsOmitted, rendered)
				}
			}
		})
	}
}

func TestOrchestrateModePacingLimitsInlineToPermittedWork(t *testing.T) {
	dir := filepath.Join("..", "..", "config", "packs", "painted-wolf", "platform", "shared", "partials")
	invariants, err := os.ReadFile(filepath.Join(dir, "coordinator-mode-orchestrate-invariants-edits.md"))
	testutil.FailErr(t, "read orchestrate invariants", err)
	pacing, err := os.ReadFile(filepath.Join(dir, "coordinator-mode-orchestrate-pacing.md"))
	testutil.FailErr(t, "read orchestrate pacing", err)

	if !strings.Contains(string(invariants), "COORDINATOR_ORCHESTRATE_WRITE_DENIED") {
		t.Fatalf("expected orchestrate invariants to enforce COORDINATOR_ORCHESTRATE_WRITE_DENIED")
	}
	if strings.Contains(string(pacing), "execute inline") {
		t.Fatalf("orchestrate pacing contradicts COORDINATOR_ORCHESTRATE_WRITE_DENIED with unqualified 'execute inline':\n%s", string(pacing))
	}
}
