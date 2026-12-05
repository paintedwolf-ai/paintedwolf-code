// Package httpevidence holds screened HTTP facts shared by tools and execution records.
package httpevidence

// RedirectHop contains the public request facts for one redirect.
type RedirectHop struct {
	Status                   int      `json:"status"`
	URL                      string   `json:"url"`
	Location                 string   `json:"location"`
	Method                   string   `json:"method,omitempty"`
	RedirectSecretReferences []string `json:"redirect_secret_references,omitempty"`
}

// RedirectHops preserves the order in which the host reviewed the route.
type RedirectHops []RedirectHop

// Facts projects typed hops for the existing open-ended tool feedback details.
func (hops RedirectHops) Facts() []any {
	if len(hops) == 0 {
		return nil
	}
	out := make([]any, 0, len(hops))
	for _, h := range hops {
		item := map[string]any{"status": h.Status, "url": h.URL, "location": h.Location}
		if h.Method != "" {
			item["method"] = h.Method
		}
		if len(h.RedirectSecretReferences) > 0 {
			item["redirect_secret_references"] = h.RedirectSecretReferences
		}
		out = append(out, item)
	}
	return out
}
