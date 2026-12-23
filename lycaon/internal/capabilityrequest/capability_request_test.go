package capabilityrequest_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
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
	want := map[api.ApiErrorCode]policycode.Code{
		confine.SocketResolveInvalid:   policycode.SandboxSocketPathInvalid,
		confine.SocketResolveNotFound:  policycode.SandboxSocketPathNotFound,
		confine.SocketResolveNotSocket: policycode.SandboxSocketPathNotSocket,
		confine.SocketResolveRefused:   policycode.SandboxSocketPathRefused,
		confine.SocketResolveLimit:     policycode.SandboxSocketPathLimit,
		confine.SocketResolveChanged:   policycode.SandboxSocketPathChanged,
	}
	for _, code := range append(api.AllApiErrorCodeValues(), "", "unrecognized") {
		expected, mapped := want[code]
		if mapped != code.IsSocketResolution() {
			t.Fatalf("socket resolution declaration disagrees with policy for %q", code)
		}
		if !mapped {
			expected = policycode.SandboxSocketPathRefused
		}
		err := fmt.Errorf("inspect socket: %w", &confine.SocketResolveError{Code: code, Path: "/run/service.sock"})
		reject := capabilityrequest.SocketPathReject("/run/service.sock", err)
		if reject == nil || reject.Code != expected || !reject.ArgumentValidation {
			t.Fatalf("socket failure %v = %+v, want %s", err, reject, expected)
		}
	}
}

func TestSocketResolutionRefusalPreservesAvailablePath(t *testing.T) {
	const requested = "/run/service.sock"
	const resolved = "/run/resolved.sock"
	missing := &confine.SocketResolveError{Code: confine.SocketResolveNotFound, Path: resolved}
	var absent *confine.SocketResolveError
	for _, tc := range []struct {
		err  error
		want policycode.Code
		path string
	}{
		{errors.Join(errors.New("stat failed"), missing), policycode.SandboxSocketPathNotFound, resolved},
		{errors.New("sandbox_socket_path_not_found"), policycode.SandboxSocketPathRefused, requested},
		{absent, policycode.SandboxSocketPathRefused, requested},
		{nil, policycode.SandboxSocketPathRefused, requested},
	} {
		reject := capabilityrequest.SocketPathReject(requested, tc.err)
		if reject == nil || reject.Code != tc.want || reject.Data["path"] != tc.path || !reject.ArgumentValidation || !reject.BeforeEffect {
			t.Fatalf("socket failure %v = %+v, want %s for %s before effect", tc.err, reject, tc.want, tc.path)
		}
	}
	reject := capabilityrequest.SocketResolveReject(absent)
	if reject == nil || reject.Code != policycode.SandboxSocketPathRefused || len(reject.Data) != 0 || !reject.ArgumentValidation || !reject.BeforeEffect {
		t.Fatalf("absent resolution = %+v, want refusal without invented details", reject)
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
	if reject == nil || reject.Code != policycode.SandboxSocketPathRefused || !reject.BeforeEffect || !reject.ArgumentValidation || len(reject.Data) != 1 || reject.Data["reason"] != err.Error() {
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
	fields := toolcontract.CapabilityRequestFieldTable[*toolrejection.ToolReject]()
	if len(fields) == 0 {
		t.Fatal("no declared capability fields")
	}
	for _, field := range fields {
		recorded, refused := false, false
		for _, value := range values {
			args := map[string]any{"capability_request": map[string]any{field.Field: value}}
			request, reject := capabilityrequest.ParseCapabilityRequest(args)
			if reject != nil {
				refused = true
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
		if !recorded || !refused {
			t.Fatalf("%s did not exercise both outcomes: recorded=%t refused=%t", field.Field, recorded, refused)
		}
	}
}
