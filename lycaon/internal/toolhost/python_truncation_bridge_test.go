package toolhost

import (
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

func TestCommandPythonResponseCarriesTruncationReceiptAndEffects(t *testing.T) {
	resp := &portablepython.ToolResponse{
		ExecutionID:     "exec-trunc-1",
		ReceiptID:       "rcpt-trunc-1",
		ExitCode:        0,
		Stdout:          "preview-out",
		Stderr:          "preview-err",
		StdoutTruncated: true,
		StderrTruncated: true,
		Settlement: &pythonruntime.SettlementReport{
			Published: []pythonruntime.PublishedChange{{Target: pythonruntime.CanonicalTarget{RelPath: "a.txt"}}},
		},
		Stop: &pythonruntime.TerminalStop{
			Code:   pythonruntime.StopWorkLimitExceeded,
			Reason: "fuel exhausted",
		},
	}

	got := commandPythonResponseFromTool(resp)
	if !got.StdoutTruncated || !got.StderrTruncated {
		t.Fatalf("expected both truncation flags carried through bridge, got %+v", got)
	}
	if got.ExecutionID != "exec-trunc-1" || got.ReceiptID != "rcpt-trunc-1" {
		t.Fatalf("expected execution/receipt identity carried through bridge, got %+v", got)
	}
	if !got.HasEffects {
		t.Fatalf("expected HasEffects=true when publications landed, got %+v", got)
	}
	if got.StopCode != string(pythonruntime.StopWorkLimitExceeded) || got.StopMsg != "fuel exhausted" {
		t.Fatalf("expected guest stop preserved, got %+v", got)
	}
}
