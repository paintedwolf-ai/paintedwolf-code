package authzcontext

import (
	"testing"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/hostscope"
	"github.com/lycaon/lycaon/internal/testutil/hosttest"
)

// An approval decision records the host grant pattern from its arguments,
// and only network decisions about one host have one.
func TestApprovalRecordHostPatternFollowsArguments(t *testing.T) {
	transports := []egressproxy.Transport{egressproxy.TransportHTTPRequest, egressproxy.TransportHTTPConnect, egressproxy.TransportSocksTCP}
	for _, tool := range []string{"network", "shell", "write"} {
		for _, host := range []string{"", "example.com", "api.example.com", "10.0.0.1"} {
			for _, transport := range transports {
				args := map[string]any{"transport": string(transport), "port": float64(8443)}
				if host != "" {
					args["host"] = host
				}
				in := approvalRecordFromWire(authzledger.ApprovalDecisionRecord{SessionID: "s1", Tool: tool, Args: args, Outcome: authzledger.OutcomeAllowed})
				want := ""
				if tool == "network" && host != "" {
					want = hostscope.SitePattern(hosttest.Host(host))
					if transport.Opaque() {
						want = hostscope.TunnelPattern(hosttest.Host(host), 8443)
					}
				}
				if got := BuildEventDetail(in.Detail).HostPattern; got != want {
					t.Errorf("%s host %q over %s: host pattern %q, want %q", tool, host, transport, got, want)
				}
			}
		}
	}
}
