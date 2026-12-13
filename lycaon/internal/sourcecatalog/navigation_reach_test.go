package sourcecatalog_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

func outlineCaptureAnalyzer(ctx context.Context, path string, src []byte) (sourcecatalog.FileCapture, error) {
	res := fileoutline.AnalyzeText(ctx, path, src)
	if ctx.Err() != nil {
		return sourcecatalog.FileCapture{}, ctx.Err()
	}
	fc := sourcecatalog.FileCapture{
		Language: res.Language,
	}
	if res.ParseFailure != nil {
		if res.ParseFailure.Incomplete() {
			fc.ParseIncomplete = true
		} else {
			fc.ParseFailed = true
		}
		fc.FailureReason = res.ParseFailure.Reason
		return fc, nil
	}
	for _, d := range res.Definitions {
		fc.Definitions = append(fc.Definitions, sourcecatalog.CaptureDefinition{
			Kind:      d.Kind,
			Name:      d.Name,
			NameLine:  d.NameLine,
			FirstLine: d.FirstLine,
			LastLine:  d.LastLine,
			StartByte: d.StartByte,
			EndByte:   d.EndByte,
		})
	}
	for _, c := range res.Calls {
		fc.Calls = append(fc.Calls, sourcecatalog.CaptureCall{
			Name:      c.Name,
			Line:      c.Line,
			StartByte: c.StartByte,
			EndByte:   c.EndByte,
		})
	}
	return fc, nil
}

func pinDiskFile(t *testing.T, rootID, rootPath, rel string) sourcecatalog.PinnedFile {
	t.Helper()
	full := filepath.Join(rootPath, filepath.FromSlash(rel))
	obs, err := fspath.ObserveFile(full)
	testutil.FailErr(t, "observe pinned file", err)
	return sourcecatalog.PinnedFile{
		RootID:   rootID,
		RootPath: rootPath,
		Path:     rel,
		Size:     obs.Size,
		Entry:    sourcecatalog.Entry{RootID: rootID, Path: rel, Size: obs.Size},
		Version:  obs,
		ReadBytes: func(context.Context) ([]byte, error) {
			return os.ReadFile(full)
		},
	}
}

func writeTestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(full), 0o755))
	testutil.FailErr(t, "write file", os.WriteFile(full, []byte(content), 0o600))
}

func TestReachFamiliesAmbiguityAndOverlays(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "src/lib.ts", "export function render(x: number) { return x; }\n")
	writeTestFile(t, root, "src/app.tsx", "export function App() { render(1); return <div />; }\n")
	writeTestFile(t, root, "src/call_only.js", "render(2);\n")
	writeTestFile(t, root, "src/other.ts", "export function render(s: string) { return s; }\n")
	writeTestFile(t, root, "py/other.py", "def render(x):\n    return x\nrender(3)\n")

	cat := sourcecatalog.New()
	manifest := sourcecatalog.CaptureManifest{
		ScopeID:    "scope-a",
		ViewID:     "view-1",
		Revision:   1,
		Enumerated: true,
		Files: []sourcecatalog.PinnedFile{
			pinDiskFile(t, "r1", root, "src/lib.ts"),
			pinDiskFile(t, "r1", root, "src/app.tsx"),
			pinDiskFile(t, "r1", root, "src/call_only.js"),
			pinDiskFile(t, "r1", root, "src/other.ts"),
			pinDiskFile(t, "r1", root, "py/other.py"),
		},
	}

	// Search JS/TS/TSX family for calls named "render", excluding src/lib.ts.
	res := cat.Captures.LookupReach(t.Context(), sourcecatalog.ReachRequest{
		Manifest:      manifest,
		Language:      "typescript",
		TargetNames:   []string{"render"},
		Role:          sourcecatalog.ReachRoleCall,
		ExcludeRootID: "r1",
		ExcludePath:   "src/lib.ts",
		Analyzer:      outlineCaptureAnalyzer,
	})
	if !res.Coverage.Complete || res.Coverage.State != "complete" {
		t.Fatalf("expected complete coverage, got %+v", res.Coverage)
	}
	if res.Coverage.LanguageFamily != "js_ts" {
		t.Fatalf("family = %q, want js_ts", res.Coverage.LanguageFamily)
	}
	if res.Coverage.ExcludedFamilyFiles != 1 {
		t.Fatalf("excluded family files = %d, want 1 (python)", res.Coverage.ExcludedFamilyFiles)
	}
	if res.DistinctFiles != 2 || res.DistinctSites != 2 {
		t.Fatalf("expected 2 files / 2 sites (app.tsx + call_only.js), got files=%d sites=%d rows=%+v",
			res.DistinctFiles, res.DistinctSites, res.Rows)
	}

	// Same-name ambiguity: include src/lib.ts as well so both render declarations are visible.
	resAll := cat.Captures.LookupReach(t.Context(), sourcecatalog.ReachRequest{
		Manifest:    manifest,
		Language:    "typescript",
		TargetNames: []string{"render"},
		Role:        sourcecatalog.ReachRoleCall,
		Analyzer:    outlineCaptureAnalyzer,
	})
	if !resAll.Ambiguity.Ambiguous || resAll.Ambiguity.VisibleDeclarations["render"] != 2 {
		t.Fatalf("expected ambiguous render with 2 visible declarations, got %+v", resAll.Ambiguity)
	}
	if resAll.Ambiguity.MatchCriterion != "same_name_call_sites_across_possible_declarations" {
		t.Fatalf("match criterion = %q", resAll.Ambiguity.MatchCriterion)
	}

	// Pinned overlay version: later disk edit never leaks into pinned overlay snapshot.
	overlayManifest := sourcecatalog.CaptureManifest{
		ScopeID:    "scope-a",
		ViewID:     "view-overlay",
		Revision:   2,
		Enumerated: true,
		Files: []sourcecatalog.PinnedFile{
			{
				RootID:       "r1",
				RootPath:     root,
				Path:         "src/call_only.js",
				OverlayBytes: []byte("pinnedOnly(1);\n"),
			},
		},
	}
	writeTestFile(t, root, "src/call_only.js", "diskChanged(99);\n")
	overlayRes := cat.Captures.LookupReach(t.Context(), sourcecatalog.ReachRequest{
		Manifest:    overlayManifest,
		Language:    "javascript",
		TargetNames: []string{"pinnedOnly"},
		Role:        sourcecatalog.ReachRoleCall,
		Analyzer:    outlineCaptureAnalyzer,
	})
	if overlayRes.DistinctSites != 1 || overlayRes.Rows[0].Name != "pinnedOnly" {
		t.Fatalf("overlay snapshot failed to preserve pinned bytes: %+v", overlayRes)
	}
}

func TestReachPrefilterAndCoverageAccounting(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "a.go", "package p\nfunc Target() {}\n")
	writeTestFile(t, root, "b.go", "package p\nfunc Caller() { Target() }\n")
	writeTestFile(t, root, "c.go", "package p\nfunc Unrelated() { other() }\n")

	cat := sourcecatalog.New()
	files := []sourcecatalog.PinnedFile{
		pinDiskFile(t, "r1", root, "a.go"),
		pinDiskFile(t, "r1", root, "b.go"),
		pinDiskFile(t, "r1", root, "c.go"),
	}
	// Populate LiteralSearch blooms for exact pinned versions.
	for _, f := range files {
		read := cat.Literals.BeginRead(root, f.Entry, f.Version)
		if read != nil {
			src, err := os.ReadFile(filepath.Join(root, f.Path))
			testutil.FailErr(t, "read for bloom", err)
			r := read.Wrap(t.Context(), strings.NewReader(string(src)))
			buf := make([]byte, len(src)+16)
			for {
				_, rerr := r.Read(buf)
				if rerr != nil {
					break
				}
			}
			read.Commit()
			read.Close()
		}
	}

	manifest := sourcecatalog.CaptureManifest{
		ScopeID: "scope-prefilter", ViewID: "v1", Revision: 1, Enumerated: true, Files: files,
	}
	res := cat.Captures.LookupReach(t.Context(), sourcecatalog.ReachRequest{
		Manifest:       manifest,
		Language:       "go",
		TargetNames:    []string{"Target"},
		Role:           sourcecatalog.ReachRoleCall,
		AllowPrefilter: true,
		Analyzer:       outlineCaptureAnalyzer,
	})
	if !res.Coverage.Complete || res.Coverage.PrefilterDischarged != 1 {
		t.Fatalf("expected 1 prefilter discharge (c.go) and complete coverage, got %+v", res.Coverage)
	}
	if res.DistinctFiles != 1 || res.Rows[0].Path != "b.go" {
		t.Fatalf("expected match in b.go only, got %+v", res.Rows)
	}

	// Bounded MaxParseFiles alone cannot establish complete coverage (splits pending vs skipped).
	partialRes := cat.Captures.LookupReach(t.Context(), sourcecatalog.ReachRequest{
		Manifest:      manifest,
		Language:      "go",
		TargetNames:   []string{"Target"},
		Role:          sourcecatalog.ReachRoleCall,
		MaxParseFiles: 1,
		Analyzer:      outlineCaptureAnalyzer,
	})
	if partialRes.Coverage.Complete || partialRes.Coverage.PendingFiles == 0 || partialRes.Coverage.SkippedFiles != 0 {
		t.Fatalf("expected partial with pending > 0 and skipped == 0, got %+v", partialRes.Coverage)
	}

	// Partially enumerable manifest must stay partial and never invent pending counts.
	unenumManifest := manifest
	unenumManifest.Enumerated = false
	unenumManifest.IncompleteReason = "root_boundary"
	unenumRes := cat.Captures.LookupReach(t.Context(), sourcecatalog.ReachRequest{
		Manifest:    unenumManifest,
		Language:    "go",
		TargetNames: []string{"Target"},
		Role:        sourcecatalog.ReachRoleCall,
		Analyzer:    outlineCaptureAnalyzer,
	})
	if unenumRes.Coverage.Complete || unenumRes.Coverage.PartialReason != "root_boundary" {
		t.Fatalf("expected partial root_boundary, got %+v", unenumRes.Coverage)
	}

	// Declarative non-callable grammar produces 0 call rows by definition.
	declRes := cat.Captures.LookupReach(t.Context(), sourcecatalog.ReachRequest{
		Manifest:    manifest,
		Language:    "json",
		TargetNames: []string{"host"},
		Role:        sourcecatalog.ReachRoleCall,
		Analyzer:    outlineCaptureAnalyzer,
	})
	if !declRes.Coverage.NonCallableGrammar || !declRes.Coverage.Complete || len(declRes.Rows) != 0 {
		t.Fatalf("expected complete empty non-callable result, got %+v", declRes)
	}
}

func TestReachScopeIsolationInvalidationAndSharedPreparation(t *testing.T) {
	root1 := t.TempDir()
	root2 := t.TempDir()
	sameBytes := "package p\nfunc Caller() { Ping() }\n"
	writeTestFile(t, root1, "same.go", sameBytes)
	writeTestFile(t, root2, "same.go", sameBytes)

	cat := sourcecatalog.New()
	var parseCount atomic.Int64
	countingAnalyzer := func(ctx context.Context, path string, src []byte) (sourcecatalog.FileCapture, error) {
		parseCount.Add(1)
		return outlineCaptureAnalyzer(ctx, path, src)
	}

	// Two distinct policy scopes with identical paths and bytes cannot share cache visibility.
	m1 := sourcecatalog.CaptureManifest{
		ScopeID: "policy-scope-1", ViewID: "v1", Revision: 1, Enumerated: true,
		Files: []sourcecatalog.PinnedFile{pinDiskFile(t, "r1", root1, "same.go")},
	}
	m2 := sourcecatalog.CaptureManifest{
		ScopeID: "policy-scope-2", ViewID: "v1", Revision: 1, Enumerated: true,
		Files: []sourcecatalog.PinnedFile{pinDiskFile(t, "r2", root2, "same.go")},
	}
	_ = cat.Captures.LookupReach(t.Context(), sourcecatalog.ReachRequest{
		Manifest: m1, Language: "go", TargetNames: []string{"Ping"}, Analyzer: countingAnalyzer,
	})
	_ = cat.Captures.LookupReach(t.Context(), sourcecatalog.ReachRequest{
		Manifest: m2, Language: "go", TargetNames: []string{"Ping"}, Analyzer: countingAnalyzer,
	})
	if parseCount.Load() != 2 {
		t.Fatalf("expected 2 separate parses across distinct policy scopes, got %d", parseCount.Load())
	}

	// Shared preparation: two subscribers share one background build.
	req := sourcecatalog.ReachRequest{
		Manifest: m1, Language: "go", TargetNames: []string{"Ping"}, Analyzer: countingAnalyzer,
	}
	p1 := cat.Captures.StartPreparation(t.Context(), req)
	p2 := cat.Captures.StartPreparation(t.Context(), req)
	if p1 != p2 {
		t.Fatal("expected two subscribers for the same snapshot revision to share one preparation")
	}
	<-p1.Done()
	snap := p1.Snapshot()
	if !snap.Coverage.Complete || snap.DistinctSites != 1 {
		t.Fatalf("shared preparation snapshot = %+v", snap)
	}
	p1.Unsubscribe()
	p2.Unsubscribe()

	// InvalidateRoot forces re-parse after modification/delete.
	cat.InvalidateRoot(root1, "same.go")
	_ = cat.Captures.LookupReach(t.Context(), sourcecatalog.ReachRequest{
		Manifest: m1, Language: "go", TargetNames: []string{"Ping"}, Analyzer: countingAnalyzer,
	})
	if parseCount.Load() != 3 {
		t.Fatalf("expected re-parse after InvalidateRoot, got %d", parseCount.Load())
	}
}

func TestCaptureIndexLargeRepoMeasurements(t *testing.T) {
	root := t.TempDir()
	const fileCount = 240
	files := make([]sourcecatalog.PinnedFile, 0, fileCount)
	for i := 0; i < fileCount; i++ {
		rel := fmt.Sprintf("pkg%02d/file_%03d.go", i%12, i)
		var content string
		if i%20 == 0 {
			content = fmt.Sprintf("package pkg%02d\n\nfunc Caller%d() {\n\tTargetDispatch(%d)\n}\n", i%12, i, i)
		} else {
			content = fmt.Sprintf("package pkg%02d\n\nfunc Helper%d(v int) int {\n\treturn v + %d\n}\n", i%12, i, i)
		}
		writeTestFile(t, root, rel, content)
		files = append(files, pinDiskFile(t, "r1", root, rel))
	}

	cat := sourcecatalog.New()
	manifest := sourcecatalog.CaptureManifest{
		ScopeID: "bench-scope", ViewID: "v1", Revision: 1, Enumerated: true, Files: files,
	}

	// Cold run without prefilter.
	coldStart := time.Now()
	coldRes := cat.Captures.LookupReach(t.Context(), sourcecatalog.ReachRequest{
		Manifest: manifest, Language: "go", TargetNames: []string{"TargetDispatch"}, Analyzer: outlineCaptureAnalyzer,
	})
	coldDur := time.Since(coldStart)
	coldStats := cat.Captures.Stats()

	// Warm run hitting capture cache.
	warmStart := time.Now()
	warmRes := cat.Captures.LookupReach(t.Context(), sourcecatalog.ReachRequest{
		Manifest: manifest, Language: "go", TargetNames: []string{"TargetDispatch"}, Analyzer: outlineCaptureAnalyzer,
	})
	warmDur := time.Since(warmStart)
	warmStats := cat.Captures.Stats()

	if !coldRes.Coverage.Complete || !warmRes.Coverage.Complete || coldRes.DistinctFiles != 12 || warmRes.DistinctFiles != 12 {
		t.Fatalf("unexpected large repo result: cold=%+v warm=%+v", coldRes.Coverage, warmRes.Coverage)
	}
	if warmStats.Parses != coldStats.Parses {
		t.Fatalf("warm run triggered extra parses: cold=%d warm=%d", coldStats.Parses, warmStats.Parses)
	}
	t.Logf("CT03_BENCH files=%d cold=%s warm=%s parses=%d cache_entries=%d retained_bytes=%d hits=%d",
		fileCount, coldDur, warmDur, warmStats.Parses, warmStats.Entries, warmStats.Bytes, warmStats.Hits)
}
