package tooloutput

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestClassifyEmitRejectAllowsStructuredTruncatedReceipt(t *testing.T) {
	results := make([]any, 0, 4096)
	for i := 0; i < 4096; i++ {
		results = append(results, map[string]any{"path": strings.Repeat("a", 256)})
	}
	raw, err := json.Marshal(map[string]any{
		"results":     results,
		"truncated":   true,
		"next_offset": 4096,
	})
	testutil.FailErr(t, "marshal", err)
	cap := 1024
	if len(raw) <= cap {
		t.Fatalf("test fixture must exceed spill cap: len=%d", len(raw))
	}
	if code, _ := ClassifyEmitReject("command", string(raw), cap); !code.IsZero() {
		t.Fatalf("truncated receipt should pass emit validation, got code=%q", code)
	}
}

func TestClassifyEmitRejectRejectsUnboundedCommand(t *testing.T) {
	content := strings.Repeat("y", DefaultMaxSpillFileBytes+1)
	code, data := ClassifyEmitReject("command", content, 0)
	if code != policycode.ToolResultTooLarge {
		t.Fatalf("code=%q want %q", code, policycode.ToolResultTooLarge)
	}
	if data["bytes"] != len(content) {
		t.Fatalf("bytes=%v want %d", data["bytes"], len(content))
	}
}

func TestClassifyEmitRejectStructuredSpillCap(t *testing.T) {
	raw, err := json.Marshal(map[string]any{
		"matches": []any{map[string]any{"path": "a.go", "line": 1, "content": strings.Repeat("y", 2000)}},
	})
	testutil.FailErr(t, "marshal", err)
	code, data := ClassifyEmitReject("command", string(raw), 1024)
	if code != policycode.ToolResultTooLarge {
		t.Fatalf("code=%q", code)
	}
	if data["reason"] != EmitReasonStructuredSpillCap {
		t.Fatalf("reason=%v", data["reason"])
	}
	if data["opaque_overflow"] != false {
		t.Fatalf("opaque_overflow=%v", data["opaque_overflow"])
	}
}

func TestClassifyEmitRejectOpaqueOverflow(t *testing.T) {
	content := strings.Repeat("z", 2048)
	code, data := ClassifyEmitReject("command", content, 1024)
	if code != policycode.ToolResultTooLarge {
		t.Fatalf("code=%q", code)
	}
	if data["reason"] != EmitReasonOpaqueOverflow {
		t.Fatalf("reason=%v", data["reason"])
	}
	if data["opaque_overflow"] != true {
		t.Fatalf("opaque_overflow=%v", data["opaque_overflow"])
	}
}

func TestClassifyEmitRejectAllowsTruncatedReceipt(t *testing.T) {
	raw, err := json.Marshal(map[string]any{"tail": strings.Repeat("x", 2048), "truncated": true})
	testutil.FailErr(t, "marshal", err)
	content := string(raw)
	if code, _ := ClassifyEmitReject("command", content, 1024); !code.IsZero() {
		t.Fatalf("expected pass with truncation receipt, got %q", code)
	}
}

func TestEnrichSpillCapRejectStructuredReason(t *testing.T) {
	raw, err := json.Marshal(map[string]any{"pack": map[string]any{"x": strings.Repeat("a", 2000)}})
	testutil.FailErr(t, "marshal", err)
	data := EnrichSpillCapReject("command", string(raw), 1024)
	if data["reason"] != EmitReasonStructuredSpillCap {
		t.Fatalf("reason=%v", data["reason"])
	}
}

func TestClassifyEmitRejectDoesNotReadReceiptFromOpaqueText(t *testing.T) {
	content := strings.Repeat("a", 2048) + `{"truncated":true}`
	if code, _ := ClassifyEmitReject("command", content, 1024); code != policycode.ToolResultTooLarge {
		t.Fatalf("opaque output reject=%q want %q", code, policycode.ToolResultTooLarge)
	}
}
