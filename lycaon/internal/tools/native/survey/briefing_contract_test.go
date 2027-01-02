package survey

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/summarize"
	"github.com/lycaon/lycaon/internal/testutil"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func prepareBriefingCatalog(t *testing.T, dir string, tool *SummarizeTool) {
	t.Helper()
	if tool.Catalog == nil {
		tool.Catalog = sourcecatalog.New()
	}
	t.Cleanup(func() {
		testutil.FailErr(t, "drain briefing index", tool.Catalog.Drain(context.WithoutCancel(t.Context())))
	})
	tctx := nativefixture.Context(dir)
	resolved, err := projectpaths.ResolveRead(t.Context(), tool.Boundary, tctx, ".")
	testutil.FailErr(t, "resolve briefing root", err)
	scope, err := tool.Boundary.CompileReadScope(t.Context(), dir, tctx.ProfileID())
	testutil.FailErr(t, "compile briefing scope", err)
	reader, status, err := tool.Catalog.Trees.OpenSummary(t.Context(), tctx.Identity.ProjectID, sourcecatalog.Root{ID: resolved.Root.ID, Path: dir}, sourcecatalog.TreeScope{Key: scope.Key, Filter: scope.Filter, PruneNestedVCS: true}, 30*time.Second)
	testutil.FailErr(t, "prepare briefing catalog", err)
	if reader == nil {
		t.Fatalf("catalog not ready: %+v", status)
	}
	testutil.FailErr(t, "close preparation view", reader.Close())
}

func TestPatternBriefingWorkBoundIncludesDiscovery(t *testing.T) {
	for _, size := range []int{33, 129} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			dir := t.TempDir()
			for i := range size {
				writeFile(t, dir, fmt.Sprintf("file-%03d.txt", i), strings.Repeat("ordinary content\n", 30))
			}
			writeFile(t, dir, "zzz.txt", "Needle with useful evidence\n")
			tool := testSummarizeTool(t, dir)
			tool.Caps.Gather.MaxFilesRead = 4
			tool.Caps.Gather.FileReadBytes = 128
			tool.Caps.Gather.MaxBytes = 512
			prepareBriefingCatalog(t, dir, tool)
			var observed summarize.Result
			observedCount := 0
			tool.Observe = func(result summarize.Result) {
				observed = result
				observedCount++
			}
			args := SummarizeRequest{Path: ".", Pattern: "Needle"}
			var result SummarizeResponse
			var totalFilesRead, totalMetadataRows int
			var totalBytesRead int64
			for page := 0; page < size; page++ {
				observed = summarize.Result{}
				beforeCount := observedCount
				raw, err := briefingJSON(t.Context(), tool, args, nativefixture.Context(dir))
				testutil.FailErr(t, "pattern work page", err)
				if observedCount != beforeCount+1 {
					t.Fatalf("page %d: Observe calls = %d, want %d", page, observedCount, beforeCount+1)
				}
				result = decodeSummarizeResponse(t, raw)
				work := observed.Orchestration.Curator
				totalFilesRead += work.SourceFilesRead
				totalBytesRead += work.SourceBytesRead
				totalMetadataRows += work.MetadataRowsRead
				if work.SourceFilesRead > 4 || work.SourceBytesRead > 512 || work.MetadataRowsRead > 5 || tool.Caps.EstimateTokens(raw) > tool.Caps.Pack.WireBudgetTokens {
					t.Fatalf("pattern work=%+v", work)
				}
				if strings.Contains(raw, "\"orchestration\"") || strings.Contains(raw, "\"gaps\"") {
					t.Fatal("host diagnostics leaked into briefing")
				}
				if result.Coverage.NextCursor == "" {
					break
				}
				args = SummarizeRequest{Path: ".", Pattern: "Needle", Cursor: result.Coverage.NextCursor}
			}
			if observedCount == 0 || totalFilesRead == 0 || totalBytesRead == 0 || totalMetadataRows == 0 {
				t.Fatalf("expected non-zero observed pattern work: calls=%d files=%d bytes=%d metadata=%d",
					observedCount, totalFilesRead, totalBytesRead, totalMetadataRows)
			}
			if result.Coverage.MatchesObserved != 1 || result.Coverage.MatchingFilesObserved != 1 || len(result.Anchors) == 0 {
				t.Fatalf("pattern final page=%+v", result)
			}
		})
	}
}

func TestBriefingDoesNotSuggestObservedNonTextSource(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "metadata.any", "\x00\x01\x02opaque bytes")
	g := testSummarizeGatherer(t, dir, summarize.DefaultCaps())
	if _, ok := g.sources.Outline(t.Context(), "metadata.any"); ok {
		t.Fatal("binary source accepted as text")
	}
	actions := g.sources.actionableSources([]summarize.NextAction{{Tool: "summarize", Path: "metadata.any"}, {Tool: "summarize", Path: "src"}})
	if len(actions) != 1 || actions[0].Path != "src" {
		t.Fatalf("source actions=%+v", actions)
	}
}

func TestBriefingRetainsLateDefinitionAcrossReadStrategies(t *testing.T) {
	for _, chunkBytes := range []int{256, 1 << 20} {
		t.Run(fmt.Sprint(chunkBytes), func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, dir, "principal.go", "package principal\n"+strings.Repeat("// context\n", 100)+"func Subsumes() bool {\n return true\n}\n")
			tool := testSummarizeTool(t, dir)
			tool.Caps.Gather.FileChunkBytes = chunkBytes
			tool.Caps.Gather.FileHeadLines = 20
			raw, err := briefingJSON(t.Context(), tool, SummarizeRequest{Task: "How does Subsumes work?", Path: "principal.go"}, nativefixture.Context(dir))
			testutil.FailErr(t, "late definition briefing", err)
			result := decodeSummarizeResponse(t, raw)
			found := false
			for _, window := range result.Pack.Substance {
				found = found || strings.Contains(window.Body, "return true")
			}
			if !found {
				t.Fatalf("late definition missing: %s", raw)
			}
		})
	}
}

// A line longer than the read buffer reaches the outline whole, in valid text and
// within the chunk size, also when a character lies on a boundary.
func TestSummaryChunksKeepCharactersOfAVeryLongLineWhole(t *testing.T) {
	dir := t.TempDir()
	content := "x" + strings.Repeat("\u00e9\u6f22", 40_000) + "\nlast line\n"
	writeFile(t, dir, "long.txt", content)
	g := testSummarizeGatherer(t, dir, summarize.DefaultCaps())
	const chunkBytes = 1000
	var got strings.Builder
	last := 0
	err := g.sources.scanSummaryChunks(t.Context(), filepath.Join(dir, "long.txt"), chunkBytes, func(line int, chunk []byte) error {
		if len(chunk) > chunkBytes || !utf8.Valid(chunk) {
			return fmt.Errorf("chunk of %d bytes, valid text %t", len(chunk), utf8.Valid(chunk))
		}
		last = line
		_, err := got.Write(chunk)
		return err
	})
	testutil.FailErr(t, "scan the long line", err)
	if got.String() != content || last > 2 {
		t.Fatalf("chunks hold %d of %d bytes and end at line %d", got.Len(), len(content), last)
	}
}
