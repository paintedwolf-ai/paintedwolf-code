package toolhost

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestCommandPythonResponseCarriesTruncationReceiptAndEffects(t *testing.T) {
	resp := &portablepython.ToolResponse{
		ExecutionID:          "exec-trunc-1",
		ReceiptID:            "rcpt-trunc-1",
		Backend:              pythonruntime.BackendNativeAOT,
		EngineTag:            "test-engine",
		ExitCode:             0,
		Stdout:               "preview-out",
		Stderr:               "preview-err",
		StdoutTruncated:      true,
		StderrTruncated:      true,
		StageStdoutDelivered: true,
		StageStderrDelivered: true,
		Settlement: &pythonruntime.SettlementReport{
			Published: []pythonruntime.PublishedChange{{Target: pythonruntime.CanonicalTarget{RelPath: "a.txt"}}},
		},
		Stop: &pythonruntime.TerminalStop{
			Code:   pythonruntime.StopWorkLimitExceeded,
			Reason: "fuel exhausted",
		},
		Usage: pythonruntime.ResourceUsage{GuestWork: 42},
	}

	got := commandPythonResponseFromTool(resp)
	if !got.StdoutTruncated || !got.StderrTruncated {
		t.Fatalf("expected both truncation flags carried through bridge, got %+v", got)
	}
	if !got.StageStdoutDelivered || !got.StageStderrDelivered {
		t.Fatalf("expected stage delivery flags carried through bridge, got %+v", got)
	}
	if got.ExecutionID != "exec-trunc-1" || got.ReceiptID != "rcpt-trunc-1" {
		t.Fatalf("expected execution/receipt identity carried through bridge, got %+v", got)
	}
	if got.Backend != string(pythonruntime.BackendNativeAOT) || got.EngineTag != "test-engine" {
		t.Fatalf("expected runtime identity carried through bridge, got %+v", got)
	}
	if got.EffectCertainty != toolcontract.EffectCompleted {
		t.Fatalf("expected EffectCertainty=%q when publications landed, got %q", toolcontract.EffectCompleted, got.EffectCertainty)
	}
	if got.BeforeEffect {
		t.Fatalf("expected BeforeEffect=false after publication, got true")
	}
	if got.StopCode != string(pythonruntime.StopWorkLimitExceeded) || got.StopMsg != "fuel exhausted" {
		t.Fatalf("expected guest stop preserved, got %+v", got)
	}
}

func TestCommandPythonResponseEffectCertaintyAndBeforeEffect(t *testing.T) {
	t.Run("partial or errored HTTP response preserves EffectUnknown", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			rec  pythonadmission.HTTPRecord
		}{
			{name: "partial failure after response start", rec: pythonadmission.HTTPRecord{Method: "POST", URL: "https://example.test/mutate", Status: 200, PartialFailure: true}},
			{name: "connection reset after request sent", rec: pythonadmission.HTTPRecord{Method: "POST", URL: "https://example.test/mutate", Error: "unexpected EOF"}},
			{name: "zero status attempted request", rec: pythonadmission.HTTPRecord{Method: "POST", URL: "https://example.test/mutate", Status: 0}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				adm := pythonadmission.NewMemoryEvidenceStore()
				adm.RecordHTTP(tc.rec)
				resp := &portablepython.ToolResponse{
					ExecutionID:       "exec-http-uncertain",
					ReceiptID:         "rcpt-http-uncertain",
					ExitCode:          1,
					AdmissionEvidence: adm,
					Stop: &pythonruntime.TerminalStop{
						Code:   pythonruntime.StopEffectNotAllowed,
						Reason: "upstream failed mid-response",
					},
					Usage: pythonruntime.ResourceUsage{GuestWork: 100},
				}
				got := commandPythonResponseFromTool(resp)
				if got.EffectCertainty != toolcontract.EffectUnknown {
					t.Fatalf("expected EffectUnknown for %s, got %q", tc.name, got.EffectCertainty)
				}
				if got.BeforeEffect {
					t.Fatalf("expected BeforeEffect=false for %s", tc.name)
				}
			})
		}
	})

	t.Run("genuine pre-launch refusal sets NoEffect and BeforeEffect", func(t *testing.T) {
		resp := &portablepython.ToolResponse{
			ExecutionID: "exec-prelaunch",
			ExitCode:    1,
			Stop: &pythonruntime.TerminalStop{
				Code:   "COMMAND_OPERAND_INVALID",
				Reason: "missing console entry",
			},
			Usage: pythonruntime.ResourceUsage{GuestWork: 0},
		}
		got := commandPythonResponseFromTool(resp)
		if got.EffectCertainty != toolcontract.NoEffect {
			t.Fatalf("expected NoEffect for pre-launch refusal, got %q", got.EffectCertainty)
		}
		if !got.BeforeEffect {
			t.Fatal("expected BeforeEffect=true for pre-launch refusal")
		}
	})

	t.Run("partial settlement failure preserves EffectUnknown", func(t *testing.T) {
		resp := &portablepython.ToolResponse{
			ExecutionID: "exec-partial-pub",
			ReceiptID:   "rcpt-partial-pub",
			Settlement: &pythonruntime.SettlementReport{
				Published:      []pythonruntime.PublishedChange{{Target: pythonruntime.CanonicalTarget{RelPath: "a.txt"}}},
				PartialFailure: errors.New("second file conflicted"),
			},
			Usage: pythonruntime.ResourceUsage{GuestWork: 50},
		}
		got := commandPythonResponseFromTool(resp)
		if got.EffectCertainty != toolcontract.EffectUnknown {
			t.Fatalf("expected EffectUnknown for partial publication failure, got %q", got.EffectCertainty)
		}
		if got.BeforeEffect {
			t.Fatal("expected BeforeEffect=false for partial publication failure")
		}
	})
}
