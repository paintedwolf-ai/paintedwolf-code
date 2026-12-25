// Package egressgate gates attributed outbound hosts before dialing.
package egressgate

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostscope"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

type contextKey struct{}

type State struct {
	Command confine.EgressCommand
	denied  atomic.Value
}

func WithAttribution(ctx context.Context, cmd confine.EgressCommand) context.Context {
	if strings.TrimSpace(cmd.SessionID) == "" {
		return ctx
	}
	return context.WithValue(ctx, contextKey{}, &State{Command: cmd})
}

func From(ctx context.Context) *State {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(contextKey{}).(*State)
	return state
}

type HostDeniedError struct{ Host string }

func (e *HostDeniedError) Error() string {
	if e == nil {
		return "host denied"
	}
	return fmt.Sprintf("host denied: %s", e.Host)
}

func AwaitHost(ctx context.Context, host string) error {
	return awaitRequest(ctx, host, "", "")
}

// AwaitHTTPRequest attributes one normalized HTTP hop, excluding its query.
func AwaitHTTPRequest(ctx context.Context, target *url.URL, method string) error {
	return AwaitHTTPHop(ctx, target, method, "")
}

// AwaitHTTPHop gates one hop whose payload the screens reviewed for
// recipientID; empty names the hop's own origin. A hop to a recipient the
// person already approved needs no separate connection card.
func AwaitHTTPHop(ctx context.Context, target *url.URL, method, recipientID string) error {
	if target == nil {
		return nil
	}
	path := target.EscapedPath()
	if path == "" {
		path = "/"
	}
	recipient := secretmatch.Recipient{Surface: secretmatch.SurfaceHTTPRequest, Kind: secretmatch.DestinationService}
	recipient.ID, recipient.Label = secretmatch.HTTPDestination(target)
	if recipientID != "" {
		recipient.ID = recipientID
	}
	if recipientReviewed(ctx, recipient.ID) || secretcap.ResolutionFrom(ctx).RecipientApproved(recipient) {
		if ep, err := egressproxy.ParseHTTPEndpoint(hopEndpoint(target), egressproxy.TransportHTTPRequest); err == nil {
			ctx = context.WithValue(ctx, consentContextKey{}, consentedEndpoint{host: ep.Host, port: ep.Port})
		}
	}
	return awaitRequest(ctx, hopEndpoint(target), method, path)
}

// hopEndpoint keeps services on different ports distinct.
func hopEndpoint(target *url.URL) string {
	host := strings.TrimSpace(target.Hostname())
	if host == "" {
		return ""
	}
	port := target.Port()
	if port == "" {
		port = strconv.Itoa(int(outboundhttp.DefaultPort(target.Scheme)))
	}
	return net.JoinHostPort(host, port)
}

// awaitRequest gates one HTTP request to endpoint, a host with an optional port.
func awaitRequest(ctx context.Context, endpoint, method, path string) error {
	endpoint = strings.TrimSpace(endpoint)
	if From(ctx) == nil || endpoint == "" {
		return nil
	}
	ep, err := egressproxy.ParseHTTPEndpoint(endpoint, egressproxy.TransportHTTPRequest)
	if err != nil {
		return &egress.DestinationDeniedError{Reason: "blocked: " + err.Error(), Cause: err}
	}
	ep.RequestMethod = strings.ToUpper(strings.TrimSpace(method))
	ep.RequestPath = strings.TrimSpace(path)
	return await(ctx, ep, endpoint)
}

// AwaitTransport gates the connection a confined launch of this action will
// open, so the launch's own dial finds the decision already taken.
func AwaitTransport(ctx context.Context, ep egressproxy.Endpoint) error {
	return await(ctx, ep, ep.Host.String())
}

func await(ctx context.Context, ep egressproxy.Endpoint, observed string) error {
	state := From(ctx)
	if state == nil || ep.Host.IsZero() {
		return nil
	}
	reviewCtx := hitl.WaitContext(ctx)
	if consent, ok := ctx.Value(consentContextKey{}).(consentedEndpoint); ok {
		// The stop context drops invocation values; retain this hop's reviewed consent.
		reviewCtx = context.WithValue(reviewCtx, consentContextKey{}, consent)
	}
	if confine.DecideAttributedEndpoint(reviewCtx, state.Command, ep) {
		observeEgressDecisionWEA(state.Command, observed, true)
		return nil
	}
	observeEgressDecisionWEA(state.Command, observed, false)
	return refused(ctx, reviewCtx, state, ep.Host.String())
}

func refused(ctx, reviewCtx context.Context, state *State, host string) error {
	if err := reviewCtx.Err(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	state.denied.Store(host)
	return &HostDeniedError{Host: host}
}

func Denied(ctx context.Context) (string, bool) {
	state := From(ctx)
	if state == nil {
		return "", false
	}
	host, _ := state.denied.Load().(string)
	host = strings.TrimSpace(host)
	return host, host != ""
}

type consentContextKey struct{}

type consentedEndpoint struct {
	host hostscope.Host
	port uint16
}

// RequestConsented binds a payload-screen approval to this HTTP hop's endpoint.
// Redirects acquire their own context and cannot inherit a different origin.
func RequestConsented(ctx context.Context, host hostscope.Host, port uint16) bool {
	consent, ok := ctx.Value(consentContextKey{}).(consentedEndpoint)
	return ok && consent == consentedEndpoint{host: host, port: port}
}
