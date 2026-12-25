package toolhost

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/httpevidence"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil/pyhttpfixture"

	"github.com/lycaon/lycaon/internal/tools"
)

func TestPythonManagedHTTPStopFacts(t *testing.T) {
	hops := httpevidence.RedirectHops{{Status: 307, URL: "https://example.org/start", Location: "https://example.org/next"}}
	wantHops := []any{map[string]any{"status": 307, "url": "https://example.org/start", "location": "https://example.org/next"}}
	refs := []string{"{{paintedwolf-secret:00000000-0000-4000-8000-000000000001}}"}
	for _, tc := range []struct {
		name string
		stop pythonruntime.TerminalStop
		want map[string]any
	}{
		{"protected redirect", pythonruntime.TerminalStop{Code: policycode.HttpRequestFailed, Redirects: hops, RedirectSecretReferences: refs}, map[string]any{"redirects": wantHops, "redirect_secret_references": refs}},
		{"outside slot", pythonruntime.TerminalStop{Code: policycode.SecretReferenceOutsideSink, SecretRequestPosition: "json_key"}, map[string]any{"secret_request_position": "json_key"}},
		{"unrelated stop", pythonruntime.TerminalStop{Code: policycode.CommandRevisionConflict}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reject := pythonTerminalRejectionForTurn(&portablepython.ToolResponse{Stop: &tc.stop}, tools.ToolContext{}, nil)
			if reject.Code.String() != tc.stop.Code.String() || reject.Data["python_guest"] != true {
				t.Fatal("terminal refusal lost its code or Python provenance")
			}
			for _, key := range []string{"redirects", "redirect_secret_references", "secret_request_position"} {
				want, expected := tc.want[key]
				got, present := reject.Data[key]
				if present != expected || !reflect.DeepEqual(got, want) {
					t.Errorf("incorrect direct Python refusal field %s", key)
				}
			}
		})
	}
}

func TestWorkerHTTPFailureMatchesPythonOwner(t *testing.T) {
	evidence := pythonadmission.NewMemoryEvidenceStore()
	evidence.RecordAdmission(pythonadmission.AdmissionRecord{OperationID: "request-1", Family: pythonruntime.EffectHTTP, Operation: "http.request"})
	response := &portablepython.ToolResponse{
		ExecutionID: "worker-execution", Backend: pythonruntime.BackendNativeAOT, ExitCode: 1, AdmissionEvidence: evidence,
		Stop: &pythonruntime.TerminalStop{OperationID: "request-1", Code: policycode.HttpRequestFailed, Reason: "response ended before completion"},
	}
	got := pythonTerminalRejectionForTurn(response, tools.ToolContext{}, nil)
	if !reflect.DeepEqual(got, pyhttpfixture.WorkerHTTPFailure()) {
		t.Fatalf("worker render fixture differs from direct Python terminal observation: %+v", got)
	}
}
