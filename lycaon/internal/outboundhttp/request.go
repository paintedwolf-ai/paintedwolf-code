package outboundhttp

import (
	"net/http"
	"net/netip"
	"net/url"
	"time"
)

// ResolveMapping sends hops for Host:Port to another destination while the
// URL keeps its host for SNI, Host, cookies and secret-sink origin. Address
// pins an IP; otherwise TargetHost (default: the URL host) is resolved under
// the same policy as the URL host. TargetPort zero keeps the URL port.
type ResolveMapping struct {
	Host       string
	Port       uint16
	Address    netip.Addr
	TargetHost string
	TargetPort uint16
}

type preparedRequest struct {
	Request
	Target *url.URL
	// TimeAllowed is what Request.Timeout grants to all hops together.
	TimeAllowed time.Duration
}

func prepareRequest(in Request, method string) (preparedRequest, error) {
	if !methodAllowed(method) {
		return preparedRequest{}, invalidRequest("unsupported http method %q", method)
	}
	if (method == http.MethodGet || method == http.MethodHead) && len(in.Body) > 0 {
		return preparedRequest{}, invalidRequest("%s requests cannot carry a body", method)
	}
	if err := ValidateHeaders(in.OriginHeaders); err != nil {
		return preparedRequest{}, err
	}
	if err := ValidateHeaders(in.HopHeaders); err != nil {
		return preparedRequest{}, err
	}
	current, err := NormalizeURL(in.URL)
	if err != nil {
		return preparedRequest{}, err
	}
	allowed, err := in.Timeout.Duration()
	if err != nil {
		return preparedRequest{}, err
	}
	limit := in.MaxBodyBytes
	if limit <= 0 {
		limit = DefaultBodyMax
	}
	if in.TruncateBody && (in.StreamBody != nil || in.DiscardBody) {
		return preparedRequest{}, invalidRequest("truncate_body applies only to a buffered body")
	}
	redirectMode := in.Redirects
	if redirectMode == "" {
		redirectMode = RedirectNone
	}
	if redirectMode != RedirectNone && redirectMode != RedirectSafe {
		return preparedRequest{}, invalidRequest("redirects must be none or safe")
	}
	redirectLimit := in.RedirectLimit
	if redirectLimit <= 0 {
		redirectLimit = DefaultRedirectLimit
	}
	if redirectLimit > MaxRedirectLimit {
		redirectLimit = MaxRedirectLimit
	}
	in.Method = method
	in.MaxBodyBytes = limit
	in.Redirects = redirectMode
	in.RedirectLimit = redirectLimit
	in.Body = append([]byte(nil), in.Body...)
	in.OriginHeaders = append([]Header(nil), in.OriginHeaders...)
	in.HopHeaders = append([]Header(nil), in.HopHeaders...)
	in.Resolve = append([]ResolveMapping(nil), in.Resolve...)
	return preparedRequest{Request: in, Target: current, TimeAllowed: allowed}, nil
}
