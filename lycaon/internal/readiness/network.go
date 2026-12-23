package readiness

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/egressclass"
	"github.com/lycaon/lycaon/internal/egressgate"
	"github.com/lycaon/lycaon/internal/outboundhttp"
)

const (
	httpTimeout    = 2 * time.Second
	resolveTimeout = time.Second
	dialTimeout    = 500 * time.Millisecond
)

// OpenNetwork probes a target over the network with the subscription's access.
func OpenNetwork(subscription Subscription) Probe {
	if subscription.Target.protocol == ProtocolTCP {
		return tcpProbe{target: subscription.Target, grant: subscription.Authority.Loopback}
	}
	authority := subscription.Authority
	root := authority.RootSessionID
	if root == "" {
		root = authority.SessionID
	}
	return &httpProbe{target: subscription.Target, grant: authority.Loopback, command: confine.EgressCommand{
		SessionID: authority.SessionID, RootSessionID: root, ProjectID: authority.ProjectID, ProjectDir: authority.ProjectDir,
		ToolCallID: "readiness:" + uuid.NewString(), Image: "watch",
	}}
}

type tcpProbe struct {
	target Target
	grant  Grant
}

func (tcpProbe) Admit(context.Context) bool { return true }
func (tcpProbe) Close()                     {}

func (p tcpProbe) Check(ctx context.Context) Result {
	lookup, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	addresses, err := net.DefaultResolver.LookupNetIP(lookup, "ip", p.target.host)
	if err != nil {
		return Result{Verdict: Unknown}
	}
	for _, address := range addresses {
		if !address.Unmap().IsLoopback() || !p.grant.Covers(p.target.port) {
			return Result{Verdict: Denied}
		}
	}
	dialer := net.Dialer{Timeout: dialTimeout}
	dial := descriptors.Process().Dial(dialer.DialContext)
	result := Result{Verdict: Observed}
	for _, address := range addresses {
		conn, err := dial(ctx, "tcp", net.JoinHostPort(address.String(), strconv.Itoa(int(p.target.port))))
		if err == nil {
			_ = conn.Close()
			return Result{Verdict: Observed, Ready: true}
		}
		if undecided(err) {
			result.Verdict = Unknown
		}
	}
	return result
}

type httpProbe struct {
	target  Target
	grant   Grant
	command confine.EgressCommand
}

func (p *httpProbe) Close() {
	confine.ForgetEgressAction(p.command.SessionID, p.command.ToolCallID)
}

func (p *httpProbe) Admit(ctx context.Context) bool {
	target, err := url.Parse(p.target.address)
	if err != nil {
		return false
	}
	ctx = egressgate.WithAttribution(ctx, p.command)
	if err := egressgate.AwaitHTTPRequest(ctx, target, p.target.method); err != nil {
		_, denied := egressgate.Denied(ctx)
		// An interrupted decision is not a denial; the check asks again.
		return !denied
	}
	return true
}

func (p *httpProbe) Check(ctx context.Context) Result {
	ctx = egressgate.WithAttribution(ctx, p.command)
	response, err := outboundhttp.Do(ctx, outboundhttp.Request{
		Class: egressclass.AgentHTTPRequest, Method: p.target.method, URL: p.target.address,
		Timeout: httpTimeout, Redirects: outboundhttp.RedirectNone, DiscardBody: true,
		AllowAddress: func(address netip.Addr, port uint16) bool {
			return address.Unmap().IsLoopback() && p.grant.Covers(port)
		},
		BeforeHop: func(ctx context.Context, hop *url.URL) error {
			return egressgate.AwaitHTTPRequest(ctx, hop, p.target.method)
		},
	})
	if _, denied := egressgate.Denied(ctx); denied {
		return Result{Verdict: Denied}
	}
	var blocked *egress.DestinationDeniedError
	switch {
	case err == nil:
		return Result{Verdict: Observed, Ready: response.Status >= 200 && response.Status <= 399, Status: response.Status}
	case errors.As(err, &blocked) && blocked.Cause == nil:
		return Result{Verdict: Denied}
	case blocked != nil, undecided(err):
		return Result{Verdict: Unknown}
	default:
		return Result{Verdict: Observed}
	}
}

// undecided reports a failure of the probe rather than of its target.
func undecided(err error) bool {
	var network net.Error
	var name *net.DNSError
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.As(err, &network) && network.Timeout() || errors.As(err, &name) ||
		errors.Is(err, descriptors.ErrCapacity) || descriptors.Classify(err) != descriptors.NoLimit
}
