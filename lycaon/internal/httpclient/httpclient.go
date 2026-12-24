// Package httpclient builds purpose-bound clients with phase-specific timeouts.
package httpclient

import (
	"github.com/lycaon/lycaon/internal/descriptors"
	"net"
	"net/http"
	"time"

	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/egressclass"
	"github.com/lycaon/lycaon/internal/hostproxy"
)

const (
	// DefaultDial bounds establishing the TCP connection.
	DefaultDial = 10 * time.Second
	// DefaultTLSHandshake bounds the TLS handshake.
	DefaultTLSHandshake = 10 * time.Second

	// DiscoveryTimeout bounds provider discovery and key validation.
	DiscoveryTimeout = 20 * time.Second
	// CatalogTimeout bounds metadata fetches.
	CatalogTimeout = 15 * time.Second
)

// DefaultResponseHeader bounds time until a streaming response begins.
var DefaultResponseHeader = 60 * time.Second

// baseTransport bounds connection setup and applies host proxy selection.
func baseTransport() *http.Transport {
	cloned := http.DefaultTransport.(*http.Transport).Clone()
	cloned.Proxy = hostproxy.ForRequest
	cloned.DialContext = descriptors.Process().Dial((&net.Dialer{
		Timeout:   DefaultDial,
		KeepAlive: 30 * time.Second,
	}).DialContext)
	cloned.TLSHandshakeTimeout = DefaultTLSHandshake
	return cloned
}

// maxOriginRedirects is the limit net/http applies without a CheckRedirect.
const maxOriginRedirects = 10

// stayInOrigin hands back a redirect that would deliver the request to another
// origin or drop its method and body. net/http withholds only the headers it
// knows across hosts: a provider key in a header of its own, or a token in the
// body, would go along.
func stayInOrigin(next *http.Request, via []*http.Request) error {
	first := via[0]
	if len(via) >= maxOriginRedirects || next.Method != first.Method || !egress.SameOrigin(first.URL, next.URL) {
		return http.ErrUseLastResponse
	}
	return nil
}

// Bounded returns a client with a total exchange timeout. Its requests stay with
// the origin they name.
func Bounded(class egressclass.ID, total time.Duration) *http.Client {
	egressclass.RequireTransport(class, egressclass.HTTPBounded)
	return &http.Client{
		Transport:     baseTransport(),
		Timeout:       total,
		CheckRedirect: stayInOrigin,
	}
}

// Streaming bounds setup and response headers without bounding the body. Its
// requests stay with the origin they name.
func Streaming(class egressclass.ID) *http.Client {
	return StreamingWithHeaderTimeout(class, DefaultResponseHeader)
}

// StreamingWithHeaderTimeout is Streaming with a caller-chosen response-header bound.
func StreamingWithHeaderTimeout(class egressclass.ID, header time.Duration) *http.Client {
	egressclass.RequireTransport(class, egressclass.HTTPStreaming)
	tr := baseTransport()
	tr.ResponseHeaderTimeout = header
	return &http.Client{Transport: tr, CheckRedirect: stayInOrigin}
}

// Download bounds connection setup and response headers, then fails a body only
// when it stalls: a transfer that keeps delivering bytes never fails because time passed.
func Download(class egressclass.ID) *http.Client {
	egressclass.RequireTransport(class, egressclass.HTTPDownload)
	return downloadClient(baseTransport(), 0)
}

func downloadClient(tr *http.Transport, _ time.Duration) *http.Client {
	tr.ResponseHeaderTimeout = 30 * time.Second
	return &http.Client{Transport: &stallTransport{base: tr, stall: DownloadStall, after: afterTimer}}
}

// WithTransport returns a copy of c using base as its transport.
func WithTransport(c *http.Client, base http.RoundTripper) *http.Client {
	if c == nil {
		return nil
	}
	out := *c
	out.Transport = base
	return &out
}
