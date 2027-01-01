package searchadmin

import (
	"bufio"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testdbseed"
	catalogtest "github.com/lycaon/lycaon/internal/testsetup/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestExportSearchResultsWritesRequestedFormat(t *testing.T) {
	f := newSearchFixture(t)
	p := f.addProject(t, "Exporter", "exporter-root", map[string]string{"a.txt": "unrelated\n"})
	f.seedRow(t, search.IndexRow{ID: "e1", ProjectID: p.ID, Source: search.SourceTool, HitKind: search.HitKindWeb,
		Snippet: "export-token one"})
	f.seedRow(t, search.IndexRow{ID: "e2", ProjectID: p.ID, Source: search.SourceTool, HitKind: search.HitKindWeb,
		Snippet: "export-token two"})

	// Recorded web results come from the store alone, so a folder whose index
	// refreshes meanwhile does not make the answer incomplete.
	const query = "kind:web export-token"
	for _, format := range []string{search.ExportFormatJSONL, search.ExportFormatCSV} {
		t.Run(format, func(t *testing.T) {
			body := jsonBody(t, wire.SearchExportRequest{Query: query, OriginProjectID: p.ID,
				Format: wire.SearchExportFormat(strings.ToUpper(format)), CaseSensitive: true})
			rec := f.post(t, "/v1/search/export", body)
			if rec.Code != 200 {
				t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Content-Type"); got != search.ExportContentType(format) {
				t.Fatalf("content type = %q", got)
			}
			if rec.Header().Get("X-Export-Truncated") != "false" {
				t.Fatalf("truncated header = %q", rec.Header().Get("X-Export-Truncated"))
			}
			if !strings.HasPrefix(rec.Header().Get("Content-Disposition"), "attachment; filename=") {
				t.Fatalf("disposition = %q", rec.Header().Get("Content-Disposition"))
			}
			if !strings.Contains(rec.Body.String(), "Exporter") {
				t.Fatalf("export lost the project name: %s", rec.Body.String())
			}
		})
	}
	t.Run("jsonl rows", func(t *testing.T) {
		rec := f.post(t, "/v1/search/export", jsonBody(t, wire.SearchExportRequest{Query: query, OriginProjectID: p.ID, Format: "jsonl"}))
		rows := 0
		scanner := bufio.NewScanner(rec.Body)
		for scanner.Scan() {
			var row map[string]any
			testutil.FailErr(t, "decode jsonl row", json.Unmarshal(scanner.Bytes(), &row))
			rows++
		}
		if rows < 2 {
			t.Fatalf("rows = %d, want the two seeded hits", rows)
		}
	})
}

func TestExportSearchResultsReportsTruncatedWhileRootRefreshing(t *testing.T) {
	f := newSearchFixture(t)
	p := f.addProject(t, "RefreshingExporter", "refreshing-root", map[string]string{"a.txt": "unrelated\n"})
	f.seedRow(t, search.IndexRow{ID: "r1", ProjectID: p.ID, Source: search.SourceTool, HitKind: search.HitKindWeb,
		Snippet: "refresh-export-token one"})
	body := jsonBody(t, wire.SearchExportRequest{
		Query: "refresh-export-token", OriginProjectID: p.ID, Format: wire.SearchExportFormatCSV, CaseSensitive: true,
	})

	settledBefore := f.post(t, "/v1/search/export", body)
	if settledBefore.Code != 200 || settledBefore.Header().Get("X-Export-Truncated") != "false" {
		t.Fatalf("settled before refresh: status=%d truncated=%q body=%s",
			settledBefore.Code, settledBefore.Header().Get("X-Export-Truncated"), settledBefore.Body.String())
	}

	root := sourcecatalog.Root{ID: p.Roots[0].ID, Path: p.Roots[0].Path}
	rel, err := backgroundwork.Process().Acquire(t.Context(), backgroundwork.Request{
		Lane:      root.Path,
		Volume:    fspath.VolumesBelow(root.Path).Of(root.Path),
		Priority:  backgroundwork.PriorityInteractive,
		Resources: []backgroundwork.Resource{backgroundwork.ResourceDirectory},
		Units:     map[backgroundwork.Resource]int{backgroundwork.ResourceDirectory: 4},
	})
	testutil.FailErr(t, "hold directory admission for refreshing root", err)
	releaseAll := sync.OnceFunc(rel)
	t.Cleanup(releaseAll)

	sourcecatalog.Process().InvalidateRoot(root.Path)
	testutil.WaitFor(t, "source root enters refreshing state", func() bool {
		status, err := sourcecatalog.Process().Trees.IndexStatus(t.Context(), p.ID, root)
		return err == nil && status.Refreshing
	})

	refreshing := f.post(t, "/v1/search/export", body)
	if refreshing.Code != 200 || refreshing.Header().Get("X-Export-Truncated") != "true" {
		t.Fatalf("while refreshing: status=%d truncated=%q, want 200 and true",
			refreshing.Code, refreshing.Header().Get("X-Export-Truncated"))
	}

	releaseAll()
	testutil.FailErr(t, "settle after refresh", catalogtest.AwaitIndex(t.Context(), sourcecatalog.Process(), p.ID, root))

	settledAfter := f.post(t, "/v1/search/export", body)
	if settledAfter.Code != 200 || settledAfter.Header().Get("X-Export-Truncated") != "false" {
		t.Fatalf("settled after refresh: status=%d truncated=%q, want 200 and false",
			settledAfter.Code, settledAfter.Header().Get("X-Export-Truncated"))
	}
}

func TestExportSearchResultsSARIFForScanFindings(t *testing.T) {
	f := newSearchFixture(t)
	p := f.addProject(t, "Scanner", "scanner-root", nil)
	testdbseed.InsertScan(t, f.database, "exported", wire.CodeScanStatusComplete)
	f.seedRow(t, search.IndexRow{ID: "scan-1", ProjectID: p.ID, Source: search.SourceFinding, HitKind: search.HitKindFinding, SourceRef: "exported",
		Kind: "scan", Shape: "artifact", Handle: "opengrep:test", Path: "src/a.go", Line: 4, Trust: "high",
		Snippet: "scan export finding"})

	rec := f.post(t, "/v1/search/export", `{"query":"kind:scan","format":"sarif","origin_project_id":"`+p.ID+`"}`)
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != search.ExportContentType(search.ExportFormatSARIF) {
		t.Fatalf("content type = %q", got)
	}
	var doc struct {
		Runs []struct {
			Results []struct {
				RuleID string `json:"ruleId"`
				Level  string `json:"level"`
			} `json:"results"`
		} `json:"runs"`
	}
	testutil.FailErr(t, "decode sarif", json.Unmarshal(rec.Body.Bytes(), &doc))
	if len(doc.Runs) != 1 || len(doc.Runs[0].Results) != 1 || !strings.Contains(doc.Runs[0].Results[0].RuleID, "opengrep:test") {
		t.Fatalf("sarif = %s", rec.Body.String())
	}

	scope := f.post(t, "/v1/search/export", `{"query":"scan export finding","format":"sarif","origin_project_id":"`+p.ID+`"}`)
	requireErrorCode(t, scope, wire.ApiErrorCodeSearchExportSarifScope)
}

func TestExportSearchResultsRefusals(t *testing.T) {
	f := newSearchFixture(t)
	f.addProject(t, "Refusals", "refusals-root", nil)
	for _, tc := range []struct {
		name string
		body string
		want wire.ApiErrorCode
	}{
		{"malformed body", `[`, wire.ApiErrorCodeInvalidJson},
		{"blank query", `{"query":" ","format":"jsonl"}`, wire.ApiErrorCodeInvalidRequest},
		{"unknown format", `{"query":"x","format":"xml"}`, wire.ApiErrorCodeSearchExportInvalidFormat},
		{"unknown origin", `{"query":"x","format":"csv","origin_project_id":"missing-project"}`, wire.ApiErrorCodeProjectNotFound},
		{"parse error", `{"query":"alpha kind:","format":"csv"}`, wire.ApiErrorCodeSearchQueryInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireErrorCode(t, f.post(t, "/v1/search/export", tc.body), tc.want)
		})
	}
}

func TestSearchHitsToSecurityFindingsMapsTrustAndLocation(t *testing.T) {
	findings := searchHitsToSecurityFindings([]search.Hit{
		{Handle: "rule-a", Path: "a.go", Line: 3},
		{HintCode: "hint-b", SourceRef: "ref-b"},
	})
	if len(findings) != 2 || findings[0].RuleID != "rule-a" || findings[0].Locations[0].URI != "a.go" || findings[0].Locations[0].StartLine != 3 ||
		findings[1].RuleID != "hint-b" || findings[1].Locations[0].URI != "ref-b" {
		t.Fatalf("findings = %+v", findings)
	}
}

// A finding row exports the level it recorded, or unknown outside the level
// vocabulary; every other row exports as info.
func TestSearchHitsToSecurityFindingsLevelFollowsRecordedLevel(t *testing.T) {
	trusts := []string{"", "structured", "Critical", "error", "warning"}
	for _, level := range wire.AllFindingLevelValues() {
		trusts = append(trusts, string(level))
	}
	for _, kind := range []string{search.HitKindFinding, search.HitKindMessage, search.HitKindCode} {
		for _, trust := range trusts {
			got := searchHitsToSecurityFindings([]search.Hit{{HitKind: kind, Handle: "r", Path: "p", Trust: trust}})[0].Level
			want := wire.FindingLevelInfo
			if kind == search.HitKindFinding {
				want = wire.FindingLevelUnknown
				if slices.Contains(wire.AllFindingLevelValues(), wire.FindingLevel(trust)) {
					want = wire.FindingLevel(trust)
				}
			}
			if got != want {
				t.Errorf("%s row with trust %q: level %q, want %q", kind, trust, got, want)
			}
		}
	}
}
