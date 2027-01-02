// Package readiness checks whether an endpoint answers, with the network access
// of the session that asks.
package readiness

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"time"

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

// Verdict is what one check established.
type Verdict int

const (
	// Unknown is a check that could not tell, as when a name does not resolve,
	// a descriptor limit is reached or time runs out.
	Unknown Verdict = iota
	// Silent is an endpoint that does not answer.
	Silent
	// Answered is an HTTP response or an accepted connection.
	Answered
	// OutOfReach is an address or a loopback port that Access does not cover.
	OutOfReach
	// HostDenied is a request that the session's network decisions refuse.
	HostDenied
)

// Result is one check's answer. Status is zero without an HTTP response.
type Result struct {
	Verdict Verdict
	Status  int
}

// Access is whose network a check uses and which loopback ports it may reach.
type Access struct {
	Command  confine.EgressCommand
	Loopback func(port uint16) bool
}

// TCP reports whether a loopback port accepts a connection.
func TCP(ctx context.Context, access Access, host string, port uint16) Result {
	if !access.Loopback(port) {
		return Result{Verdict: OutOfReach}
	}
	lookup, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	addresses, err := net.DefaultResolver.LookupNetIP(lookup, "ip", host)
	if err != nil || len(addresses) == 0 {
		return Result{Verdict: Unknown}
	}
	dialer := net.Dialer{Timeout: dialTimeout}
	dial := descriptors.Process().Dial(dialer.DialContext)
	result := Result{Verdict: Silent}
	for _, address := range addresses {
		if !address.IsLoopback() {
			return Result{Verdict: OutOfReach}
		}
		conn, err := dial(ctx, "tcp", net.JoinHostPort(address.String(), strconv.Itoa(int(port))))
		if err == nil {
			_ = conn.Close()
			return Result{Verdict: Answered}
		}
		if undecided(err) {
			result.Verdict = Unknown
		}
	}
	return result
}

// HTTP makes one request and reports its status. It follows no redirect.
func HTTP(ctx context.Context, access Access, method, address string) Result {
	target, err := url.Parse(address)
	if err != nil {
		return Result{Verdict: Unknown}
	}
	if egress.SyntacticLoopback(target.Hostname()) {
		if port, err := outboundhttp.EffectivePort(target); err != nil || !access.Loopback(port) {
			return Result{Verdict: OutOfReach}
		}
	}
	ctx = egressgate.WithAttribution(ctx, access.Command)
	response, err := outboundhttp.Do(ctx, outboundhttp.Request{
		Class: egressclass.AgentHTTPRequest, Method: method, URL: address,
		Timeout: httpTimeout, Redirects: outboundhttp.RedirectNone, DiscardBody: true,
		AllowAddress: func(address netip.Addr, port uint16) bool {
			return address.IsLoopback() && access.Loopback(port)
		},
		BeforeHop: func(ctx context.Context, hop *url.URL) error {
			if egress.SyntacticLoopback(hop.Hostname()) {
				return nil
			}
			return egressgate.AwaitHTTPRequest(ctx, hop, method)
		},
	})
	if err == nil {
		return Result{Verdict: Answered, Status: response.Status}
	}
	if _, denied := egressgate.Denied(ctx); denied {
		return Result{Verdict: HostDenied}
	}
	var blocked *egress.DestinationDeniedError
	switch {
	case errors.As(err, &blocked) && blocked.Cause == nil:
		return Result{Verdict: OutOfReach}
	case blocked != nil, undecided(err):
		return Result{Verdict: Unknown}
	default:
		return Result{Verdict: Silent}
	}
}

// undecided reports a failure of the check rather than of its endpoint.
func undecided(err error) bool {
	var network net.Error
	var name *net.DNSError
	var lookup *egress.DestinationLookupError
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.As(err, &network) && network.Timeout() || errors.As(err, &name) || errors.As(err, &lookup) ||
		errors.Is(err, descriptors.ErrCapacity) || descriptors.Classify(err) != descriptors.NoLimit
}
