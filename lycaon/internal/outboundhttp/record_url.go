package outboundhttp

import (
	"net/url"
	"strings"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

// RecordURL keeps the origin and path. Preserve value-free reference tokens
// in the recorded path while retaining URL escaping for other path bytes.
func RecordURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	out := (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawPath: u.RawPath}).String()
	secretmatch.ReplaceReferenceTokens(u.Path, func(id string) string {
		ref := secretmatch.ReferenceToken(id)
		out = strings.ReplaceAll(out, url.PathEscape(ref), ref)
		return ref
	})
	return out
}

func protectedHop(hops []Hop, refused Hop) *RedirectError {
	chain := append([]Hop(nil), hops...)
	chain = append(chain, refused)
	for i := range chain {
		chain[i].URL = RecordURL(chain[i].URL)
		chain[i].Location = RecordURL(chain[i].Location)
	}
	return &RedirectError{ProtectedLocation: true, Reason: "redirect location contains protected request data", Hops: chain}
}
