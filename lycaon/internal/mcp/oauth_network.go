package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/egressclass"
	"github.com/lycaon/lycaon/internal/hostproxy"
	"github.com/lycaon/lycaon/internal/httpclient"
)

// oauthRequestTimeout bounds one sign-in request.
const oauthRequestTimeout = 30 * time.Second

// oauthNetwork resolves and dials the destinations of sign-in requests.
type oauthNetwork struct {
	resolve func(ctx context.Context, host string, allow func(netip.Addr) bool) ([]netip.Addr, error)
	// proxy names the proxy a request goes through, or nil.
	proxy func(*http.Request) (*url.URL, error)
	// connection carries a request the way the MCP connection itself goes.
	connection http.RoundTripper
	// pinned dials only the given addresses.
	pinned func(target *url.URL, addrs []netip.Addr) http.RoundTripper
}

func hostOAuthNetwork() oauthNetwork {
	return oauthNetwork{
		resolve:    egress.ResolveIPsWithPolicy,
		proxy:      hostproxy.ForRequest,
		connection: httpclient.Bounded(egressclass.MCPRemoteHTTP, oauthRequestTimeout).Transport,
		pinned: func(target *url.URL, addrs []netip.Addr) http.RoundTripper {
			t := egress.PinnedTransport(target, addrs, 0)
			t.DisableKeepAlives = true
			return t
		},
	}
}

// SignInAddressError reports an address a server named for sign-in that no
// request was sent to.
type SignInAddressError struct {
	// Code is the notice that says why.
	Code string
	// Address is the refused origin.
	Address string
	cause   error
}

func (e *SignInAddressError) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Address)
}

func (e *SignInAddressError) Unwrap() error { return e.cause }

// signInRoute carries one provider's sign-in requests. The person chose the
// provider's host and the addresses they allowed for it; every other address
// comes from the server and may be no nearer to this computer than the provider.
type signInRoute struct {
	network oauthNetwork
	host    string
	// addrs are the provider's addresses, or nil when a proxy looks them up.
	addrs   []netip.Addr
	admits  func(netip.Addr) bool
	allowed []string
	// refused is the last refusal. The MCP library drops the types of the errors
	// its requests end with.
	refused atomic.Pointer[SignInAddressError]
}

func (n oauthNetwork) routeFor(ctx context.Context, entry MCPProviderEntry) (*signInRoute, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSpace(entry.URL), nil)
	if err != nil {
		return nil, errInvalidURL
	}
	route := &signInRoute{network: n, host: req.URL.Hostname(), admits: egress.IPPublic, allowed: entry.SignInAddresses}
	proxy, err := n.proxy(req)
	if err != nil {
		return nil, err
	}
	// Behind a proxy a local lookup need not name the host the proxy reaches, so
	// the provider counts as public.
	if proxy != nil {
		return route, nil
	}
	// The addresses are kept for the whole sign-in, so a changed DNS answer
	// cannot widen what the server may name.
	route.addrs, err = n.resolve(ctx, route.host, func(netip.Addr) bool { return true })
	if err != nil {
		return nil, err
	}
	route.admits = noNearerThan(route.addrs)
	return route, nil
}

// noNearerThan admits destinations at least as far away as the farthest of addrs.
func noNearerThan(addrs []netip.Addr) func(netip.Addr) bool {
	switch {
	case slices.ContainsFunc(addrs, egress.IPPublic):
		return egress.IPPublic
	case slices.ContainsFunc(addrs, func(addr netip.Addr) bool { return !isLoopback(addr) }):
		return egress.IPDirectAllowed
	default:
		return func(addr netip.Addr) bool { return isLoopback(addr) || egress.IPDirectAllowed(addr) }
	}
}

func isLoopback(addr netip.Addr) bool { return addr.Unmap().IsLoopback() }

// transportTo returns what carries a sign-in request to target. Plain HTTP stays
// on this computer.
func (r *signInRoute) transportTo(ctx context.Context, target *url.URL) (http.RoundTripper, error) {
	provider := strings.EqualFold(target.Hostname(), r.host)
	if slices.Contains(r.allowed, httpclient.OriginAddress(target)) ||
		provider && r.addrs == nil && strings.EqualFold(target.Scheme, "https") {
		return r.network.connection, nil
	}
	addrs := r.addrs
	if !provider {
		var err error
		if addrs, err = r.network.resolve(ctx, target.Hostname(), r.admits); err != nil {
			return nil, r.refuse(ctx, target, err)
		}
	}
	remote := func(addr netip.Addr) bool { return !isLoopback(addr) }
	switch strings.ToLower(target.Scheme) {
	case "https":
		return r.network.pinned(target, addrs), nil
	case "http":
		if len(addrs) > 0 && !slices.ContainsFunc(addrs, remote) {
			return r.network.pinned(target, addrs), nil
		}
	}
	return nil, r.record(&SignInAddressError{Code: RejectRemoteRequiresHTTPS, Address: httpclient.OriginAddress(target)})
}

func (r *signInRoute) refuse(ctx context.Context, target *url.URL, err error) error {
	if ctx.Err() != nil {
		return err
	}
	refused := &SignInAddressError{Code: CodeSignInAddressRefused, Address: httpclient.OriginAddress(target), cause: err}
	denied, ok := errors.AsType[*egress.DestinationDeniedError](err)
	switch {
	case !strings.EqualFold(target.Scheme, "https") && !egress.SyntacticLoopback(target.Hostname()):
		// Allowing the address would not help.
		refused.Code = RejectRemoteRequiresHTTPS
	case !ok || denied.Cause != nil:
		refused.Code = CodeSignInAddressUnknown
	}
	return r.record(refused)
}

func (r *signInRoute) record(refused *SignInAddressError) error {
	r.refused.Store(refused)
	return refused
}

// admit checks every address a sign-in will use before any of them is used.
func (r *signInRoute) admit(ctx context.Context, rawURLs ...string) error {
	for _, raw := range rawURLs {
		target, err := url.Parse(raw)
		if err != nil {
			return errInvalidURL
		}
		if _, err := r.transportTo(ctx, target); err != nil {
			return err
		}
	}
	return nil
}

func (r *signInRoute) RoundTrip(req *http.Request) (*http.Response, error) {
	transport, err := r.transportTo(req.Context(), req.URL)
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	return transport.RoundTrip(req)
}

// client sends requests that stay at the origin they name.
func (r *signInRoute) client() *http.Client {
	return httpclient.WithTransport(httpclient.Bounded(egressclass.MCPRemoteHTTP, oauthRequestTimeout), r)
}

// discoveryClient reads public metadata, which may be published on another host.
// The route checks every redirect like any other address.
func (r *signInRoute) discoveryClient() *http.Client {
	return httpclient.Following(r.client())
}
