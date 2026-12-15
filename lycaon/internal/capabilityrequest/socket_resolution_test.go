package capabilityrequest_test

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSocketResolutionGroupMatchesSocketResolveReject(t *testing.T) {
	want := map[api.ApiErrorCode]string{
		confine.SocketResolveInvalid:   isolation.CodeSocketPathInvalid,
		confine.SocketResolveNotFound:  isolation.CodeSocketPathNotFound,
		confine.SocketResolveNotSocket: isolation.CodeSocketPathNotSocket,
		confine.SocketResolveRefused:   isolation.CodeSocketPathRefused,
		confine.SocketResolveLimit:     isolation.CodeSocketPathLimit,
		confine.SocketResolveChanged:   isolation.CodeSocketPathChanged,
	}
	for _, code := range append(api.AllApiErrorCodeValues(), "", "unrecognized") {
		expected, mapped := want[code]
		if mapped != code.IsSocketResolution() {
			t.Fatalf("IsSocketResolution(%q) = %t, want %t", code, code.IsSocketResolution(), mapped)
		}
		if !mapped {
			expected = isolation.CodeSocketPathRefused
		}
		err := fmt.Errorf("inspect socket: %w", &confine.SocketResolveError{Code: code, Path: "/run/service.sock"})
		reject := capabilityrequest.SocketResolveReject(err)
		if reject == nil || reject.Code != expected {
			t.Fatalf("SocketResolveReject(%q) = %+v, want %q", code, reject, expected)
		}
	}
}
