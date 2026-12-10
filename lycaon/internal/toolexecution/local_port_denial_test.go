package toolexecution

import (
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
)

// A declined composed card refuses a local port target with the code its
// single-axis or combined review gives for the same directions.
func TestComposedLocalPortDenialFollowsTheRequestedDirections(t *testing.T) {
	for _, tc := range []struct {
		port hitl.LocalPort
		want string
	}{
		{hitl.LocalPort{Port: 8080, Connect: true}, isolation.CodeLoopbackConnectDenied},
		{hitl.LocalPort{Port: 8080, Listen: true}, isolation.CodeLocalListenDenied},
		{hitl.LocalPort{AnyPort: true, Listen: true, Connect: true}, isolation.CodeLocalNetworkDenied},
	} {
		plan := &hitl.ApprovalPlan{Subject: hitl.ApprovalSubject{
			Kind:    hitl.ApprovalSubjectLocalPort,
			Targets: []hitl.ApprovalTarget{{Kind: "local_port", Label: tc.port.TargetLabel(), Details: tc.port.TargetDetails()}},
		}}
		if got, path := capabilityReviewDenialCodeAndPath(plan); got != tc.want || path != "" {
			t.Errorf("listen=%v connect=%v: code %q path %q, want %q", tc.port.Listen, tc.port.Connect, got, path, tc.want)
		}
	}
}
