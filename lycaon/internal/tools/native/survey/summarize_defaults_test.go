package survey

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/summarize"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tsparse"
)

func TestSummarizeDefaultFileRetainsSourceWithoutReferenceLeads(t *testing.T) {
	for _, tc := range []struct {
		path string
		body string
	}{
		{"pkg/target.go", "package pkg\n\nfunc Target() string { return \"useful detail\" }\n"},
		{"fixtures/target.json", "{\n  \"Target\": {\n    \"description\": \"useful detail\"\n  }\n}\n"},
		{"workflows/target.yaml", "Target:\n  description: useful detail\n"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, dir, tc.path, tc.body)
			writeFile(t, dir, "unrelated/caller.go", "package unrelated\nfunc Call() { Target() }\n")
			tool := testSummarizeTool(t, dir)
			tool.Catalog = sourcecatalog.New()
			raw, err := briefingJSON(context.Background(), tool, SummarizeRequest{Path: tc.path}, nativefixture.Context(dir))
			testutil.FailErr(t, "summarize file with shipped caps", err)
			resp := decodeSummarizeResponse(t, raw)
			if len(resp.Pack.Identity) == 0 || len(resp.Pack.Skeleton) == 0 || len(resp.Anchors) == 0 {
				t.Fatalf("file briefing lost structure or anchors: %+v", resp)
			}
			retained := false
			for _, window := range resp.Pack.Substance {
				if window.Path != tc.path {
					t.Fatalf("source window escaped target: %+v", window)
				}
				retained = retained || strings.Contains(window.Body, "useful detail")
			}
			if !retained {
				t.Fatalf("target source detail missing: %+v", resp.Pack.Substance)
			}
			if len(resp.Pack.Neighbors)+len(resp.Pack.CallSites)+len(resp.Pack.Imports) != 0 {
				t.Fatalf("default summary gathered reference leads: %+v", resp.Pack)
			}
		})
	}
}

func TestSummarizeDefaultDirectoryKeepsDocRankingWithoutFanInScan(t *testing.T) {
	dir := t.TempDir()
	fanInTieFixture(t, dir)
	writeFile(t, dir, "README.md", "# App\n\nSee [beta](beta/b.go).\n")
	g := testSummarizeGatherer(t, dir, summarize.DefaultCaps())
	catalog := sourcecatalog.New()
	g.access.catalog, g.access.trees, g.access.literalsIndex = catalog, catalog.Trees, catalog.Literals
	res, err := g.Gather(context.Background(), summarize.Request{Path: ".", Task: "explain beta"})
	testutil.FailErr(t, "gather directory with shipped caps", err)
	if res.Stats.FaninGrepPasses != 0 {
		t.Fatalf("default directory summary scanned repository fan-in: %+v", res.Stats)
	}
	docLinks := 0
	for path, importance := range res.Importance {
		if importance.FanIn != 0 {
			t.Fatalf("unexpected fan-in for %s: %+v", path, importance)
		}
		if path == "beta" || strings.HasPrefix(path, "beta/") {
			docLinks += importance.DocLinks
		}
	}
	if docLinks == 0 {
		t.Fatalf("documentation ranking lost: %+v", res.Importance)
	}
}

func TestSummarizeParseFeedbackCountsEveryFailureAndBoundsItsExamples(t *testing.T) {
	var sources summarySources
	var paths []string
	for count := 0; count <= tsparse.MaxFailureExamples+1; count++ {
		out := &tools.ToolInvocationOut{}
		ctx := tools.ToolContext{Effects: tools.InvocationEffects{Out: out}}
		reportParseFailures(ctx, sources.parseFailures, sources.parseFailureCount)
		if count == 0 {
			if len(out.Facts.Feedback) != 0 {
				t.Fatalf("clean parse emitted feedback: %v", out.Facts)
			}
		} else {
			if len(out.Facts.Feedback) != 1 {
				t.Fatalf("%d failures emitted %d feedback entries", count, len(out.Facts.Feedback))
			}
			f := out.Facts.Feedback[0]
			if f.Code != policycode.SourceAnalysisUnavailable.String() || f.Subject == nil || f.Subject.ID != paths[0] ||
				f.Details["parse_failure_count"] != count || !reflect.DeepEqual(f.Details["parse_paths"], paths) {
				t.Fatalf("%d parse failures projected as %+v", count, f)
			}
		}
		path := fmt.Sprintf("source-%d.go", count)
		sources.noteParseFailure(path, "source", &tsparse.Failure{Language: "go", Reason: "timeout"})
		if len(paths) < tsparse.MaxFailureExamples {
			paths = append(paths, path)
		}
	}
}
