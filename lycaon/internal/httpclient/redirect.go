package httpclient

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/lycaon/lycaon/internal/egress"
)

// maxRedirects is the limit net/http applies without a CheckRedirect.
const maxRedirects = 10

// RedirectRefusedError reports a redirect that would have taken a request, with
// its credentials, somewhere other than the address it was made for.
type RedirectRefusedError struct {
	// Status is the redirect's own HTTP status.
	Status int
	// Address is the origin the redirect names, or empty when it stays within the
	// origin of the request. A path or query may repeat a credential, so neither
	// is kept.
	Address string
}

func (e *RedirectRefusedError) Error() string {
	if e.Address == "" {
		return fmt.Sprintf("refused a redirect within the same server (HTTP %d)", e.Status)
	}
	return fmt.Sprintf("refused a redirect to %s (HTTP %d)", e.Address, e.Status)
}

// AsRedirectRefused extracts a refused redirect.
func AsRedirectRefused(err error) (*RedirectRefusedError, bool) {
	var refused *RedirectRefusedError
	ok := errors.As(err, &refused)
	return refused, ok
}

// stayInOrigin refuses a redirect that would deliver the request to another
// origin or drop its method and body. net/http withholds only the headers it
// knows across hosts: a provider key in a header of its own, or a token in the
// body, would go along.
func stayInOrigin(next *http.Request, via []*http.Request) error {
	dropReferer(next)
	previous := via[len(via)-1]
	if len(via) < maxRedirects && next.Method == previous.Method &&
		(next.URL.User == nil || next.URL.User.String() == previous.URL.User.String()) &&
		egress.SameOriginOrSecured(previous.URL, next.URL) {
		return nil
	}
	refused := &RedirectRefusedError{}
	if next.Response != nil {
		refused.Status = next.Response.StatusCode
	}
	if !egress.SameOrigin(previous.URL, next.URL) {
		refused.Address = OriginAddress(next.URL)
	}
	return refused
}

// OriginAddress writes the origin of u as a person would enter it.
func OriginAddress(u *url.URL) string {
	origin := egress.HTTPOrigin(u)
	switch strings.ToLower(u.Scheme) {
	case "http":
		return strings.TrimSuffix(origin, ":80")
	case "https":
		return strings.TrimSuffix(origin, ":443")
	}
	return origin
}

// downloadHeaders are the request headers a download takes to another origin.
var downloadHeaders = []string{"Accept", "Accept-Encoding", "If-Range", "Range", "User-Agent"}

// followDownload lets a public file move to another origin and leaves every
// other header behind.
func followDownload(next *http.Request, via []*http.Request) error {
	if err := stopAtLimit(next, via); err != nil {
		return err
	}
	dropReferer(next)
	// net/http copies the first request's headers onto every hop.
	if egress.SameOrigin(via[0].URL, next.URL) {
		return nil
	}
	kept := http.Header{}
	for _, name := range downloadHeaders {
		if values := next.Header.Values(name); len(values) > 0 {
			kept[name] = values
		}
	}
	next.Header = kept // #nosec G119 -- cross-origin download redirect keeps only allowlisted downloadHeaders
	return nil
}

func stopAtLimit(_ *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	return nil
}

// dropReferer removes the previous address, which net/http repeats with its query.
func dropReferer(req *http.Request) { req.Header.Del("Referer") }

// Following returns a copy of c for reading public documents, which may move to
// another origin. The caller sends no credential with it, and its transport
// decides which addresses it reaches.
func Following(c *http.Client) *http.Client {
	out := *c
	out.CheckRedirect = stopAtLimit
	out.Transport = refererless{base: c.Transport}
	return &out
}

// refererless keeps the previous address from every host, whoever decides the
// redirects of its client.
type refererless struct{ base http.RoundTripper }

func (t refererless) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	if req.Header.Get("Referer") != "" {
		req = req.Clone(req.Context())
		dropReferer(req)
	}
	return base.RoundTrip(req)
}
