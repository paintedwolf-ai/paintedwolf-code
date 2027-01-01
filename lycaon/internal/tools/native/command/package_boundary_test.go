package command

import (
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestForegroundResultTurnsDeniedPackageHostIntoDedicatedRecovery(t *testing.T) {
	t.Parallel()
	boundary := confine.Boundary{Applied: true, Network: confine.NetworkProxyOnly}
	result := &hostcmd.Result{
		Network: []confine.EgressHost{{Host: "gitea.example.com", Port: 443, Allowed: false}},
		Report:  confine.ReportOf(boundary).WithRemotePackageExecution([]string{"proxy.golang.org"}, nil),
	}
	appendBoundaryNotes("command", "session", RunOutcome{Boundary: boundary}, result)
	if result.BoundaryRefusal != string(confine.AttributionSubject) {
		t.Fatalf("boundary refusal = %q", result.BoundaryRefusal)
	}
	if len(result.GuidanceCodes) != 1 || result.GuidanceCodes[0] != policycode.RemotePackageExecutionDestinationDenied {
		t.Fatalf("codes = %v", result.GuidanceCodes)
	}
	if result.Observation.Destination != "gitea.example.com" {
		t.Fatalf("destination = %q", result.Observation.Destination)
	}
}

func TestForegroundResultKeepsAllowedPackageRegistryQuiet(t *testing.T) {
	t.Parallel()
	boundary := confine.Boundary{Applied: true, Network: confine.NetworkProxyOnly}
	result := &hostcmd.Result{
		Network: []confine.EgressHost{{Host: "proxy.golang.org", Port: 443, Allowed: true}},
		Report:  confine.ReportOf(boundary).WithRemotePackageExecution([]string{"proxy.golang.org"}, nil),
	}
	appendBoundaryNotes("command", "session", RunOutcome{Boundary: boundary}, result)
	if result.BoundaryRefusal != "" || len(result.GuidanceCodes) != 0 {
		t.Fatalf("allowed registry stamped refusal: %+v", result)
	}
}

func TestBackgroundOutputPreservesRemotePackageBoundaryAndRecovery(t *testing.T) {
	t.Parallel()
	boundary := confine.Boundary{Applied: true, Network: confine.NetworkProxyOnly}
	report := confine.ReportOf(boundary).WithRemotePackageExecution([]string{"proxy.golang.org"}, nil)
	outFacts := &tools.ToolInvocationOut{}
	payload := observeBackgroundOutput(
		tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "session"},
			Effects:  tools.InvocationEffects{Out: outFacts},
		},
		commandOutput{Handle: "process", Running: false},
		bgprocess.SpawnConfinement(boundary, confine.SpawnFacts{
			Report: report,
			Network: func() []confine.EgressHost {
				return []confine.EgressHost{{Host: "gitea.example.com", Port: 443, Allowed: false}}
			},
		}),
		"",
		osprocess.Ended{},
	)
	if payload.RemotePackageExecution == nil ||
		payload.RemotePackageExecution.NetworkScope != confine.RemotePackageNetworkScopeRegistryOnly {
		t.Fatalf("remote package boundary = %+v", payload.RemotePackageExecution)
	}
	if payload.BoundaryRefusal != string(confine.AttributionSubject) {
		t.Fatalf("boundary refusal = %q", payload.BoundaryRefusal)
	}
	if outFacts.Facts.PrimaryCode().String() != policycode.RemotePackageExecutionDestinationDenied.String() {
		t.Fatalf("codes = %v", outFacts.Facts.Codes)
	}
	if outFacts.Facts.Confine.Destination != "gitea.example.com" {
		t.Fatalf("destination = %q", outFacts.Facts.Confine.Destination)
	}
}

func TestBackgroundOutputDoesNotClassifyOrdinaryLiveOutputAsRefusal(t *testing.T) {
	t.Parallel()
	boundary := confine.Boundary{Applied: true, Network: confine.NetworkProxyOnly}
	outFacts := &tools.ToolInvocationOut{}
	payload := observeBackgroundOutput(
		tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "session"},
			Effects:  tools.InvocationEffects{Out: outFacts},
		},
		commandOutput{
			Handle:  "process",
			Running: true,
			Chunks:  []bgprocess.OutputChunk{{Text: "permission denied by the remote service"}},
		},
		bgprocess.SpawnConfinement(boundary, confine.SpawnFacts{Report: confine.ReportOf(boundary)}),
		"",
		osprocess.Ended{},
	)
	if payload.BoundaryRefusal != "" {
		t.Fatalf("boundary refusal = %q", payload.BoundaryRefusal)
	}
	if len(outFacts.Facts.Codes) != 0 {
		t.Fatalf("codes = %v", outFacts.Facts.Codes)
	}
}

func TestBackgroundOutputPreservesTerminationWithoutRepeatingFailure(t *testing.T) {
	for _, reason := range []bgprocess.TerminationReason{bgprocess.TerminationTimedOut, bgprocess.TerminationStoppedByAgent, bgprocess.TerminationStoppedByUser, bgprocess.TerminationExited, ""} {
		outFacts := &tools.ToolInvocationOut{}
		observeBackgroundOutput(tools.ToolContext{Effects: tools.InvocationEffects{Out: outFacts}}, commandOutput{}, bgprocess.SpawnConfinement(confine.Boundary{Applied: true}, confine.SpawnFacts{}), reason, osprocess.Ended{})
		obs := outFacts.Facts.Confine
		if obs.TerminationReason != string(reason) || len(obs.FailedStages) != 0 {
			t.Fatalf("output polling changed termination or repeated failure: %+v", obs)
		}
	}
}
