package webresearch

import (
	"context"
	"net/http"
	"testing"

	"github.com/lycaon/lycaon/internal/outboundhttp"
)

func TestRESTSearchBindsHitsAndFailuresToProvider(t *testing.T) {
	t.Parallel()
	const result = `{"organic":[{"title":"result","link":"https://example.org/article"}]}`
	for _, tc := range []struct {
		name   string
		key    string
		body   string
		err    error
		reason OutcomeReason
		calls  int
	}{
		{"missing credentials", "", result, nil, ReasonAuthMissing, 0},
		{"valid response", "fixture", result, nil, ReasonOK, 1},
		{"malformed response", "fixture", "{", nil, ReasonParseError, 1},
		{"canceled exchange", "fixture", result, context.Canceled, ReasonCut, 1},
		{"timed out exchange", "fixture", result, context.DeadlineExceeded, ReasonTimeout, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			provider := NewRESTSearchProvider(serperRESTSpec(), KindKeyed, func(_ context.Context, req outboundhttp.Request) (outboundhttp.Response, error) {
				calls++
				if req.URL != serperSearchURL || req.Method != http.MethodPost {
					t.Fatalf("unexpected endpoint %s %s", req.Method, req.URL)
				}
				return outboundhttp.Response{Status: http.StatusOK, Body: []byte(tc.body)}, tc.err
			})
			out := provider.Search(t.Context(), Settings{Keys: map[string]string{"serper": tc.key}}, "fixture query", 3)
			if calls != tc.calls || out.providerID != "serper" || out.reason != tc.reason || out.ok != (tc.reason == ReasonOK) {
				t.Fatalf("calls=%d outcome=%+v, want %d and %s", calls, out, tc.calls, tc.reason)
			}
			if out.ok {
				if len(out.hits) != 1 || out.hits[0].Provider != out.providerID || out.hits[0].URL != "https://example.org/article" {
					t.Fatalf("attributed hits=%+v", out.hits)
				}
			} else if len(out.hits) > 0 {
				t.Fatalf("failed provider supplied hits: %+v", out.hits)
			}
		})
	}
}
