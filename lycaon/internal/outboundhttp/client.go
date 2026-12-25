// Package outboundhttp provides the bounded first-party HTTP transport.
package outboundhttp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/egressclass"
	"github.com/lycaon/lycaon/internal/hostscope"
	"github.com/lycaon/lycaon/internal/httpclient"
	"github.com/lycaon/lycaon/internal/socketref"
)

const (
	DefaultTimeout       = 30 * time.Second
	MaxTimeout           = 5 * time.Minute
	DefaultBodyMax       = 5 << 20
	DefaultRedirectLimit = 5
	MaxRedirectLimit     = 10
)

type RedirectMode string

const (
	RedirectNone RedirectMode = "none"
	RedirectSafe RedirectMode = "safe"
)

// Header preserves caller order in receipts. net/http canonicalizes the wire.
type Header struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type HopTiming struct {
	DNS        int64 `json:"dns"`
	TCPConnect int64 `json:"tcp_connect"`
	TLS        int64 `json:"tls,omitempty"`
	TTFB       int64 `json:"ttfb"`
	Transfer   int64 `json:"transfer,omitempty"`
	Total      int64 `json:"total"`
}

type TLSInfo struct {
	Version         string               `json:"version"`
	CipherSuite     string               `json:"cipher_suite"`
	ALPN            string               `json:"alpn,omitempty"`
	PeerCertificate *PeerCertificateInfo `json:"peer_certificate,omitempty"`
}

type PeerCertificateInfo struct {
	Subject   string   `json:"subject"`
	Issuer    string   `json:"issuer"`
	ExpiresAt string   `json:"expires_at"`
	DNSNames  []string `json:"dns_names,omitempty"`
}

type Request struct {
	Class  egressclass.ID
	Method string
	URL    string
	// OriginHeaders are caller-authored and remain scoped to the declared origin.
	OriginHeaders []Header
	// HopHeaders are host-authored protocol headers sent on every approved hop.
	HopHeaders []Header
	Body       []byte
	// Timeout bounds the I/O of all hops together.
	Timeout       TimeLimit
	Redirects     RedirectMode
	RedirectLimit int
	MaxBodyBytes  int64
	// TruncateBody cuts a longer body to MaxBodyBytes instead of refusing it.
	TruncateBody bool
	DiscardBody  bool
	// StreamBody receives a size-limited reader; the receipt records its bytes and digest.
	StreamBody func(ResponseHead, io.Reader) error
	// UnixSocket names the reviewed local service in receipts.
	UnixSocket string
	// SocketBinding is its retained destination, independent of its current name.
	SocketBinding socketref.Binding
	// HostHeader overrides the Host header sent on wire.
	HostHeader string
	// Resolve maps hostnames to specific target IP and port.
	Resolve []ResolveMapping
	// Jar scopes stored cookies to each hop's URL.
	Jar http.CookieJar
	// ConnectTimeout bounds each hop's connection establishment separately
	// from Timeout; zero leaves only the exchange deadline.
	ConnectTimeout time.Duration
	// WireHeaders keeps complete response headers. Cleartext HTTP/1.x also
	// retains the received block in Response.Wire; TLS headers are normalized.
	WireHeaders bool
	// PreserveHeaderValues keeps repeated values in arrival order on the stream head.
	PreserveHeaderValues bool
	// TLS adds this request's trust and client identity to every TLS hop.
	TLS          *ClientTLS
	AllowAddress func(netip.Addr, uint16) bool
	// ReviewRedirect returns a safe location for diagnostics. A changed location refuses the hop.
	ReviewRedirect   func(string) (string, []string)
	BeforeHop        func(context.Context, *url.URL) error
	BeforeHopRequest func(context.Context, HopRequest) error
	OnFirstHopConn   func(local, remote netip.AddrPort)
	// OnFirstHopHeadersDispatched and OnFirstHopBodyDispatched fire once when
	// that part of the first hop's request leaves host custody.
	OnFirstHopHeadersDispatched func()
	OnFirstHopBodyDispatched    func()
	// clock measures the I/O time charged to Timeout; the wall clock when nil.
	clock        func() time.Time
	NewIdleTimer IdleTimerFactory
}

func (in Request) now() time.Time {
	if in.clock != nil {
		return in.clock()
	}
	return time.Now()
}

// HopRequest describes one HTTP hop presented to BeforeHopRequest before
// resolution or dialing.
type HopRequest struct {
	CarriesOriginHeaders bool
	CarriesBody          bool
	URL                  *url.URL
	Method               string
	HostHeader           string
	setCookies           func([]*http.Cookie)
}

// FreezeCookies binds the exact owned cookie snapshot authorized for this hop
// so Do transmits those exact cookies without another Jar.Cookies lookup.
func (h HopRequest) FreezeCookies(cookies []*http.Cookie) bool {
	if h.setCookies == nil {
		return false
	}
	cp := make([]*http.Cookie, 0, len(cookies))
	for _, c := range cookies {
		if c != nil {
			clone := *c
			cp = append(cp, &clone)
		}
	}
	h.setCookies(cp)
	return true
}

// Hop records a followed redirect and its destination.
type Hop struct {
	RedirectSecretReferences []string `json:"redirect_secret_references,omitempty"`
	Status                   int      `json:"status"`
	URL                      string   `json:"url"`
	Location                 string   `json:"location"`
	// Method is present only when the redirect changes it.
	Method string     `json:"method,omitempty"`
	Timing *HopTiming `json:"timing_ms,omitempty"`
	// StatusLine and Headers describe the redirect response. Credential
	// headers are withheld unless WireHeaders requests a complete command
	// response; Wire then keeps observable cleartext bytes.
	StatusLine string          `json:"-"`
	Headers    []Header        `json:"-"`
	Wire       *WireHeaders    `json:"-"`
	Observed   *HopObservation `json:"-"`
}

type Response struct {
	// BodyBytesSent counts completed writes of a request body, including redirect replays.
	BodyBytesSent int64      `json:"-"`
	Status        int        `json:"status"`
	FinalURL      string     `json:"final_url"`
	Headers       []Header   `json:"headers,omitempty"`
	Redirects     []Hop      `json:"redirects,omitempty"`
	Body          []byte     `json:"-"`
	Bytes         int64      `json:"bytes"`
	SHA256        string     `json:"sha256"`
	ContentType   string     `json:"content_type,omitempty"`
	DurationMS    int64      `json:"duration_ms"`
	Timing        *HopTiming `json:"timing_ms,omitempty"`
	TLS           *TLSInfo   `json:"tls,omitempty"`
	// BodyObserved excludes HEAD responses and discarded bodies.
	BodyComplete bool `json:"-"`
	BodyObserved bool `json:"-"`
	// Truncated reports a TruncateBody response cut at MaxBodyBytes.
	Truncated     bool           `json:"-"`
	FirstHopLocal netip.AddrPort `json:"-"`
	FirstHopPeer  netip.AddrPort `json:"-"`
	// StatusLine is the final response's protocol and status as received,
	// such as "HTTP/1.1 200 OK".
	StatusLine string `json:"-"`
	// Wire is the final response's header block as received, when requested
	// and observable.
	Wire *WireHeaders `json:"-"`
	// Observed is the final hop's request and connection; Elapsed runs from
	// the exchange start through the end of the body.
	Observed *HopObservation `json:"-"`
	Elapsed  time.Duration   `json:"-"`
}

// WireHeaders is one received header block in wire order and spelling.
type WireHeaders struct {
	Raw        string
	StatusLine string
	Headers    []Header
}

func NormalizeURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, invalidRequest("invalid url: %s", err)
	}
	if u.User != nil {
		return nil, invalidRequest("url userinfo is not allowed")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return nil, invalidRequest("url must use http or https")
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return nil, invalidRequest("url is missing a host")
	}
	if err := hostscope.RefuseNumericHost(u.Hostname()); err != nil {
		return nil, invalidRequest("%s", err)
	}
	// Fragments are client-side selectors and never cross the HTTP boundary.
	u.Fragment = ""
	u.RawFragment = ""
	return u, nil
}

func Do(ctx context.Context, in Request) (out Response, err error) {
	progress := ExchangeError{}
	var hops []Hop
	defer func() {
		out.BodyBytesSent = progress.SentBodyBytes
		if err != nil {
			progress.Redirects = slices.Clone(hops)
			progress.Err = err
			err = &progress
		}
	}()
	method := strings.ToUpper(strings.TrimSpace(in.Method))
	if method == "" {
		method = http.MethodGet
	}
	progress.Method = method
	prepared, err := prepareRequest(in, method)
	if err != nil {
		return Response{}, err
	}
	current := prepared.Target
	timeout := prepared.TimeAllowed
	body := prepared.Body
	originHeaders := prepared.OriginHeaders
	hostHeader := in.HostHeader
	clientTLS := in.TLS
	var ioElapsed time.Duration
	begun := time.Now()
	var firstHopLocal, firstHopPeer netip.AddrPort
	for hop := 0; ; hop++ {
		if in.BeforeHop != nil {
			if err := in.BeforeHop(ctx, current); err != nil {
				return Response{}, err
			}
		}
		var hopCookies []*http.Cookie
		var cookiesFrozen bool
		if in.BeforeHopRequest != nil {
			hopReq := HopRequest{
				CarriesOriginHeaders: len(originHeaders) > 0, CarriesBody: len(body) > 0,
				URL:        current,
				Method:     method,
				HostHeader: hostHeader,
				setCookies: func(c []*http.Cookie) {
					hopCookies = c
					cookiesFrozen = true
				},
			}
			if err := in.BeforeHopRequest(ctx, hopReq); err != nil {
				return Response{}, err
			}
		}
		if in.Jar != nil && !cookiesFrozen {
			return Response{}, invalidRequest("cookie jar requires BeforeHopRequest to call FreezeCookies")
		}
		remaining := timeout - ioElapsed
		if remaining <= 0 {
			return Response{}, context.DeadlineExceeded
		}
		ioStarted := in.now()
		// Approval waits use the session-stop context outside the turn deadline.
		ioCtx, ioCancel, headTimer := in.hopContext(ctx, remaining)
		transport, dnsElapsed, err := in.transportForHop(ioCtx, current)
		if err != nil {
			ioCancel()
			return Response{}, err
		}
		resolved := time.Now()
		clientTLS.apply(transport)
		boundConnect(transport, in.ConnectTimeout)
		var wire *wireCapture
		if in.WireHeaders && (current.Scheme == "http" || in.UnixSocket != "") {
			wire = captureWire(transport)
		}
		var dispatch *dispatchObserver
		var onConn func(local, remote netip.AddrPort)
		if hop == 0 {
			if in.OnFirstHopHeadersDispatched != nil || in.OnFirstHopBodyDispatched != nil {
				dispatch = observeDispatch(transport, in.OnFirstHopHeadersDispatched, in.OnFirstHopBodyDispatched)
			}
			onConn = func(local, remote netip.AddrPort) {
				firstHopLocal = local
				firstHopPeer = remote
				if in.OnFirstHopConn != nil {
					in.OnFirstHopConn(local, remote)
				}
			}
		}
		client, location := in.clientForHop(remaining, transport)
		tracer, trace := newHopTracer(onConn, dispatch.gotConn)
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ioCtx, trace), method, current.String(), bytes.NewReader(body))
		if err != nil {
			transport.CloseIdleConnections()
			ioCancel()
			return Response{}, err
		}
		if dispatch != nil && req.Body != nil && req.Body != http.NoBody {
			req.Body = &dispatchBody{ReadCloser: req.Body, obs: dispatch}
		}
		in.addHopHeaders(req, hostHeader, prepared.HopHeaders, originHeaders, hopCookies)
		progress.RequestsStarted++
		resp, err := client.Do(req)
		location.restore(resp)
		progress.SentBodyBytes += tracer.sentBodyBytes(len(body))
		if headTimer != nil {
			headTimer.Stop()
		}
		if resp != nil {
			progress.ResponsesReceived++
			progress.LastStatus = resp.StatusCode
		}
		if err != nil {
			if classified := ClassifyTLSError(err); classified != nil {
				err = classified
			}
			transport.CloseIdleConnections()
			ioCancel()
			dispatch.finish()
			return Response{}, err
		}
		if in.Jar != nil {
			if rc := resp.Cookies(); len(rc) > 0 {
				in.Jar.SetCookies(req.URL, rc)
			}
		}
		hopTiming := tracer.timing(ioStarted, dnsElapsed)
		observed := tracer.observation(begun, resolved, method, req.URL.RequestURI())
		observed.TLS = extractTLSInfo(resp.TLS)
		if !isRedirect(resp.StatusCode) || prepared.Redirects == RedirectNone {
			in.boundResponseReads(resp, timeout, ioCancel)
			res, finishErr := in.finishResponse(resp, method, current, hops, prepared.MaxBodyBytes, hopTiming, ioStarted, ioElapsed,
				transport, ioCancel, wire, observed, begun, firstHopLocal, firstHopPeer)
			dispatch.finish()
			return res, finishErr
		}
		_ = resp.Body.Close()
		ioElapsed += in.now().Sub(ioStarted)
		hopTiming.Total = in.now().Sub(ioStarted).Milliseconds()
		transport.CloseIdleConnections()
		ioCancel()
		dispatch.finish()
		adv, err := in.processRedirect(resp, current, method, body, originHeaders, hostHeader, hop, prepared.RedirectLimit, hops, hopTiming)
		if err != nil {
			return Response{}, err
		}
		adv.record.StatusLine, adv.record.Headers = statusLine(resp), responseHeaders(resp.Header, in.WireHeaders)
		adv.record.Observed = observed
		if wire != nil {
			adv.record.Wire = wire.headers(resp.StatusCode)
		}
		hops = append(hops, adv.record)
		if !sameOrigin(current, adv.next) {
			clientTLS = clientTLS.trustOnly()
		}
		method = adv.method
		current = adv.next
		body = adv.body
		originHeaders = adv.originHeaders
		hostHeader = adv.hostHeader
	}
}

// finishResponse assembles the terminal result once the hop chain ends without
// another redirect, releasing this hop's transport and timer budget.
func (in Request) finishResponse(
	resp *http.Response, method string, current *url.URL, hops []Hop, limit int64,
	hopTiming *HopTiming, ioStarted time.Time, ioElapsed time.Duration,
	transport *http.Transport, ioCancel context.CancelFunc, wire *wireCapture,
	observed *HopObservation, begun time.Time, firstHopLocal, firstHopPeer netip.AddrPort,
) (Response, error) {
	tlsInfo := observed.TLS
	result, readErr := in.readResponse(resp, method, current.String(), hops, limit, hopTiming)
	ioElapsed += in.now().Sub(ioStarted)
	hopTiming.Total = in.now().Sub(ioStarted).Milliseconds()
	transport.CloseIdleConnections()
	ioCancel()
	if in.WireHeaders {
		result.Headers = responseHeaders(resp.Header, true)
	}
	result.DurationMS = ioElapsed.Milliseconds()
	result.Timing = hopTiming
	result.TLS = tlsInfo
	result.Observed, result.Elapsed = observed, time.Since(begun)
	if wire != nil && readErr == nil {
		result.Wire = wire.headers(resp.StatusCode)
	}
	result.FirstHopLocal, result.FirstHopPeer = firstHopLocal, firstHopPeer
	return result, readErr
}

type redirectAdvance struct {
	next          *url.URL
	method        string
	body          []byte
	originHeaders []Header
	hostHeader    string
	record        Hop
}

func (in Request) processRedirect(
	resp *http.Response,
	current *url.URL,
	method string,
	body []byte,
	originHeaders []Header,
	hostHeader string,
	hop, redirectLimit int,
	hops []Hop,
	timing *HopTiming,
) (redirectAdvance, error) {
	if hop >= redirectLimit {
		return redirectAdvance{}, &RedirectError{LimitExceeded: true, Reason: "too many redirects", Hops: hops}
	}
	location := resp.Header.Get("Location")
	status := resp.StatusCode
	if location == "" {
		return redirectAdvance{}, &RedirectError{Reason: "redirect without a location header", Hops: hops}
	}
	if in.ReviewRedirect != nil {
		if safe, refs := in.ReviewRedirect(location); len(refs) > 0 {
			from, _ := in.ReviewRedirect(current.String())
			record := Hop{Status: status, URL: from, Location: safe, Timing: timing, RedirectSecretReferences: refs}
			if ref, err := parseRecordedURL(safe); err == nil {
				record.Location = current.ResolveReference(ref).String()
			}
			return redirectAdvance{}, protectedHop(hops, record)
		}
	}
	ref, err := url.Parse(location)
	if err != nil {
		return redirectAdvance{}, &RedirectError{Reason: "invalid redirect location: " + err.Error(), Hops: hops}
	}
	next, err := NormalizeURL(current.ResolveReference(ref).String())
	if err != nil {
		return redirectAdvance{}, err
	}
	nextMethod, keepBody := redirectMethod(status, method)
	record := Hop{Status: status, URL: current.String(), Location: next.String(), Timing: timing}
	if nextMethod != method {
		record.Method = nextMethod
	}
	if in.ReviewRedirect != nil {
		if safe, refs := in.ReviewRedirect(record.Location); len(refs) > 0 {
			record.RedirectSecretReferences = refs
			record.Location = safe
			record.URL, _ = in.ReviewRedirect(record.URL)
			return redirectAdvance{}, protectedHop(hops, record)
		}
	}
	newHops := append(slices.Clone(hops), record)
	if !sameOrigin(current, next) {
		// Every hop dials the same socket, so another origin would only be
		// a different name for the reviewed daemon.
		if in.UnixSocket != "" {
			return redirectAdvance{}, &RedirectError{
				Reason: fmt.Sprintf("%d redirect to %s leaves the origin served by the unix socket", status, next.Host),
				Hops:   newHops,
			}
		}
		if keepBody && len(body) > 0 {
			// The body was screened against the declared destination only.
			return redirectAdvance{}, &RedirectError{
				Reason: fmt.Sprintf("%d redirect to %s would re-send the request body to another origin", status, next.Host),
				Hops:   newHops,
			}
		}
		// Cross-origin redirects drop caller headers and any origin Host override.
		originHeaders = nil
		hostHeader = ""
	}
	if !keepBody {
		body = nil
		originHeaders = withoutBodyHeaders(originHeaders)
	}
	return redirectAdvance{
		next:          next,
		method:        nextMethod,
		body:          body,
		originHeaders: originHeaders,
		hostHeader:    hostHeader,
		record:        record,
	}, nil
}

func (in Request) transportForHop(ctx context.Context, target *url.URL) (*http.Transport, int64, error) {
	if in.UnixSocket != "" {
		return egress.UnixSocketTransport(in.SocketBinding), 0, nil
	}
	port, err := EffectivePort(target)
	if err != nil {
		return nil, 0, err
	}
	dialHost, dialPort := target.Hostname(), port
	if dial, mapped := MappedDial(in.Resolve, target.Hostname(), port); mapped {
		if dial.Address.IsValid() {
			if !in.addressAllowed(dial.Address, dial.Port) {
				return nil, 0, &egress.DestinationDeniedError{
					Reason: fmt.Sprintf("blocked: %s:%d is not an allowed address", dial.Address, dial.Port),
				}
			}
			return egress.PinnedTransport(target, []netip.Addr{dial.Address}, dial.Port), 0, nil
		}
		dialHost, dialPort = dial.Host, dial.Port
	}
	dnsStart := time.Now()
	ips, err := egress.ResolveIPsWithPolicy(ctx, dialHost, func(ip netip.Addr) bool { return in.addressAllowed(ip, dialPort) })
	dnsElapsed := time.Since(dnsStart).Milliseconds()
	if err != nil {
		return nil, dnsElapsed, err
	}
	return egress.PinnedTransport(target, ips, dialPort), dnsElapsed, nil
}

// addressAllowed applies the destination policy to an address a hop dials:
// public addresses pass; anything else needs the caller's local authority.
func (in Request) addressAllowed(addr netip.Addr, port uint16) bool {
	return egress.IPPublic(addr) || in.AllowAddress != nil && in.AllowAddress(addr, port)
}

func (in Request) clientForHop(remaining time.Duration, transport *http.Transport) (*http.Client, *protectedLocationTransport) {
	class := in.Class
	if class == "" {
		class = egressclass.WebResearchRequest
	}
	var client *http.Client
	if class == egressclass.AgentHTTPRequest {
		// Each hop uses the exchange's remaining time.
		if in.StreamBody != nil {
			remaining = 0 // The hop context bounds setup and body reads have an idle timeout.
		}
		client = httpclient.WithTransport(httpclient.Bounded(class, remaining), transport)
	} else {
		client = httpclient.WithTransport(httpclient.Streaming(class), transport)
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if in.ReviewRedirect == nil {
		return client, nil
	}
	guard := &protectedLocationTransport{base: client.Transport, review: in.ReviewRedirect}
	client.Transport = guard
	return client, guard
}

// withoutBodyHeaders drops the fields that describe a body a hop does not send.
func withoutBodyHeaders(headers []Header) []Header {
	out := headers[:0]
	for _, header := range headers {
		switch strings.ToLower(strings.TrimSpace(header.Name)) {
		case "content-type", "content-encoding", "content-language", "content-location":
			continue
		}
		out = append(out, header)
	}
	return out
}

func (in Request) readResponse(resp *http.Response, method, finalURL string, hops []Hop, limit int64, timing *HopTiming) (Response, error) {
	defer func() { _ = resp.Body.Close() }()
	readStart := time.Now()
	// A HEAD response carries no body, so there is nothing to size or digest.
	if in.StreamBody != nil {
		defer func() { timing.Transfer = time.Since(readStart).Milliseconds() }()
		return in.streamResponse(resp, method, finalURL, hops, limit)
	}
	if in.DiscardBody || method == http.MethodHead {
		if timing != nil {
			timing.Transfer = time.Since(readStart).Milliseconds()
		}
		return Response{
			Status: resp.StatusCode, FinalURL: finalURL, Headers: responseHeaders(resp.Header, false),
			Redirects: hops, ContentType: resp.Header.Get("Content-Type"), StatusLine: statusLine(resp),
		}, nil
	}
	if resp.ContentLength > limit && !in.TruncateBody {
		return Response{}, &BodyTooLargeError{Limit: limit}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if timing != nil {
		timing.Transfer = time.Since(readStart).Milliseconds()
	}
	if err != nil {
		return Response{}, &TransferError{Err: err}
	}
	truncated := int64(len(body)) > limit
	if truncated && !in.TruncateBody {
		return Response{}, &BodyTooLargeError{Limit: limit}
	}
	if truncated {
		body = body[:limit]
	}
	sum := sha256.Sum256(body)
	return Response{
		Status: resp.StatusCode, FinalURL: finalURL, Headers: responseHeaders(resp.Header, false),
		Redirects: hops, Body: body, Bytes: int64(len(body)), SHA256: hex.EncodeToString(sum[:]),
		ContentType: resp.Header.Get("Content-Type"), BodyComplete: !truncated, BodyObserved: true, StatusLine: statusLine(resp), Truncated: truncated,
	}, nil
}

func tlsVersionName(version uint16) string {
	switch version {
	case tls.VersionTLS10:
		return "TLS 1.0"
	case tls.VersionTLS11:
		return "TLS 1.1"
	case tls.VersionTLS12:
		return "TLS 1.2"
	case tls.VersionTLS13:
		return "TLS 1.3"
	default:
		return fmt.Sprintf("0x%04x", version)
	}
}

func extractTLSInfo(state *tls.ConnectionState) *TLSInfo {
	if state == nil {
		return nil
	}
	info := &TLSInfo{
		Version:     tlsVersionName(state.Version),
		CipherSuite: tls.CipherSuiteName(state.CipherSuite),
		ALPN:        state.NegotiatedProtocol,
	}
	if len(state.PeerCertificates) > 0 {
		cert := state.PeerCertificates[0]
		info.PeerCertificate = &PeerCertificateInfo{
			Subject:   cert.Subject.String(),
			Issuer:    cert.Issuer.String(),
			ExpiresAt: cert.NotAfter.Format(time.RFC3339),
			DNSNames:  cert.DNSNames,
		}
	}
	return info
}

// EffectivePort is the port a URL dials: its explicit port or its scheme default.
func EffectivePort(u *url.URL) (uint16, error) {
	if raw := u.Port(); raw != "" {
		n, err := strconv.ParseUint(raw, 10, 16)
		if err != nil || n == 0 {
			return 0, invalidRequest("invalid url port")
		}
		return uint16(n), nil
	}
	return DefaultPort(u.Scheme), nil
}

// DialTarget is where a mapped hop connects: a fixed address, or a host name
// resolved under the same destination policy as the URL's own host.
type DialTarget struct {
	Address netip.Addr
	Host    string
	Port    uint16
}

// MappedDial returns where a hop to host:port connects when a resolve or
// connect-to mapping applies; the first matching mapping wins. An empty
// mapping host or zero port matches any.
func MappedDial(mappings []ResolveMapping, host string, port uint16) (DialTarget, bool) {
	for _, m := range mappings {
		if (m.Host == "" || strings.EqualFold(m.Host, host)) && (m.Port == 0 || m.Port == port) {
			dial := DialTarget{Address: m.Address, Host: m.TargetHost, Port: m.TargetPort}
			if dial.Host == "" {
				dial.Host = host
			}
			if dial.Port == 0 {
				dial.Port = port
			}
			return dial, true
		}
	}
	return DialTarget{}, false
}

// DefaultPort is the port an http or https URL without one dials.
func DefaultPort(scheme string) uint16 {
	if strings.EqualFold(scheme, "https") {
		return 443
	}
	return 80
}

func methodAllowed(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
		http.MethodPatch, http.MethodDelete, http.MethodOptions:
		return true
	default:
		return false
	}
}

func validateHeader(h Header) error {
	name := h.Name
	if name != strings.TrimSpace(name) || !validHeaderName(name) || !validHeaderValue(h.Value) {
		return invalidRequest("invalid request header")
	}
	switch strings.ToLower(name) {
	case "host", "connection", "proxy-authorization", "proxy-connection", "keep-alive", "transfer-encoding", "te", "trailer", "upgrade", "content-length":
		return &RequestInvalidError{Reason: fmt.Sprintf("request header %q is controlled by the host", name), ControlledHeader: name}
	}
	return nil
}

// ValidateHeaders rejects malformed and host-controlled fields.
func ValidateHeaders(headers []Header) error {
	for _, header := range headers {
		if err := validateHeader(header); err != nil {
			return err
		}
	}
	return nil
}

func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			strings.ContainsRune("!#$%&'*+-.^_`|~", rune(c)) {
			continue
		}
		return false
	}
	return true
}

func validHeaderValue(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] == '\t' || value[i] >= 0x20 && value[i] != 0x7f {
			continue
		}
		return false
	}
	return true
}

func responseHeaders(in http.Header, complete bool) []Header {
	return collectResponseHeaders(in, complete, false)
}

func collectResponseHeaders(in http.Header, complete, preserveValues bool) []Header {
	out := make([]Header, 0, len(in))
	for name, values := range in {
		switch strings.ToLower(name) {
		case "set-cookie", "proxy-authenticate":
			if !complete {
				continue
			}
		}
		for _, value := range values {
			out = append(out, Header{Name: name, Value: value})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Name == out[j].Name {
			if preserveValues || strings.EqualFold(out[i].Name, "Content-Encoding") {
				return false
			}
			return out[i].Value < out[j].Value
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func isRedirect(code int) bool {
	switch code {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

func statusLine(resp *http.Response) string {
	return resp.Proto + " " + resp.Status
}

// boundConnect limits each dial on transport to timeout.
func boundConnect(transport *http.Transport, timeout time.Duration) {
	if timeout <= 0 || transport.DialContext == nil {
		return
	}
	dial := transport.DialContext
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		dialCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return dial(dialCtx, network, address)
	}
}

// addHopHeaders sets one hop's Host override, headers and frozen cookies.
func (in Request) addHopHeaders(req *http.Request, hostHeader string, hopHeaders, originHeaders []Header, cookies []*http.Cookie) {
	if hostHeader != "" {
		req.Host = hostHeader
	}
	for _, h := range hopHeaders {
		req.Header.Add(h.Name, h.Value)
	}
	for _, h := range originHeaders {
		req.Header.Add(h.Name, h.Value)
	}
	for _, c := range cookies {
		if c != nil {
			req.AddCookie(c)
		}
	}
	if in.StreamBody != nil {
		req.Header.Set("Accept-Encoding", "gzip, deflate")
	}
}
