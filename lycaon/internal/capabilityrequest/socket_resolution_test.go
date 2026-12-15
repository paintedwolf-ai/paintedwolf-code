package capabilityrequest_test

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSocketResolutionGroupMatchesSocketResolveReject(t *testing.T) {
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
			t.Fatalf("IsSocketResolution(%q) = %t, want %t", code, code.IsSocketResolution(), mapped)
		}
		if !mapped {
			expected = policycode.SandboxSocketPathRefused
		}
		err := fmt.Errorf("inspect socket: %w", &confine.SocketResolveError{Code: code, Path: "/run/service.sock"})
		reject := capabilityrequest.SocketPathReject("/run/service.sock", err)
		if reject == nil || reject.Code != expected {
			t.Fatalf("SocketPathReject(%q) = %+v, want %q", code, reject, expected)
		}
	}
}
