package command_test

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

func TestManagedPytestHTTPStopFacts(t *testing.T) {
	hops := []any{map[string]any{"url": "https://example.org/start", "location": "https://example.org/next"}}
	refs := []string{"{{paintedwolf-secret:00000000-0000-4000-8000-000000000001}}"}
	for _, tc := range []struct {
		name string
		stop command.PythonExecutionResponse
		want map[string]any
	}{
		{"protected redirect", command.PythonExecutionResponse{StopCode: "HTTP_REQUEST_FAILED", Redirects: hops, RedirectSecretReferences: refs}, map[string]any{"redirects": hops, "redirect_secret_references": []any{refs[0]}}},
		{"outside slot", command.PythonExecutionResponse{StopCode: toolrejection.SecretReferenceOutsideSinkCode, SecretRequestPosition: "json_key"}, map[string]any{"secret_request_position": "json_key"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &recordingPythonRunner{fn: func(context.Context, command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
				return tc.stop, nil
			}}
			fx := newPythonCommandFixture(t, runner)
			raw, err := fx.Call(t, t.Context(), "pytest -q")
			testutil.FailErr(t, "run managed pytest refusal", err)
			var out command.ProgramOutcome
			testutil.FailErr(t, "decode managed pytest refusal", json.Unmarshal([]byte(raw), &out))
			if runner.count() != 1 || out.Refusal == nil || out.Refusal.Code != tc.stop.StopCode || out.Refusal.Details["python_guest"] != true {
				t.Fatal("command refusal lost its code or Python provenance")
			}
			for _, key := range []string{"redirects", "redirect_secret_references", "secret_request_position"} {
				want, expected := tc.want[key]
				got, present := out.Refusal.Details[key]
				if present != expected || !reflect.DeepEqual(got, want) {
					t.Errorf("incorrect pytest refusal field %s", key)
				}
			}
		})
	}
}
