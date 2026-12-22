package terminal

import (
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
)

func TestTerminalReadSaveAsMetadataPreservesActionableFields(t *testing.T) {
	exit := 2
	payload := TerminalReadResult{
		ID:                     "term-1",
		BytesReturned:          512,
		Truncated:              true,
		PageContinuation:       true,
		EvictedBytes:           128,
		Running:                false,
		ExitCode:               &exit,
		StartCursor:            128,
		NextCursor:             640,
		AvailableThroughCursor: 1024,
		TruncationBanner:       "TERMINAL_OUTPUT_EVICTED\nTERMINAL_OUTPUT_CONTINUATION",
		Report: confine.Report{
			BoundaryRefusal: "sandbox_refused",
			SandboxRefusals: []confine.SandboxRefusal{{Operation: "file-read-data", Target: "/etc/secret"}},
		},
	}

	meta := terminalReadSaveAsMetadata("term-1", payload)
	if meta["id"] != "term-1" || meta["running"] != false {
		t.Fatalf("id/running mismatch: %+v", meta)
	}
	if meta["exit_code"] != 2 {
		t.Fatalf("exit_code = %v, want 2", meta["exit_code"])
	}
	if meta["start_cursor"] != int64(128) || meta["next_cursor"] != int64(640) || meta["available_through_cursor"] != int64(1024) {
		t.Fatalf("cursor fields missing or wrong: %+v", meta)
	}
	if meta["bytes_returned"] != 512 || meta["truncated"] != true || meta["page_continuation"] != true || meta["evicted_bytes"] != int64(128) {
		t.Fatalf("truncation/continuation fields missing or wrong: %+v", meta)
	}
	if meta["truncation_banner"] != payload.TruncationBanner {
		t.Fatalf("truncation_banner = %v, want %q", meta["truncation_banner"], payload.TruncationBanner)
	}
	if meta["boundary_refusal"] != "sandbox_refused" {
		t.Fatalf("boundary_refusal = %v, want sandbox_refused", meta["boundary_refusal"])
	}
	refusals, ok := meta["sandbox_refusals"].([]confine.SandboxRefusal)
	if !ok || len(refusals) != 1 {
		t.Fatalf("sandbox_refusals = %v, want 1 refusal", meta["sandbox_refusals"])
	}
}
