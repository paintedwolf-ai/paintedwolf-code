package egressgate

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

// reviewedRecipients are the recipients the person approved this invocation's
// payload for. A hop to one of them carries that consent to its connection.
type reviewedRecipients struct {
	mu  sync.Mutex
	ids map[string]bool
}

type reviewedContextKey struct{}

// WithReviewedRecipients starts the invocation's record of approved recipients,
// preserving any record already attached to ctx.
func WithReviewedRecipients(ctx context.Context) context.Context {
	if existing, _ := ctx.Value(reviewedContextKey{}).(*reviewedRecipients); existing != nil {
		return ctx
	}
	return context.WithValue(ctx, reviewedContextKey{}, &reviewedRecipients{ids: map[string]bool{}})
}

// ApproveRecipient records that the person approved sending this
// invocation's payload to the recipient.
func ApproveRecipient(ctx context.Context, recipientID string) {
	reviewed, _ := ctx.Value(reviewedContextKey{}).(*reviewedRecipients)
	recipientID = strings.TrimSpace(recipientID)
	if reviewed == nil || recipientID == "" {
		return
	}
	reviewed.mu.Lock()
	reviewed.ids[recipientID] = true
	reviewed.mu.Unlock()
}

// RecipientReviewed reports whether recipientID was already approved in this invocation.
func RecipientReviewed(ctx context.Context, recipientID string) bool {
	return recipientReviewed(ctx, recipientID)
}

func recipientReviewed(ctx context.Context, recipientID string) bool {
	reviewed, _ := ctx.Value(reviewedContextKey{}).(*reviewedRecipients)
	if reviewed == nil || recipientID == "" {
		return false
	}
	reviewed.mu.Lock()
	defer reviewed.mu.Unlock()
	return reviewed.ids[recipientID]
}

var (
	httpCookieReference = regexp.MustCompile(`\{\{cookie:([^{}:]+)\}\}`)
	httpTokenReference  = regexp.MustCompile(`\{\{token:([^{}:]+)\}\}`)
	errRefInURL         = errors.New("{{cookie:…}} and {{token:…}} references are placed in headers and the body, not the URL or host_header")
)

// HTTPRequestTarget is the validated destination identity of an http_request call.
type HTTPRequestTarget struct {
	Method      string
	URL         *url.URL
	UnixSocket  string
	HostHeader  string
	RecipientID string
}

// ParseHTTPRequestTarget parses and validates the destination fields of an
// http_request call using one shared path for both pre-run review and execution.
func ParseHTTPRequestTarget(args map[string]any) (HTTPRequestTarget, error) {
	method, _ := args["method"].(string)
	method = strings.ToUpper(strings.TrimSpace(method))
	if method == "" {
		method = "GET"
	}
	rawURL, _ := args["url"].(string)
	hostHeaderRaw, _ := args["host_header"].(string)
	for _, field := range []string{rawURL, hostHeaderRaw} {
		if httpCookieReference.MatchString(field) || httpTokenReference.MatchString(field) {
			return HTTPRequestTarget{}, errRefInURL
		}
	}
	target, err := outboundhttp.NormalizeURL(rawURL)
	if err != nil {
		return HTTPRequestTarget{}, err
	}
	var unixSocket string
	if rawSock := args["unix_socket"]; rawSock != nil {
		p, ok := rawSock.(string)
		if !ok {
			return HTTPRequestTarget{}, fmt.Errorf("unix_socket must be a string")
		}
		p = strings.TrimSpace(p)
		if p == "" {
			return HTTPRequestTarget{}, fmt.Errorf("unix_socket must name a socket path")
		}
		unixSocket = p
	}
	var hostHeader string
	if rawHost := args["host_header"]; rawHost != nil {
		h, ok := rawHost.(string)
		if !ok {
			return HTTPRequestTarget{}, fmt.Errorf("host_header must be a string")
		}
		hostHeader = strings.TrimSpace(h)
	}
	var recipientID string
	if unixSocket == "" {
		id, _ := secretmatch.HTTPDestination(target)
		if hostHeader != "" {
			override := &url.URL{Scheme: target.Scheme, Host: hostHeader}
			overrideID, _ := secretmatch.HTTPDestination(override)
			if id != overrideID {
				id = secretmatch.DestinationKey(id, "request_overrides", "Host: "+strings.ToLower(hostHeader))
			}
		}
		recipientID = id
	}
	return HTTPRequestTarget{
		Method:      method,
		URL:         target,
		UnixSocket:  unixSocket,
		HostHeader:  hostHeader,
		RecipientID: recipientID,
	}, nil
}
