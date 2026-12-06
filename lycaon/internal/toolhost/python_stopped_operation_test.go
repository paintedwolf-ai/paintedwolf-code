package toolhost

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

func TestPythonTerminalAdmissionUsesRecordedOperationID(t *testing.T) {
	evidence := pythonadmission.NewMemoryEvidenceStore()
	for _, record := range []pythonadmission.AdmissionRecord{
		{OperationID: "first", Family: pythonruntime.EffectFilesystemRead, Operation: "open"},
		{OperationID: "second", Family: pythonruntime.EffectHTTP, Operation: "http.request"},
		{OperationID: "third", Family: pythonruntime.EffectFilesystemMetadata, Operation: "stat"},
	} {
		evidence.RecordAdmission(record)
	}
	for _, tc := range []struct {
		id, operation string
		http          bool
	}{
		{"first", "open", false},
		{"second", "http.request", true},
		{"third", "stat", false},
		{"missing", "", false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			stop := pythonruntime.TerminalStop{OperationID: tc.id, Code: pythonruntime.StopEffectNotAllowed}
			facts := pythonTerminalRejection(&portablepython.ToolResponse{Stop: &stop, AdmissionEvidence: evidence}).Data
			operation, hasOperation := facts["stopped_operation"]
			http, hasHTTP := facts["python_http_request"]
			if tc.operation == "" {
				if hasOperation || hasHTTP {
					t.Fatal("unmatched stop acquired operation facts")
				}
				return
			}
			if operation != tc.operation || http != tc.http {
				t.Fatalf("record %s returned operation %v, HTTP %v", tc.id, operation, http)
			}
		})
	}
}

func TestPythonGuestStoppedOperationAtEntries(t *testing.T) {
	if os.Getenv(portablepython.EnvImageDir) == "" && os.Getenv(pythonruntime.EnvEngineDir) == "" && os.Getenv("PW_REQUIRE_NATIVE_QUAL") != "1" {
		t.Skip("native Python qualification requires the staged image and engine")
	}
	svc, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "open portable Python", err)
	t.Cleanup(func() { testutil.FailErr(t, "close portable Python", svc.Close(t.Context())) })
	for _, probe := range []struct {
		name, statement, operation string
		http                       bool
	}{
		{"http", "import requests; requests.get('https://example.invalid/')", "http.request", true},
		{"filesystem", "open('blocked.txt', 'w')", "open", false},
	} {
		t.Run(probe.name, func(t *testing.T) {
			var direct *toolrejection.ToolReject
			f := programtest.New(t, programtest.Options{Context: func(_ string, tc *tools.ToolContext) {
				tc.Source.ReadOnly = true
				tc.Effects.ReportTerminalStop = func(stop *toolrejection.ToolReject) { direct = stop }
			}})
			runner := &portablePythonRunner{service: svc, boundary: f.Boundary}
			f.Runtime.PortablePython = runner
			const read = "with open('input.txt') as source: assert source.read() == 'fixture'"
			testutil.FailErr(t, "seed readable file", os.WriteFile(filepath.Join(f.Dir, "input.txt"), []byte("fixture"), 0o600))
			_, err := f.Invoke(t, t.Context(), "python", map[string]any{"code": read + "\n" + probe.statement}, runner.Run)
			testutil.FailErr(t, "invoke direct Python", err)
			if direct == nil || direct.Code != string(pythonruntime.StopEffectNotAllowed) || direct.Data["stopped_operation"] != probe.operation || direct.Data["python_http_request"] != probe.http {
				t.Fatalf("direct Python misclassified %s stop: %v", probe.name, direct)
			}
			test := "def test_operation():\n    " + read + "\n    " + probe.statement + "\n"
			testutil.FailErr(t, "seed pytest case", os.WriteFile(filepath.Join(f.Dir, "test_stop.py"), []byte(test), 0o600))
			raw, err := f.Call(t, t.Context(), "pytest -q test_stop.py")
			testutil.FailErr(t, "invoke managed pytest", err)
			var out command.ProgramOutcome
			testutil.FailErr(t, "decode managed pytest outcome", json.Unmarshal([]byte(raw), &out))
			if out.Refusal == nil || out.Refusal.Code != string(pythonruntime.StopEffectNotAllowed) || out.Refusal.Details["python_http_request"] != probe.http {
				t.Fatalf("managed pytest misclassified %s stop: %v", probe.name, out.Refusal)
			}
		})
	}
}
