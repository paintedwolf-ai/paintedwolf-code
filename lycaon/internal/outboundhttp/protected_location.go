package outboundhttp

import (
	"net/http"
	"net/url"
)

// net/http parses Location before invoking CheckRedirect. Retain a protected,
// malformed Location until the owner can record the first response and decide
// the hop. A parse error from net/http would quote the original header.
type protectedLocationTransport struct {
	base     http.RoundTripper
	review   func(string) (string, []string)
	location []string
}

func (t *protectedLocationTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || !isRedirect(resp.StatusCode) {
		return resp, err
	}
	location := resp.Header.Get("Location")
	if _, err := url.Parse(location); err != nil {
		if _, refs := t.review(location); len(refs) > 0 {
			t.location = resp.Header.Values("Location")
			resp.Header.Del("Location")
		}
	}
	return resp, nil
}

func (in Request) doHop(client *http.Client, req *http.Request) (*http.Response, error) {
	if in.ReviewRedirect == nil {
		return client.Do(req)
	}
	guard := &protectedLocationTransport{base: client.Transport, review: in.ReviewRedirect}
	client.Transport = guard
	resp, err := client.Do(req)
	if resp != nil && guard.location != nil {
		resp.Header["Location"] = guard.location
	}
	return resp, err
}
