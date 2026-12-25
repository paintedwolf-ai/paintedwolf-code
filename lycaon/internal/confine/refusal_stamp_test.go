package confine_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStampRefusalRequiresObservedBrokerDenial(t *testing.T) {
	for _, tc := range []struct {
		name    string
		applied bool
		hosts   []confine.EgressHost
		want    bool
	}{
		{name: "no observation", applied: true},
		{name: "allowed connection", applied: true, hosts: []confine.EgressHost{{Host: "service.test", Allowed: true}}},
		{name: "upstream refused connection", applied: true, hosts: []confine.EgressHost{{Host: "service.test", Allowed: true, Outcome: "connect_failed", DialError: "permission denied"}}},
		{name: "unapplied boundary", hosts: []confine.EgressHost{{Host: "service.test", Allowed: false}}},
		{name: "unnamed observation", applied: true, hosts: []confine.EgressHost{{Allowed: false}}},
		{name: "broker denied connection", applied: true, hosts: []confine.EgressHost{{Host: "service.test", Port: 8443, Allowed: false}}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stamped := confine.StampRefusal("command", "sess",
				confine.Boundary{Applied: tc.applied, Network: confine.NetworkProxyOnly},
				confine.RefusalContext{MediatedNetwork: tc.hosts})
			if stamped.Observation.HasSignal(confine.SignalBoundaryRefused) != tc.want {
				t.Fatalf("observation = %+v, want refusal %t", stamped.Observation, tc.want)
			}
			if !tc.want {
				if stamped.Attribution != "" || len(stamped.GuidanceCodes) != 0 || stamped.Observation.Destination != "" {
					t.Fatalf("unobserved refusal: %+v", stamped)
				}
				return
			}
			if stamped.Attribution != confine.AttributionSubject || !slices.Equal(stamped.GuidanceCodes, []policycode.Code{policycode.SandboxBoundaryRefused}) {
				t.Fatalf("broker refusal = %+v", stamped)
			}
			if stamped.Observation.Destination != "service.test:8443" || stamped.Observation.Port != 8443 {
				t.Fatalf("broker destination = %+v", stamped.Observation)
			}
		})
	}
}

func TestStampRefusalPreservesAppliedSocksFactWithoutClaimingFailure(t *testing.T) {
	stamped := confine.StampRefusal("command", "sess",
		confine.Boundary{Applied: true, Network: confine.NetworkProxyOnly, SocksProxyEnv: true},
		confine.RefusalContext{})
	if !slices.Equal(stamped.Observation.Signals, []string{confine.SignalSocksProxy}) || stamped.Attribution != "" {
		t.Fatalf("applied boundary = %+v", stamped)
	}
}

func TestRemotePackageDeniedDestinationSupersedesGenericSandboxRecovery(t *testing.T) {
	t.Parallel()
	boundary := confine.Boundary{Applied: true, Network: confine.NetworkProxyOnly}
	stamped := confine.StampRefusal(
		"command", "session", boundary,
		confine.RefusalContext{
			RemotePackageExecution: confine.NewRemotePackageExecutionBoundary([]string{"proxy.golang.org"}, nil),
			MediatedNetwork: []confine.EgressHost{
				{Host: "proxy.golang.org", Port: 443, Allowed: true},
				{Host: "gitea.example.com", Port: 8443, Allowed: false},
				{Host: "telemetry.example.com", Port: 8443, Allowed: false},
			},
		},
	)
	if stamped.Attribution != confine.AttributionSubject {
		t.Fatalf("attribution = %q", stamped.Attribution)
	}
	if !slices.Equal(stamped.GuidanceCodes, []policycode.Code{policycode.RemotePackageExecutionDestinationDenied}) {
		t.Fatalf("codes = %v", stamped.GuidanceCodes)
	}
	if stamped.Observation.DenialSubject != confine.DenialSubjectPackageHost {
		t.Fatalf("subject = %q", stamped.Observation.DenialSubject)
	}
	if stamped.Observation.Destination != "gitea.example.com:8443" {
		t.Fatalf("destination = %q", stamped.Observation.Destination)
	}
	if !stamped.Observation.HasSignal(confine.SignalRemotePackageDestinationDenied) {
		t.Fatalf("signals = %v", stamped.Observation.Signals)
	}
}

func TestRemotePackageReviewedRegistryDeniedByStrongerPolicyIsNotMisclassified(t *testing.T) {
	t.Parallel()
	stamped := confine.StampRefusal(
		"command", "session", confine.Boundary{Applied: true, Network: confine.NetworkProxyOnly},
		confine.RefusalContext{
			RemotePackageExecution: confine.NewRemotePackageExecutionBoundary([]string{"proxy.golang.org"}, nil),
			MediatedNetwork:        []confine.EgressHost{{Host: "proxy.golang.org", Allowed: false}},
		},
	)
	if stamped.Attribution != confine.AttributionSubject || !slices.Equal(stamped.GuidanceCodes, []policycode.Code{policycode.SandboxBoundaryRefused}) {
		t.Fatalf("reviewed registry deny misclassified as package scope: %+v", stamped)
	}
}

func TestRemotePackageAllowedRegistryDoesNotStateARefusal(t *testing.T) {
	t.Parallel()
	stamped := confine.StampRefusal(
		"command", "session", confine.Boundary{Applied: true, Network: confine.NetworkProxyOnly},
		confine.RefusalContext{
			RemotePackageExecution: confine.NewRemotePackageExecutionBoundary(nil, nil),
			MediatedNetwork:        []confine.EgressHost{{Host: "proxy.golang.org", Allowed: true}},
		},
	)
	if stamped.Attribution != "" || len(stamped.GuidanceCodes) != 0 {
		t.Fatalf("allowed registry stamped refusal: %+v", stamped)
	}
}

func TestRemotePackageReportStatesTheCompleteAppliedBoundary(t *testing.T) {
	t.Parallel()
	report := confine.ReportOf(confine.Boundary{Applied: true, Network: confine.NetworkProxyOnly}).
		WithRemotePackageExecution([]string{"sum.golang.org", "proxy.golang.org", "sum.golang.org"}, nil)
	payload, err := json.Marshal(report)
	testutil.FailErr(t, "marshal report", err)
	var decoded struct {
		Remote struct {
			Environment               string   `json:"environment"`
			AmbientCredentialsRemoved bool     `json:"ambient_credentials_removed"`
			ProtectedReadsDenied      bool     `json:"protected_reads_denied"`
			NetworkScope              string   `json:"network_scope"`
			AllowedHosts              []string `json:"allowed_hosts"`
		} `json:"remote_package_execution"`
	}
	testutil.FailErr(t, "decode report", json.Unmarshal(payload, &decoded))
	if decoded.Remote.Environment != confine.RemotePackageEnvironmentReduced ||
		!decoded.Remote.AmbientCredentialsRemoved || !decoded.Remote.ProtectedReadsDenied ||
		decoded.Remote.NetworkScope != confine.RemotePackageNetworkScopeRegistryOnly {
		t.Fatalf("remote package report = %+v", decoded.Remote)
	}
	if !slices.Equal(decoded.Remote.AllowedHosts, []string{"proxy.golang.org", "sum.golang.org"}) {
		t.Fatalf("allowed hosts = %v", decoded.Remote.AllowedHosts)
	}
}

func TestRemotePackageReportCarriesApprovedReadExceptions(t *testing.T) {
	paths := []string{"/fixture/cacert.pem"}
	report := confine.ReportOf(confine.Boundary{Applied: true}).WithRemotePackageExecution([]string{"pypi.org"}, paths)
	paths[0] = "/fixture/unapproved"
	if got := report.RemotePackageExecution.ApprovedReadPaths; len(got) != 1 || got[0] != "/fixture/cacert.pem" {
		t.Fatalf("reported approved reads=%v", got)
	}
	payload, err := json.Marshal(report)
	testutil.FailErr(t, "marshal read exception", err)
	var decoded confine.Report
	testutil.FailErr(t, "decode read exception", json.Unmarshal(payload, &decoded))
	if got := decoded.RemotePackageExecution.ApprovedReadPaths; len(got) != 1 || got[0] != "/fixture/cacert.pem" {
		t.Fatalf("wire approved reads=%v", got)
	}
}
