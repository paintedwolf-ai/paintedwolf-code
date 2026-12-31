package searchadmin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestFederatedCoverageKeepsUnitsThroughAPIAndPages(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(configlayout.FindModuleRoot(), "test/fixtures/search/coverage.json"))
	testutil.FailErr(t, "read shared wire coverage vectors", err)
	var issues []wire.SearchIssue
	testutil.FailErr(t, "decode wire coverage vectors", json.Unmarshal(raw, &issues))
	for _, issue := range issues {
		t.Run(string(issue.Reason), func(t *testing.T) {
			// Zero-hit case preserves typed coverage metadata.
			zeroResp := toWireSearchResponse(&search.Result{
				Issues:        []search.Issue{{Executor: issue.Executor, Reason: search.IssueReason(issue.Reason), Count: issue.Count, Limit: issue.Limit}},
				Status:        search.ResultStatusPartial,
				CountRelation: search.CountRelationLowerBound,
			})
			rawZero, err := json.Marshal(zeroResp)
			testutil.FailErr(t, "encode zero API response", err)
			var receivedZero wire.SearchResponse
			testutil.FailErr(t, "decode zero API response", json.Unmarshal(rawZero, &receivedZero))
			zeroPage, err := searchResponsePage(receivedZero, 1, 0, 1, "coverage")
			testutil.FailErr(t, "page zero coverage response", err)
			if !reflect.DeepEqual(zeroPage.Issues, []wire.SearchIssue{issue}) || zeroPage.Exhaustive || zeroPage.CountRelation != wire.SearchCountRelationLowerBound {
				t.Fatalf("API changed typed coverage on zero-hit page: %+v", zeroPage)
			}

			// Nonempty two-hit continuation preserves exact issues and lower bound across cursor pages.
			twoHitResp := toWireSearchResponse(&search.Result{
				Hits: []search.Hit{
					{ID: "hit-1", Kind: search.HitKindCode, Source: "code", ProjectID: "p1", Title: "first"},
					{ID: "hit-2", Kind: search.HitKindCode, Source: "code", ProjectID: "p1", Title: "second"},
				},
				Issues:        []search.Issue{{Executor: issue.Executor, Reason: search.IssueReason(issue.Reason), Count: issue.Count, Limit: issue.Limit}},
				Status:        search.ResultStatusPartial,
				CountRelation: search.CountRelationLowerBound,
			})
			rawTwo, err := json.Marshal(twoHitResp)
			testutil.FailErr(t, "encode two-hit API response", err)
			var receivedTwo wire.SearchResponse
			testutil.FailErr(t, "decode two-hit API response", json.Unmarshal(rawTwo, &receivedTwo))

			cache := newSearchPageCache()
			gen := cache.put("coverage", receivedTwo)
			page1, err := searchResponsePage(receivedTwo, gen, 0, 1, "coverage")
			testutil.FailErr(t, "page 1 coverage response", err)
			if len(page1.Hits) != 1 || page1.Hits[0].HitID != "hit-1" || page1.NextCursor == "" {
				t.Fatalf("page 1 hits/cursor = %+v", page1)
			}
			if !reflect.DeepEqual(page1.Issues, []wire.SearchIssue{issue}) || page1.Exhaustive || page1.CountRelation != wire.SearchCountRelationLowerBound {
				t.Fatalf("page 1 lost typed coverage: %+v", page1)
			}

			var cached wire.SearchResponse
			decodedGen, decodedOffset, err := globalSearchPages.DecodeAt(page1.NextCursor, "coverage", func(g uint64) bool {
				var ok bool
				cached, ok = cache.get(g, "coverage")
				return ok
			})
			testutil.FailErr(t, "decode continuation cursor", err)
			if decodedGen != gen || decodedOffset != 1 {
				t.Fatalf("decoded cursor = (gen=%d, offset=%d), want (gen=%d, offset=1)", decodedGen, decodedOffset, gen)
			}
			page2, err := searchResponsePage(cached, decodedGen, decodedOffset, 1, "coverage")
			testutil.FailErr(t, "page 2 coverage response", err)
			if len(page2.Hits) != 1 || page2.Hits[0].HitID != "hit-2" || page2.NextCursor != "" {
				t.Fatalf("page 2 hits/cursor = %+v", page2)
			}
			if !reflect.DeepEqual(page2.Issues, []wire.SearchIssue{issue}) || page2.Exhaustive || page2.CountRelation != wire.SearchCountRelationLowerBound {
				t.Fatalf("page 2 lost typed coverage: %+v", page2)
			}
		})
	}
}
