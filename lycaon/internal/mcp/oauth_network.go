package mcp

import (
	"context"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/egressclass"
	"github.com/lycaon/lycaon/internal/httpclient"
)

const (
	// oauthRequestTimeout bounds one sign-in request.
	oauthRequestTimeout = 30 * time.Second
	// maxDiscoveryRedirects bounds the redirects of one metadata request.
	maxDiscoveryRedirects = 10
)

// oauthNetwork resolves and dials the destinations of sign-in requests.
type oauthNetwork struct {
	resolve   func(ctx context.Context, host string, allow func(netip.Addr) bool) ([]netip.Addr, error)
	transport func(target *url.URL, addrs []netip.Addr) http.RoundTripper
}

func hostOAuthNetwork() oauthNetwork {
	return oauthNetwork{
		resolve: egress.ResolveIPsWithPolicy,
		transport: func(target *url.URL, addrs []netip.Addr) http.RoundTripper {
			t := egress.PinnedTransport(target, addrs, 0)
			t.DisableKeepAlives = true
			return t
		},
	}
}

// signInRoute carries one provider's sign-in requests. The person chose the
// provider's host; every other address comes from the server and may be no nearer
// to this computer than the provider itself.
type signInRoute struct {
	network oauthNetwork
	host    string
	addrs   []netip.Addr
	admits  func(netip.Addr) bool
}

func (n oauthNetwork) routeFor(ctx context.Context, providerURL string) (*signInRoute, error) {
	u, err := url.Parse(strings.TrimSpace(providerURL))
	if err != nil {
		return nil, errInvalidURL
	}
	// The addresses are kept for the whole sign-in, so a changed DNS answer
	// cannot widen what the server may name.
	addrs, err := n.resolve(ctx, u.Hostname(), func(netip.Addr) bool { return true })
	if err != nil {
		return nil, err
	}
	return &signInRoute{network: n, host: u.Hostname(), addrs: addrs, admits: noNearerThan(addrs)}, nil
}

// noNearerThan admits destinations at least as far away as the farthest of addrs.
func noNearerThan(addrs []netip.Addr) func(netip.Addr) bool {
	loopback := func(addr netip.Addr) bool { return addr.Unmap().IsLoopback() }
	switch {
	case slices.ContainsFunc(addrs, egress.IPPublic):
		return egress.IPPublic
	case slices.ContainsFunc(addrs, func(addr netip.Addr) bool { return !loopback(addr) }):
		return egress.IPDirectAllowed
	default:
		return func(addr netip.Addr) bool { return loopback(addr) || egress.IPDirectAllowed(addr) }
	}
}

// destination returns the addresses a sign-in request to target may dial. Plain
// HTTP stays on this computer.
func (r *signInRoute) destination(ctx context.Context, target *url.URL) ([]netip.Addr, error) {
	addrs := r.addrs
	if !strings.EqualFold(target.Hostname(), r.host) {
		var err error
		if addrs, err = r.network.resolve(ctx, target.Hostname(), r.admits); err != nil {
			return nil, err
		}
	}
	remote := func(addr netip.Addr) bool { return !addr.Unmap().IsLoopback() }
	switch strings.ToLower(target.Scheme) {
	case "https":
		return addrs, nil
	case "http":
		if !slices.ContainsFunc(addrs, remote) {
			return addrs, nil
		}
	}
	return nil, &egress.DestinationDeniedError{Reason: "blocked: sign-in addresses must use https"}
}

// admit checks every address a sign-in will use before any of them is used.
func (r *signInRoute) admit(ctx context.Context, rawURLs ...string) error {
	for _, raw := range rawURLs {
		target, err := url.Parse(raw)
		if err != nil {
			return errInvalidURL
		}
		if _, err := r.destination(ctx, target); err != nil {
			return err
		}
	}
	return nil
}

func (r *signInRoute) RoundTrip(req *http.Request) (*http.Response, error) {
	addrs, err := r.destination(req.Context(), req.URL)
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	return r.network.transport(req.URL, addrs).RoundTrip(req)
}

// client sends requests that stay at the origin they name.
func (r *signInRoute) client() *http.Client {
	return httpclient.WithTransport(httpclient.Bounded(egressclass.MCPRemoteHTTP, oauthRequestTimeout), r)
}

// discoveryClient reads public metadata, which carries no credential and may be
// published on another host. The route checks every redirect like any other address.
func (r *signInRoute) discoveryClient() *http.Client {
	client := r.client()
	client.CheckRedirect = func(_ *http.Request, via []*http.Request) error {
		if len(via) >= maxDiscoveryRedirects {
			return http.ErrUseLastResponse
		}
		return nil
	}
	return client
}
