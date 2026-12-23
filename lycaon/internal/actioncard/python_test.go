package actioncard

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/rivo/uniseg"
)

func TestPythonTitleSanitizationAndFallbacks(t *testing.T) {
	t.Parallel()

	t.Run("purpose used identically in ForCall and ForResult", func(t *testing.T) {
		t.Parallel()
		args := map[string]any{"code": "print(1)", "purpose": "  Summarize\tQ4\n\rrevenue  "}
		call := ForCall(api.ToolCall{ID: "c1", Name: "python", Args: args})
		res := ForResult(ResultInput{Result: api.ToolResult{Tool: "python", ToolCallID: "c1", ToolArgs: args}})
		if call == nil || res == nil {
			t.Fatalf("expected non-nil descriptors, got call=%v res=%v", call, res)
		}
		if call.Label != "Summarize Q4 revenue" || res.Label != "Summarize Q4 revenue" {
			t.Fatalf("labels = (%q, %q), want %q", call.Label, res.Label, "Summarize Q4 revenue")
		}
		if call.Ran.Text != "print(1)" || res.Ran.Text != "print(1)" {
			t.Fatalf("ran texts = (%q, %q), want %q", call.Ran.Text, res.Ran.Text, "print(1)")
		}
	})

	t.Run("strips control and bidi characters", func(t *testing.T) {
		t.Parallel()
		raw := "Check \x00\x07\u202e\u2066\u200f\u061cmetrics\u202c\u2069"
		got := PythonTitle(map[string]any{"code": "x", "purpose": raw}, false)
		if got != "Check metrics" {
			t.Fatalf("PythonTitle = %q, want %q", got, "Check metrics")
		}
	})

	t.Run("cuts at 72 graphemes without splitting a grapheme cluster", func(t *testing.T) {
		t.Parallel()
		// 71 ASCII chars + 1 multi-rune ZWJ emoji + extra trailing char => 73 graphemes.
		emoji := "👨‍👩‍👧‍👦"
		raw := strings.Repeat("a", 71) + emoji + "Z"
		got := PythonTitle(map[string]any{"code": "x", "purpose": raw}, false)
		if n := uniseg.GraphemeClusterCount(got); n != 72 {
			t.Fatalf("grapheme count = %d, want 72 (%q)", n, got)
		}
		if !strings.HasSuffix(got, emoji) {
			t.Fatalf("emoji grapheme was split or dropped: %q", got)
		}

		// 71 ASCII chars + 1 combining grapheme (e + acute) + extra => 73 graphemes.
		combining := "e\u0301"
		raw2 := strings.Repeat("b", 71) + combining + "Z"
		got2 := PythonTitle(map[string]any{"code": "x", "purpose": raw2}, false)
		if n := uniseg.GraphemeClusterCount(got2); n != 72 || !strings.HasSuffix(got2, combining) {
			t.Fatalf("combining grapheme = %q (count=%d), want suffix %q", got2, uniseg.GraphemeClusterCount(got2), combining)
		}
	})

	t.Run("enforces byte budget without splitting grapheme clusters and falls back when first cluster exceeds budget", func(t *testing.T) {
		t.Parallel()
		// Single grapheme cluster with 5,000 combining marks (> 10 KB) must fall back cleanly.
		zalgo := "a" + strings.Repeat("\u0301", 5000)
		if got := BoundPythonTitleValue(zalgo); got != "" {
			t.Fatalf("oversized single cluster returned %d bytes, want empty", len(got))
		}
		if got := PythonTitle(map[string]any{"script": "report.py", "purpose": zalgo}, false); got != "Run report.py" {
			t.Fatalf("oversized single-cluster purpose = %q, want %q", got, "Run report.py")
		}

		// Multi-cluster string of 25-byte ZWJ emoji (20 clusters = 500 bytes, < 72 graphemes):
		// must stop before the cluster that would exceed pythonTitleMaxBytes (256) without splitting.
		emoji := "👨‍👩‍👧‍👦" // 25 bytes in UTF-8
		multi := strings.Repeat(emoji, 20)
		got := PythonTitle(map[string]any{"code": "x", "purpose": multi}, false)
		if len(got) > pythonTitleMaxBytes {
			t.Fatalf("multi-cluster title len = %d bytes, exceeds %d", len(got), pythonTitleMaxBytes)
		}
		wantClusters := pythonTitleMaxBytes / len(emoji)
		if n := uniseg.GraphemeClusterCount(got); n != wantClusters {
			t.Fatalf("multi-cluster title count = %d, want %d", n, wantClusters)
		}
		if got != strings.Repeat(emoji, wantClusters) {
			t.Fatalf("multi-cluster title split a grapheme cluster: %q", got)
		}
	})

	t.Run("fallbacks for blank, control-only, missing, and redacted purposes", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name     string
			args     map[string]any
			redacted bool
			want     string
		}{
			{"missing inline", map[string]any{"code": "print(1)"}, false, "Run Python"},
			{"blank inline", map[string]any{"code": "print(1)", "purpose": "   \t\n"}, false, "Run Python"},
			{"control and bidi only", map[string]any{"code": "print(1)", "purpose": "\x00\u202e\u2066"}, false, "Run Python"},
			{"redacted by span", map[string]any{"code": "print(1)", "purpose": "Use key"}, true, "Run Python"},
			{"redacted by marker", map[string]any{"code": "print(1)", "purpose": "Use " + secretmatch.RedactedMarker}, false, "Run Python"},
			{"script fallback", map[string]any{"script": "report.py", "purpose": "  "}, false, "Run report.py"},
			{"script fallback when purpose redacted", map[string]any{"script": "report.py", "purpose": "secret"}, true, "Run report.py"},
			{"module fallback", map[string]any{"module": "pytest"}, false, "Run module pytest"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				if got := PythonTitle(tc.args, tc.redacted); got != tc.want {
					t.Fatalf("PythonTitle = %q, want %q", got, tc.want)
				}
			})
		}
	})
}

func TestPythonOutcomesAndRowRules(t *testing.T) {
	t.Parallel()

	zero := 0
	one := 1
	cases := []struct {
		name       string
		result     api.ToolResult
		wantStatus string
		wantRow    []api.ActionFactKind
		wantOut    api.ActionResultOutcome
		wantExit   *int
		wantStop   string
	}{
		{
			name: "exit 0 without changes",
			result: api.ToolResult{
				Tool:      "python",
				ToolArgs:  map[string]any{"code": "print(1)", "purpose": "Check data"},
				CardFacts: []api.ActionFact{{Kind: api.ActionFactResult, Outcome: "passed", ExitCode: &zero}},
			},
			wantStatus: "done",
			wantRow:    []api.ActionFactKind{api.ActionFactResult},
			wantOut:    "passed",
			wantExit:   &zero,
		},
		{
			name: "exit 0 with changes shows files changed only on row",
			result: api.ToolResult{
				Tool:     "python",
				ToolArgs: map[string]any{"code": "write()", "purpose": "Write report"},
				CardFacts: []api.ActionFact{
					{Kind: api.ActionFactResult, Outcome: "passed", ExitCode: &zero},
					{Kind: api.ActionFactChanged, Files: 2},
				},
			},
			wantStatus: "done",
			wantRow:    []api.ActionFactKind{api.ActionFactChanged},
			wantOut:    "passed",
			wantExit:   &zero,
		},
		{
			name: "nonzero exit without changes",
			result: api.ToolResult{
				Tool:      "python",
				ToolArgs:  map[string]any{"code": "raise ValueError()"},
				CardFacts: []api.ActionFact{{Kind: api.ActionFactResult, Outcome: "failed", ExitCode: &one}},
			},
			wantStatus: "error",
			wantRow:    []api.ActionFactKind{api.ActionFactResult},
			wantOut:    "failed",
			wantExit:   &one,
		},
		{
			name: "nonzero exit with changes shows result then files changed",
			result: api.ToolResult{
				Tool:     "python",
				ToolArgs: map[string]any{"code": "partial()"},
				CardFacts: []api.ActionFact{
					{Kind: api.ActionFactResult, Outcome: "failed", ExitCode: &one},
					{Kind: api.ActionFactChanged, Files: 2},
				},
			},
			wantStatus: "error",
			wantRow:    []api.ActionFactKind{api.ActionFactResult, api.ActionFactChanged},
			wantOut:    "failed",
			wantExit:   &one,
		},
		{
			name: "stopped by host",
			result: api.ToolResult{
				Tool:     "python",
				ToolArgs: map[string]any{"code": "while True: pass"},
				CardFacts: []api.ActionFact{
					{Kind: api.ActionFactResult, Outcome: "failed"},
					{Kind: api.ActionFactStoppedBy, By: "host_stop", Code: "PYTHON_WORK_LIMIT_EXCEEDED"},
				},
			},
			wantStatus: "error",
			wantRow:    []api.ActionFactKind{api.ActionFactResult},
			wantOut:    "failed",
			wantStop:   "PYTHON_WORK_LIMIT_EXCEEDED",
		},
		{
			name: "cancelled",
			result: api.ToolResult{
				Tool:      "python",
				ToolArgs:  map[string]any{"code": "import time; time.sleep(30)"},
				CardFacts: []api.ActionFact{{Kind: api.ActionFactResult, Outcome: "interrupted"}},
			},
			wantStatus: "error",
			wantRow:    []api.ActionFactKind{api.ActionFactResult},
			wantOut:    "interrupted",
		},
		{
			name: "preview server started",
			result: api.ToolResult{
				Tool:      "python",
				ToolArgs:  map[string]any{"module": "http.server"},
				CardFacts: []api.ActionFact{{Kind: api.ActionFactResult, Outcome: "completed"}},
			},
			wantStatus: "done",
			wantRow:    []api.ActionFactKind{api.ActionFactResult},
			wantOut:    "completed",
		},
		{
			name: "refused before Python ran",
			result: api.ToolResult{
				Tool:     "python",
				ToolArgs: map[string]any{"code": ""},
				Outcome:  api.ToolResultOutcomeRejected,
				Codes:    []string{"TOOL_ARGS_INVALID"},
			},
			wantStatus: "error",
			wantRow:    []api.ActionFactKind{api.ActionFactResult},
			wantOut:    "refused",
			wantStop:   "TOOL_ARGS_INVALID",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			desc := ForResult(ResultInput{Result: tc.result})
			if desc == nil {
				t.Fatal("ForResult returned nil")
			}
			if desc.Status != tc.wantStatus {
				t.Fatalf("status = %q, want %q", desc.Status, tc.wantStatus)
			}
			if !slices.Equal(desc.Row, tc.wantRow) {
				t.Fatalf("row = %v, want %v", desc.Row, tc.wantRow)
			}
			resFact, ok := factOf(desc.Facts, api.ActionFactResult)
			if !ok || resFact.Outcome != tc.wantOut {
				t.Fatalf("result fact = (%+v, %v), want outcome %q", resFact, ok, tc.wantOut)
			}
			if (tc.wantExit == nil) != (resFact.ExitCode == nil) || (tc.wantExit != nil && *resFact.ExitCode != *tc.wantExit) {
				t.Fatalf("exit_code = %v, want %v", resFact.ExitCode, tc.wantExit)
			}
			stopFact, hasStop := factOf(desc.Facts, api.ActionFactStoppedBy)
			if tc.wantStop != "" && (!hasStop || stopFact.Code != tc.wantStop) {
				t.Fatalf("stopped_by = (%+v, %v), want code %q", stopFact, hasStop, tc.wantStop)
			}
		})
	}
}

func TestPythonCardReceiptLink(t *testing.T) {
	t.Parallel()
	zero := 0
	const receiptID = "11111111-2222-3333-4444-555555555555"

	withReceipt := ForResult(ResultInput{Result: api.ToolResult{
		Tool:            "python",
		ToolArgs:        map[string]any{"code": "print(1)"},
		CardFacts:       []api.ActionFact{{Kind: api.ActionFactResult, Outcome: "passed", ExitCode: &zero}},
		PythonReceiptID: receiptID,
	}})
	if withReceipt == nil {
		t.Fatal("expected descriptor")
	}
	var gotReceiptLink *api.ActionLink
	for i := range withReceipt.Links {
		if withReceipt.Links[i].Kind == linkReceipt {
			gotReceiptLink = &withReceipt.Links[i]
		}
	}
	if gotReceiptLink == nil || len(gotReceiptLink.Receipts) != 1 || gotReceiptLink.Receipts[0].ProgramID != receiptID {
		t.Fatalf("receipt link = %+v, want program_id=%q", gotReceiptLink, receiptID)
	}

	// A22 / legacy py-exec-...: no PythonReceiptID -> no Receipt link.
	withoutReceipt := ForResult(ResultInput{Result: api.ToolResult{
		Tool:      "python",
		ToolArgs:  map[string]any{"code": "print(1)"},
		CardFacts: []api.ActionFact{{Kind: api.ActionFactResult, Outcome: "passed", ExitCode: &zero}},
	}})
	if withoutReceipt == nil {
		t.Fatal("expected descriptor without receipt")
	}
	for _, link := range withoutReceipt.Links {
		if link.Kind == linkReceipt {
			t.Fatalf("unexpected receipt link when PythonReceiptID is empty: %+v", link)
		}
	}
}
