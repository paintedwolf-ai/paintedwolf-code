package webresearch

import (
	"slices"
	"testing"
)

func TestFinalizeSearchResultUsesPrimaryOutcomes(t *testing.T) {
	soft := map[string]struct{}{"fb1": {}, "fb2": {}}
	hit := WebHit{URL: "https://example.com/a", Title: "a"}
	for _, tc := range []struct {
		name          string
		outcomes      []providerOutcome
		ok, partial   bool
		hits          int
		err           string
		skipped       []string
		unasked       []string
		fallbackEmpty int
	}{
		{
			name: "zero-hit fallback does not mask a failed primary",
			outcomes: []providerOutcome{
				{providerID: "brave", reason: "request_rejected", detail: "HTTP 422"},
				{providerID: "fb1", ok: true},
				{providerID: "fb2", reason: "paced"},
			},
			err: "brave: HTTP 422", skipped: []string{"brave", "fb2"}, fallbackEmpty: 1,
		},
		{
			name: "a source without a turn is named beside hits",
			outcomes: []providerOutcome{
				{providerID: "direct", ok: true, hits: []WebHit{hit}},
				{providerID: "fb2", reason: "paced"},
			},
			unasked: []string{"seed"},
			ok:      true, partial: true, hits: 1, skipped: []string{"seed"},
		},
		{
			name: "fallback hits stand in for a failed primary",
			outcomes: []providerOutcome{
				{providerID: "brave", reason: "unavailable"},
				{providerID: "fb1", ok: true, hits: []WebHit{hit}},
			},
			ok: true, partial: true, hits: 1, skipped: []string{"brave"},
		},
		{
			name: "unconfigured primary is an empty result",
			outcomes: []providerOutcome{
				{providerID: "brave", reason: "auth_missing"},
				{providerID: "fb1", reason: "unavailable"},
			},
			ok: true, skipped: []string{"brave"}, fallbackEmpty: 1,
		},
		{
			name: "primary hits ignore fallbacks",
			outcomes: []providerOutcome{
				{providerID: "brave", ok: true, hits: []WebHit{hit}},
				{providerID: "fb1", reason: "unavailable"},
			},
			ok: true, hits: 1, skipped: []string{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := finalizeSearchResult("q", 5, tc.outcomes, soft, tc.unasked)
			var skipped []string
			for _, s := range r.ProvidersSkipped {
				skipped = append(skipped, s.Provider)
			}
			if r.OK != tc.ok || r.Partial != tc.partial || len(r.Results) != tc.hits || r.Error != tc.err ||
				!slices.Equal(skipped, tc.skipped) && len(skipped)+len(tc.skipped) > 0 || r.FallbackEmptyCount != tc.fallbackEmpty {
				t.Fatalf("result = %+v", r)
			}
		})
	}
}
