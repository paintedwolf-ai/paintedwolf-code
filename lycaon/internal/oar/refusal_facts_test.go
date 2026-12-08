package oar

import (
	"math/bits"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
)

// Each refused capability family counts once, however many of its refusals
// are present, across every combination of families.
func TestRefusedCapabilityFamiliesCountsEachFamilyOnce(t *testing.T) {
	families := []func(*RefusalsFacts){
		func(r *RefusalsFacts) { r.RefusedReadGrants = []string{"/a"} },
		func(r *RefusalsFacts) { r.OrdinaryWriteGrants = []string{"/b"} },
		func(r *RefusalsFacts) { r.RefusedCredentialStorePaths = []string{"/c"} },
		func(r *RefusalsFacts) { r.UnsandboxedRefusals = []string{"x"} },
		func(r *RefusalsFacts) { r.RefusedListenPorts, r.RefusedConnectPorts = []string{"1"}, []string{"2"} },
		func(r *RefusalsFacts) { r.RefusedSignals = []string{"TERM"} },
		func(r *RefusalsFacts) { r.RefusedSocketPaths, r.OwnSocketReferenceAvailable = []string{"/s"}, true },
	}
	for mask := 0; mask < 1<<len(families); mask++ {
		gc := NewGuardContext()
		for i, set := range families {
			if mask&(1<<i) != 0 {
				set(&gc.Refusals)
			}
		}
		want := int64(bits.OnesCount(uint(mask)))
		if got := activation(gc)["paintedwolf.refused_capability_families"]; got != want {
			t.Fatalf("mask %07b: refused_capability_families = %v, want %d", mask, got, want)
		}
	}
}

// The outside-sandbox facts publish the transport and SSH causes' typed
// property.
func TestOutsideSandboxFactsFollowCauseProperty(t *testing.T) {
	for _, cause := range []confine.GitTransportCause{confine.GitTransportCauseNone, confine.GitTransportCauseEstablished, confine.GitTransportCauseSetupFailed, confine.GitTransportCauseLeaseEnded, confine.GitTransportCauseEndpointDenied, confine.GitTransportCauseDialFailed, confine.GitTransportCauseInvalidRequest, confine.GitTransportCauseUnknown} {
		gc := NewGuardContext()
		gc.Execution.GitTransportCause = string(cause)
		if got := activation(gc)["paintedwolf.git_transport_outside_sandbox"]; got != cause.OutsideSandbox() {
			t.Errorf("git_transport_outside_sandbox for %q = %v", cause, got)
		}
	}
	for _, cause := range []confine.SSHFailureCause{confine.SSHFailureNone, confine.SSHFailureHostKeyUnreadable, confine.SSHFailureHostKeyChanged, confine.SSHFailureHostKeyUnverified, confine.SSHFailureAgentRequired, confine.SSHFailureIdentitiesRequested, confine.SSHFailureRemoteOperation, confine.SSHFailureAgentUnavailable, confine.SSHFailurePublicKeyRejected} {
		gc := NewGuardContext()
		gc.Execution.SSHFailureCause = string(cause)
		if got := activation(gc)["paintedwolf.ssh_failure_outside_sandbox"]; got != cause.OutsideSandbox() {
			t.Errorf("ssh_failure_outside_sandbox for %q = %v", cause, got)
		}
	}
}
