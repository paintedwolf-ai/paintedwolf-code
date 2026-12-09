package capabilityrequest_test

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/policycode"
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
