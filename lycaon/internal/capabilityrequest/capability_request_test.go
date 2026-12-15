package capabilityrequest_test

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestMalformedCapabilityRequestsRefuseWithTheirFieldCode(t *testing.T) {
	cases := []struct {
		request any
		want    policycode.Code
	}{
		{"process_control", policycode.SandboxCapabilityRequestInvalid},
		{map[string]any{"write_root": []any{}}, policycode.SandboxCapabilityRequestInvalid},
		{map[string]any{"read_path": "relative"}, policycode.SandboxCapabilityRequestInvalid},
		{map[string]any{"host_resources": []any{"gpu|"}}, policycode.SandboxCapabilityRequestInvalid},
		{map[string]any{"socket_paths": float64(1)}, policycode.SandboxSocketPathInvalid},
		{map[string]any{"socket_paths": []any{}}, policycode.SandboxSocketPathInvalid},
		{map[string]any{"socket_paths": []any{" "}}, policycode.SandboxSocketPathInvalid},
		{map[string]any{"direct_ip": float64(1)}, policycode.SandboxDirectIpRequestInvalid},
		{map[string]any{"direct_ip": map[string]any{"ports": []any{}}}, policycode.SandboxDirectIpRequestInvalid},
		{map[string]any{"direct_ip": map[string]any{"declared_destinations": float64(1)}}, policycode.SandboxDirectIpRequestInvalid},
	}
	for _, tc := range cases {
		req, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": tc.request})
		if req != nil || reject == nil {
			t.Fatalf("capability_request %#v = (%v, %v), want a refusal", tc.request, req, reject)
		}
		if reject.Code != tc.want || !reject.ArgumentValidation {
			t.Fatalf("capability_request %#v refused with %s (argument validation %t), want %s", tc.request, reject.Code, reject.ArgumentValidation, tc.want)
		}
	}
}

func TestSocketResolutionFailuresRefuseWithTheirCode(t *testing.T) {
	cases := []struct {
		err  error
		want policycode.Code
	}{
		{&confine.SocketResolveError{Code: confine.SocketResolveInvalid}, policycode.SandboxSocketPathInvalid},
		{&confine.SocketResolveError{Code: confine.SocketResolveNotFound}, policycode.SandboxSocketPathNotFound},
		{&confine.SocketResolveError{Code: confine.SocketResolveNotSocket}, policycode.SandboxSocketPathNotSocket},
		{&confine.SocketResolveError{Code: confine.SocketResolveRefused}, policycode.SandboxSocketPathRefused},
		{&confine.SocketResolveError{Code: confine.SocketResolveLimit}, policycode.SandboxSocketPathLimit},
		{&confine.SocketResolveError{Code: confine.SocketResolveChanged}, policycode.SandboxSocketPathChanged},
		{errors.New("stat failed"), policycode.SandboxSocketPathRefused},
	}
	for _, tc := range cases {
		reject := capabilityrequest.SocketPathReject("/run/service.sock", tc.err)
		if reject == nil || reject.Code != tc.want {
			t.Fatalf("socket failure %v = %+v, want %s", tc.err, reject, tc.want)
		}
	}
}

func TestSocketResolutionEvidenceDoesNotInventDetails(t *testing.T) {
	t.Parallel()
	var absent *confine.SocketResolveError
	for _, err := range []error{nil, absent, errors.Join(errors.New("resolve failed"), absent)} {
		reject := capabilityrequest.SocketResolveReject(err)
		if reject == nil || reject.Code != policycode.SandboxSocketPathRefused || !reject.BeforeEffect || !reject.ArgumentValidation || len(reject.Data) != 0 {
			t.Fatalf("absent resolution %T produced %+v", err, reject)
		}
	}
	err := errors.New("stat failed")
	reject := capabilityrequest.SocketResolveReject(err)
	if reject == nil || reject.Code != policycode.SandboxSocketPathRefused || len(reject.Data) != 1 || reject.Data["reason"] != err.Error() {
		t.Fatalf("unstructured failure lost its reason or gained a path: %+v", reject)
	}
}

// Each declared field, for every value shape, either records the capability
// its table entry names, which the tool contract check then requires, or
// refuses with a typed code. At least one shape must record it.
func TestEveryCapabilityRequestFieldRecordsItsCapabilityOrRefuses(t *testing.T) {
	values := []any{
		nil, true, false, float64(1), "gpu", "/tmp/sample",
		map[string]any{}, map[string]any{"ports": []any{float64(8080)}}, map[string]any{"unknown": true},
		[]any{}, []any{"gpu"}, []any{"/tmp/sample"},
	}
	for _, field := range toolcontract.CapabilityRequestFieldTable[*toolrejection.ToolReject]() {
		recorded := false
		for _, value := range values {
			args := map[string]any{"capability_request": map[string]any{field.Field: value}}
			request, reject := capabilityrequest.ParseCapabilityRequest(args)
			if reject != nil {
				if request != nil || reject.Code.IsZero() || !reject.ArgumentValidation {
					t.Fatalf("%s %#v = (%v, %+v), want a typed argument refusal alone", field.Field, value, request, reject)
				}
				continue
			}
			if request == nil {
				t.Fatalf("%s %#v yielded neither a capability nor a refusal", field.Field, value)
			}
			recorded = true
			if capabilityrequest.ValidateCapabilityContract("sample", toolcontract.Contract{Capabilities: ^field.Capability}, args) == nil {
				t.Fatalf("%s %#v parsed without recording its capability", field.Field, value)
			}
			if reject := capabilityrequest.ValidateCapabilityContract("sample", toolcontract.Contract{Capabilities: field.Capability}, args); reject != nil {
				t.Fatalf("%s %#v refused by a contract declaring its capability: %+v", field.Field, value, reject)
			}
		}
		if !recorded {
			t.Fatalf("no value shape records %s", field.Field)
		}
	}
}
