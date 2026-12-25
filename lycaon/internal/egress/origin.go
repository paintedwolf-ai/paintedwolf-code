package egress

import (
	"net"
	"net/url"
	"strings"

	"github.com/lycaon/lycaon/internal/hostscope"
)

// HTTPHost returns the normalized host of u for HTTP destination identity.
func HTTPHost(u *url.URL) string {
	raw := strings.TrimSpace(u.Hostname())
	if host, err := hostscope.ParseHost(raw); err == nil {
		return host.String()
	}
	return strings.ToLower(raw)
}

// HTTPOrigin is the scheme, host and effective port that identify an HTTP destination.
func HTTPOrigin(u *url.URL) string {
	if u == nil {
		return ""
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	host := HTTPHost(u)
	port := strings.TrimSpace(u.Port())
	if port == "" {
		switch scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}
	if port == "" {
		return scheme + "://" + host
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

// SameOrigin reports whether two URLs name the same HTTP destination.
func SameOrigin(a, b *url.URL) bool {
	return a != nil && b != nil && HTTPOrigin(a) == HTTPOrigin(b)
}

// SameOriginOrSecured reports whether to is the same HTTP destination as from,
// or the same host moved from http to https on the default ports.
func SameOriginOrSecured(from, to *url.URL) bool {
	if SameOrigin(from, to) {
		return true
	}
	if from == nil || to == nil {
		return false
	}
	secured := url.URL{Scheme: "https", Host: from.Hostname()}
	if strings.Contains(secured.Host, ":") {
		secured.Host = "[" + secured.Host + "]"
	}
	plain := url.URL{Scheme: "http", Host: secured.Host}
	return SameOrigin(from, &plain) && SameOrigin(to, &secured)
}
