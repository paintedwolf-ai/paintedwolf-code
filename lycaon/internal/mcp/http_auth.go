package mcp

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/egressclass"
	"github.com/lycaon/lycaon/internal/httpclient"
)

// HTTPAuthHeaders builds static headers for an HTTP MCP provider.
// OAuth access tokens are applied separately when Authorization is unset.
func HTTPAuthHeaders(entry MCPProviderEntry) http.Header {
	h := make(http.Header)
	for k, v := range entry.Headers {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		h.Set(k, v)
	}
	name, value := formatStaticCredential(entry.CredentialWire, entry.CredentialHeader, entry.Token)
	if name != "" && h.Get(name) == "" {
		h.Set(name, value)
	}
	return h
}

// headerRoundTripper adds a provider's credentials to requests for the origin of
// its configured endpoint, or to that host once it answers over https.
type headerRoundTripper struct {
	base     http.RoundTripper
	headers  http.Header
	bearer   string // OAuth access token when Authorization is unset
	endpoint *url.URL
	onStatus func(code int)
}

func (t *headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	clone := req.Clone(req.Context())
	if egress.SameOriginOrSecured(t.endpoint, req.URL) {
		for k, vals := range t.headers {
			for _, v := range vals {
				clone.Header.Set(k, v)
			}
		}
		if t.bearer != "" && clone.Header.Get("Authorization") == "" {
			clone.Header.Set("Authorization", "Bearer "+t.bearer)
		}
	}
	resp, err := base.RoundTrip(clone)
	if resp != nil && t.onStatus != nil {
		t.onStatus(resp.StatusCode)
	}
	return resp, err
}

func httpClientWithAuth(base *http.Client, headers http.Header, oauthBearer string, endpoint *url.URL, onStatus func(int)) *http.Client {
	if base == nil {
		base = httpclient.Bounded(egressclass.MCPRemoteHTTP, defaultHTTPClientTimeout)
	}
	if len(headers) == 0 && oauthBearer == "" && onStatus == nil {
		return base
	}
	transport := base.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	out := *base
	out.Transport = &headerRoundTripper{
		base:     transport,
		headers:  headers.Clone(),
		bearer:   oauthBearer,
		endpoint: endpoint,
		onStatus: onStatus,
	}
	return &out
}
