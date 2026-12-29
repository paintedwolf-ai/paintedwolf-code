package openaicompat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFetchCloudflareDailyNeurons(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/graphql" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"viewer": map[string]any{
					"accounts": []map[string]any{
						{
							"aiInferenceAdaptiveGroups": []map[string]any{
								{"sum": map[string]any{"totalNeurons": 2500}},
								{"sum": map[string]any{"totalNeurons": 1500}},
							},
						},
					},
				},
			},
		})
	}))
	defer srv.Close()

	prev := cloudflareGraphQLURL
	cloudflareGraphQLURL = srv.URL + "/graphql"
	t.Cleanup(func() { cloudflareGraphQLURL = prev })

	used, err := fetchCloudflareDailyNeurons(context.Background(), srv.Client(), "acct-1", "tok", time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	testutil.FailErr(t, "fetch daily neurons", err)
	if used != 4000 {
		t.Fatalf("used = %v, want 4000", used)
	}
}

func TestCloudflareUsageCacheSeparatesUTCDaysAcrossMidnight(t *testing.T) {
	var fetches int
	var seenStarts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches++
		var req cloudflareGraphQLRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode graphql request: %v", err)
			return
		}
		if s, _ := req.Variables["start"].(string); s != "" {
			seenStarts = append(seenStarts, s)
		}
		neurons := 4200.0
		if fetches >= 2 {
			neurons = 150.0
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"viewer": map[string]any{
					"accounts": []map[string]any{
						{
							"aiInferenceAdaptiveGroups": []map[string]any{
								{"sum": map[string]any{"totalNeurons": neurons}},
							},
						},
					},
				},
			},
		})
	}))
	defer srv.Close()

	prev := cloudflareGraphQLURL
	cloudflareGraphQLURL = srv.URL + "/graphql"
	t.Cleanup(func() { cloudflareGraphQLURL = prev })

	now := time.Date(2026, 6, 1, 23, 59, 50, 0, time.UTC)
	cache := NewCloudflareUsageCache()
	cache.now = func() time.Time { return now }

	// 1. First read on day 1 before UTC midnight.
	q1 := cache.Quota(context.Background(), srv.Client(), "acct-1", "tok")
	if q1 == nil || q1.Used != 4200 || q1.ResetsAt != "2026-06-02T00:00:00Z" {
		t.Fatalf("day1 quota = %+v, want Used=4200 ResetsAt=2026-06-02T00:00:00Z", q1)
	}

	// 2. Same UTC day within TTL hits cache without refetching.
	now = time.Date(2026, 6, 1, 23, 59, 55, 0, time.UTC)
	q1Cached := cache.Quota(context.Background(), srv.Client(), "acct-1", "tok")
	if q1Cached == nil || q1Cached.Used != 4200 || fetches != 1 {
		t.Fatalf("same-day cached quota = %+v fetches=%d, want Used=4200 fetches=1", q1Cached, fetches)
	}

	// 3. 15 seconds later across UTC midnight (still within 60s TTL) must miss day-1 cache
	// and prune earlier-day entries when writing day 2.
	now = time.Date(2026, 6, 2, 0, 0, 10, 0, time.UTC)
	q2 := cache.Quota(context.Background(), srv.Client(), "acct-1", "tok")
	if q2 == nil || q2.Used != 150 || q2.ResetsAt != "2026-06-03T00:00:00Z" || fetches != 2 {
		t.Fatalf("day2 quota = %+v fetches=%d, want Used=150 ResetsAt=2026-06-03T00:00:00Z fetches=2", q2, fetches)
	}
	if len(seenStarts) != 2 || seenStarts[0] != "2026-06-01T00:00:00Z" || seenStarts[1] != "2026-06-02T00:00:00Z" {
		t.Fatalf("graphql day starts = %v, want [2026-06-01T00:00:00Z 2026-06-02T00:00:00Z]", seenStarts)
	}

	cache.mu.Lock()
	if len(cache.entries) != 1 {
		cache.mu.Unlock()
		t.Fatalf("cache entries after day-2 write = %d, want 1 (earlier-day entry pruned)", len(cache.entries))
	}
	for _, entry := range cache.entries {
		if entry.day != "2026-06-02" {
			cache.mu.Unlock()
			t.Fatalf("remaining entry day = %q, want 2026-06-02", entry.day)
		}
	}
	cache.mu.Unlock()

	// 4. Another account on the same day keeps both current-day entries intact.
	_ = cache.Quota(context.Background(), srv.Client(), "acct-2", "tok")
	cache.mu.Lock()
	day2Count := len(cache.entries)
	cache.mu.Unlock()
	if day2Count != 2 {
		t.Fatalf("cache entries after second same-day account = %d, want 2", day2Count)
	}
}

func TestCloudflareAccountIDFromBaseURL(t *testing.T) {
	id, err := CloudflareAccountIDFromBaseURL(
		"https://api.cloudflare.com/client/v4/accounts/abc123def/ai/v1",
	)
	testutil.FailErr(t, "CloudflareAccountIDFromBaseURL failed", err)
	if id != "abc123def" {
		t.Fatalf("id = %q", id)
	}
	if _, err := CloudflareAccountIDFromBaseURL(
		"https://api.cloudflare.com/client/v4/accounts/YOUR_ACCOUNT_ID/ai/v1",
	); err == nil {
		t.Fatal("expected placeholder rejection")
	}
}
