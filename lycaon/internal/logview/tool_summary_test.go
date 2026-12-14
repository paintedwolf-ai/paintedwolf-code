package logview

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestToolSummaryRecallVariants(t *testing.T) {
	t.Run("scan record with data delegates to scanSummary", func(t *testing.T) {
		summary, failed := toolSummary(
			"recall",
			json.RawMessage(`{"record":{"view":"scan.summary"}}`),
			`{"record":{"view":"scan.summary","data":{"status":"complete","total_findings":3}}}`,
		)
		if failed || !strings.Contains(summary, "complete") {
			t.Fatalf("toolSummary(recall scan with data) = (%q, %t), want complete summary", summary, failed)
		}
	})

	t.Run("scan record without data falls back to scan label", func(t *testing.T) {
		summary, failed := toolSummary(
			"recall",
			json.RawMessage(`{"record":{"view":"scan.list"}}`),
			`{"record":{"view":"scan.list"}}`,
		)
		if failed || summary != "scan" {
			t.Fatalf("toolSummary(recall scan without data) = (%q, %t), want (\"scan\", false)", summary, failed)
		}
	})

	t.Run("non-scan recall summarizes inline args", func(t *testing.T) {
		summary, failed := toolSummary(
			"recall",
			json.RawMessage(`{"query":"handle:read#1"}`),
			`{"results":[]}`,
		)
		if failed || !strings.Contains(summary, "handle:read#1") {
			t.Fatalf("toolSummary(recall query) = (%q, %t), want query in summary", summary, failed)
		}
	})

	t.Run("non-scan recall with empty args falls back to result line", func(t *testing.T) {
		summary, failed := toolSummary(
			"recall",
			json.RawMessage(`{}`),
			"no matching records",
		)
		if failed || summary != "no matching records" {
			t.Fatalf("toolSummary(recall empty args) = (%q, %t), want result text", summary, failed)
		}
	})
}
