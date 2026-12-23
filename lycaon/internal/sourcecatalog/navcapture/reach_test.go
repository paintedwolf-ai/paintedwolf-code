package navcapture_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
	"github.com/lycaon/lycaon/internal/testutil"
)

func outlineCaptureAnalyzer(ctx context.Context, path string, src []byte) (navcapture.FileCapture, error) {
	res := fileoutline.AnalyzeText(ctx, path, src)
	if ctx.Err() != nil {
		return navcapture.FileCapture{}, ctx.Err()
	}
	fc := navcapture.FileCapture{
		Language: res.Language,
		Gaps:     res.EmbeddedGaps,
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
	if res.Language == "html" || res.Language == "vue" {
		res.Definitions = nil
		for _, c := range res.Callables {
			fc.Definitions = append(fc.Definitions, navcapture.CaptureDefinition{
				Kind: c.Kind, Name: c.Name, NameLine: c.NameLine, FirstLine: c.FirstLine,
				LastLine: c.LastLine, StartByte: c.StartByte, EndByte: c.EndByte,
			})
		}
	}
	for _, d := range res.Definitions {
		fc.Definitions = append(fc.Definitions, navcapture.CaptureDefinition{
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
		fc.Calls = append(fc.Calls, navcapture.CaptureCall{
			Name:      c.Name,
			Line:      c.Line,
			StartByte: c.StartByte,
			EndByte:   c.EndByte,
		})
	}
	return fc, nil
}

func pinDiskFile(t *testing.T, rootID, rootPath, rel string) navcapture.PinnedFile {
	t.Helper()
	full := filepath.Join(rootPath, filepath.FromSlash(rel))
	info, err := os.Stat(full)
	testutil.FailErr(t, "stat pinned file", err)
	obs := fspath.ObserveFile(info)
	return navcapture.PinnedFile{
		RootID:   rootID,
		RootPath: rootPath,
		Path:     rel,
		Size:     obs.Size,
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
	manifest := navcapture.CaptureManifest{
		ScopeID:    "scope-a",
		ViewID:     "view-1",
		Revision:   1,
		Enumerated: true,
		Files: []navcapture.PinnedFile{
			pinDiskFile(t, "r1", root, "src/lib.ts"),
			pinDiskFile(t, "r1", root, "src/app.tsx"),
			pinDiskFile(t, "r1", root, "src/call_only.js"),
			pinDiskFile(t, "r1", root, "src/other.ts"),
			pinDiskFile(t, "r1", root, "py/other.py"),
		},
	}

	// Search JS/TS/TSX family for calls named "render", excluding src/lib.ts.
	res := cat.Captures.LookupReach(t.Context(), navcapture.ReachRequest{
		Manifest:      manifest,
		Language:      "typescript",
		TargetNames:   []string{"render"},
		Role:          navcapture.ReachRoleCall,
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

	// Each bounded subscriber carries only its own excluded declarations.
	req := navcapture.ReachRequest{
		Manifest: manifest, Language: "typescript", TargetNames: []string{"render"},
		ExcludeRootID: "r1", ExcludePath: "src/lib.ts", Analyzer: outlineCaptureAnalyzer,
		ExcludedDeclarations: map[string]int{"render": 1, "unrelated": 5},
	}
	present := cat.Captures.StartPreparation(t.Context(), req)
	defer present.Unsubscribe()
	delete(req.ExcludedDeclarations, "render")
	removed := cat.Captures.StartPreparation(t.Context(), req)
	defer removed.Unsubscribe()
	for sub, want := range map[*navcapture.ReachPreparation]int{present: 2, removed: 1} {
		testutil.AwaitClosed(t, "preparation", sub.Done())
		got := sub.Snapshot()
		if !got.Coverage.Complete || got.DistinctSites != 2 || got.Ambiguity.VisibleDeclarations["render"] != want || got.Ambiguity.Ambiguous != (want > 1) || len(got.Ambiguity.VisibleDeclarations) != 1 {
			t.Fatalf("excluded declarations crossed subscriber boundary (want %d): %+v", want, got)
		}
	}

	// Same-name ambiguity: include src/lib.ts as well so both render declarations are visible.
	resAll := cat.Captures.LookupReach(t.Context(), navcapture.ReachRequest{
		Manifest:    manifest,
		Language:    "typescript",
		TargetNames: []string{"render"},
		Role:        navcapture.ReachRoleCall,
		Analyzer:    outlineCaptureAnalyzer,
	})
	if !resAll.Ambiguity.Ambiguous || resAll.Ambiguity.VisibleDeclarations["render"] != 2 {
		t.Fatalf("expected ambiguous render with 2 visible declarations, got %+v", resAll.Ambiguity)
	}
	if resAll.Ambiguity.MatchCriterion != "same_name_call_sites_across_possible_declarations" {
		t.Fatalf("match criterion = %q", resAll.Ambiguity.MatchCriterion)
	}

	// Pinned overlay version: later disk edit never leaks into pinned overlay snapshot.
	overlayManifest := navcapture.CaptureManifest{
		ScopeID:    "scope-a",
		ViewID:     "view-overlay",
		Revision:   2,
		Enumerated: true,
		Files: []navcapture.PinnedFile{
			{
				RootID:       "r1",
				RootPath:     root,
				Path:         "src/call_only.js",
				OverlayBytes: []byte("pinnedOnly(1);\n"),
			},
		},
	}
	writeTestFile(t, root, "src/call_only.js", "diskChanged(99);\n")
	overlayRes := cat.Captures.LookupReach(t.Context(), navcapture.ReachRequest{
		Manifest:    overlayManifest,
		Language:    "javascript",
		TargetNames: []string{"pinnedOnly"},
		Role:        navcapture.ReachRoleCall,
		Analyzer:    outlineCaptureAnalyzer,
	})
	if overlayRes.DistinctSites != 1 || overlayRes.Rows[0].Name != "pinnedOnly" {
		t.Fatalf("overlay snapshot failed to preserve pinned bytes: %+v", overlayRes)
	}
}

// Code embedded in a page is reached like any other file of its family. A
// script reach cannot read leaves the answer incomplete and says where, while
// a style or data region hides no call.
func TestReachCarriesEmbeddedCodeAndItsGaps(t *testing.T) {
	for _, host := range []string{"page.html", "page.vue"} {
		for _, tc := range []struct {
			region string
			reason repomap.EmbedGapReason
		}{
			{`<style lang="scss">$a: 1;</style>`, ""},
			{`<script type="application/json">{"render": 1}</script>`, ""},
			{`<script lang="coffee">render 1</script>`, repomap.EmbedUnsupported},
			{`<script>render(1); function (</script>`, repomap.EmbedMalformed},
		} {
			t.Run(host+"/"+tc.region, func(t *testing.T) {
				root := t.TempDir()
				writeTestFile(t, root, "lib.js", "export function render(x) { return x }\n")
				writeTestFile(t, root, host, "<script>function show() { render(1) }</script>\n"+tc.region+"\n")
				cat := sourcecatalog.New()
				req := navcapture.ReachRequest{
					Manifest: navcapture.CaptureManifest{
						ScopeID: "s", ViewID: "v", Revision: 1, Enumerated: true,
						Files: []navcapture.PinnedFile{pinDiskFile(t, "r", root, "lib.js"), pinDiskFile(t, "r", root, host)},
					},
					Language: "javascript", TargetNames: []string{"render"}, Role: navcapture.ReachRoleCall,
					Analyzer: outlineCaptureAnalyzer,
				}
				prepared := cat.Captures.StartPreparation(t.Context(), req)
				defer prepared.Unsubscribe()
				<-prepared.Done()
				for mode, res := range map[string]navcapture.ReachResult{
					"lookup": cat.Captures.LookupReach(t.Context(), req), "preparation": prepared.Snapshot(),
				} {
					if !slices.ContainsFunc(res.Rows, func(r navcapture.ReachRow) bool { return r.Path == host && r.Line == 1 }) {
						t.Errorf("%s: rows = %+v, want the embedded call", mode, res.Rows)
					}
					if res.Coverage.EligibleFiles != 2 || res.Coverage.Complete != (tc.reason == "") {
						t.Errorf("%s: coverage = %+v", mode, res.Coverage)
					}
					if tc.reason == "" && len(res.Gaps) == 0 {
						continue
					}
					if len(res.Gaps) != 1 || res.Gaps[0].Path != host || res.Gaps[0].Reason != tc.reason || res.Gaps[0].FirstLine != 2 {
						t.Errorf("%s: gaps = %+v, want one %q at line 2", mode, res.Gaps, tc.reason)
					}
				}
			})
		}
	}
}

func TestReachPrefilterAndCoverageAccounting(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "a.go", "package p\nfunc Target() {}\n")
	writeTestFile(t, root, "b.go", "package p\nfunc Caller() { Target() }\n")
	writeTestFile(t, root, "c.go", "package p\nfunc Unrelated() { other() }\n")

	cat := sourcecatalog.New()
	files := []navcapture.PinnedFile{
		pinDiskFile(t, "r1", root, "a.go"),
		pinDiskFile(t, "r1", root, "b.go"),
		pinDiskFile(t, "r1", root, "c.go"),
	}
	// Populate LiteralSearch blooms for exact pinned versions.
	for _, f := range files {
		read := cat.Literals.BeginRead(root, sourcecatalog.Entry{RootID: f.RootID, Path: f.Path, Size: f.Size}, f.Version)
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

	manifest := navcapture.CaptureManifest{
		ScopeID: "scope-prefilter", ViewID: "v1", Revision: 1, Enumerated: true, Files: files,
	}
	res := cat.Captures.LookupReach(t.Context(), navcapture.ReachRequest{
		Manifest:       manifest,
		Language:       "go",
		TargetNames:    []string{"Target"},
		Role:           navcapture.ReachRoleCall,
		AllowPrefilter: true,
		Analyzer:       outlineCaptureAnalyzer,
	})
	if !res.Coverage.Complete || res.Coverage.PrefilterDischarged != 1 {
		t.Fatalf("expected 1 prefilter discharge (c.go) and complete coverage, got %+v", res.Coverage)
	}
	if res.DistinctFiles != 1 || res.Rows[0].Path != "b.go" {
		t.Fatalf("expected match in b.go only, got %+v", res.Rows)
	}

	// Bounded MaxParseFiles on cold captures cannot establish complete coverage (splits pending vs skipped).
	cat.Captures.InvalidateRoot(root)
	partialRes := cat.Captures.LookupReach(t.Context(), navcapture.ReachRequest{
		Manifest:      manifest,
		Language:      "go",
		TargetNames:   []string{"Target"},
		Role:          navcapture.ReachRoleCall,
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
	unenumRes := cat.Captures.LookupReach(t.Context(), navcapture.ReachRequest{
		Manifest:    unenumManifest,
		Language:    "go",
		TargetNames: []string{"Target"},
		Role:        navcapture.ReachRoleCall,
		Analyzer:    outlineCaptureAnalyzer,
	})
	if unenumRes.Coverage.Complete || unenumRes.Coverage.PartialReason != "root_boundary" {
		t.Fatalf("expected partial root_boundary, got %+v", unenumRes.Coverage)
	}

	// Declarative non-callable grammar produces 0 call rows by definition.
	declRes := cat.Captures.LookupReach(t.Context(), navcapture.ReachRequest{
		Manifest:    manifest,
		Language:    "json",
		TargetNames: []string{"host"},
		Role:        navcapture.ReachRoleCall,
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
	countingAnalyzer := func(ctx context.Context, path string, src []byte) (navcapture.FileCapture, error) {
		parseCount.Add(1)
		return outlineCaptureAnalyzer(ctx, path, src)
	}

	// Two distinct policy scopes with identical paths and bytes cannot share cache visibility.
	m1 := navcapture.CaptureManifest{
		ScopeID: "policy-scope-1", ViewID: "v1", Revision: 1, Enumerated: true,
		Files: []navcapture.PinnedFile{pinDiskFile(t, "r1", root1, "same.go")},
	}
	m2 := navcapture.CaptureManifest{
		ScopeID: "policy-scope-2", ViewID: "v1", Revision: 1, Enumerated: true,
		Files: []navcapture.PinnedFile{pinDiskFile(t, "r2", root2, "same.go")},
	}
	_ = cat.Captures.LookupReach(t.Context(), navcapture.ReachRequest{
		Manifest: m1, Language: "go", TargetNames: []string{"Ping"}, Analyzer: countingAnalyzer,
	})
	_ = cat.Captures.LookupReach(t.Context(), navcapture.ReachRequest{
		Manifest: m2, Language: "go", TargetNames: []string{"Ping"}, Analyzer: countingAnalyzer,
	})
	if parseCount.Load() != 2 {
		t.Fatalf("expected 2 separate parses across distinct policy scopes, got %d", parseCount.Load())
	}

	// Shared preparation: two subscribers share one background snapshot build.
	req := navcapture.ReachRequest{
		Manifest: m1, Language: "go", TargetNames: []string{"Ping"}, Analyzer: countingAnalyzer,
	}
	buildsBefore := cat.Captures.Stats().BackgroundBuilds
	p1 := cat.Captures.StartPreparation(t.Context(), req)
	p2 := cat.Captures.StartPreparation(t.Context(), req)
	<-p1.Done()
	<-p2.Done()
	if got := cat.Captures.Stats().BackgroundBuilds - buildsBefore; got != 1 {
		t.Fatalf("expected 1 shared background build for two subscribers, got %d", got)
	}
	snap := p1.Snapshot()
	if !snap.Coverage.Complete || snap.DistinctSites != 1 {
		t.Fatalf("shared preparation snapshot = %+v", snap)
	}
	p1.Unsubscribe()
	p2.Unsubscribe()

	// InvalidateRoot forces re-parse after modification/delete.
	cat.InvalidateRoot(root1, "same.go")
	_ = cat.Captures.LookupReach(t.Context(), navcapture.ReachRequest{
		Manifest: m1, Language: "go", TargetNames: []string{"Ping"}, Analyzer: countingAnalyzer,
	})
	if parseCount.Load() != 3 {
		t.Fatalf("expected re-parse after InvalidateRoot, got %d", parseCount.Load())
	}
}

func TestSharedPreparationProgressiveGenerationsDifferentTargets(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "a.go", "package p\nfunc CallA() { Alpha() }\n")
	writeTestFile(t, root, "b.go", "package p\nfunc CallB() { Beta() }\n")
	writeTestFile(t, root, "c.go", "package p\nfunc CallC() { Alpha(); Beta() }\n")

	cat := sourcecatalog.New()
	enteredC := make(chan struct{})
	releaseC := make(chan struct{})
	var parseCount atomic.Int64

	gatedAnalyzer := func(ctx context.Context, path string, src []byte) (navcapture.FileCapture, error) {
		if path == "c.go" {
			close(enteredC)
			select {
			case <-releaseC:
			case <-ctx.Done():
				return navcapture.FileCapture{}, ctx.Err()
			}
		}
		parseCount.Add(1)
		return outlineCaptureAnalyzer(ctx, path, src)
	}

	// Pin files (with overlay bytes on a.go to verify pinned identity across later edits).
	fileA := pinDiskFile(t, "r1", root, "a.go")
	fileA.OverlayBytes = []byte("package p\nfunc CallA() { Alpha() }\n")
	manifest := navcapture.CaptureManifest{
		ScopeID:    "prog-scope",
		ViewID:     "prog-view",
		Revision:   7,
		Enumerated: true,
		Files: []navcapture.PinnedFile{
			fileA,
			pinDiskFile(t, "r1", root, "b.go"),
			pinDiskFile(t, "r1", root, "c.go"),
		},
	}

	// Two different target sets on the same cold view share ONE snapshot build.
	prepAlpha := cat.Captures.StartPreparation(t.Context(), navcapture.ReachRequest{
		Manifest: manifest, Language: "go", TargetNames: []string{"Alpha"}, Analyzer: gatedAnalyzer,
	})
	defer prepAlpha.Unsubscribe()
	prepBeta := cat.Captures.StartPreparation(t.Context(), navcapture.ReachRequest{
		Manifest: manifest, Language: "go", TargetNames: []string{"Beta"}, Analyzer: gatedAnalyzer,
	})
	defer prepBeta.Unsubscribe()

	// Wait until c.go starts parsing — a.go and b.go have already published intermediate generations.
	testutil.AwaitClosed(t, "final file c.go enters analyzer", enteredC)

	// Mutate a.go on disk while build is in progress; pinned overlay identity must hold.
	writeTestFile(t, root, "a.go", "package p\nfunc CallA() { DiskMutated() }\n")

	alphaPartial := prepAlpha.Snapshot()
	betaPartial := prepBeta.Snapshot()
	if alphaPartial.Coverage.Complete || alphaPartial.Coverage.State != "partial" || alphaPartial.Coverage.AnalyzedFiles != 2 || alphaPartial.Coverage.PendingFiles != 1 {
		t.Fatalf("alpha partial generation = %+v, want partial analyzed=2 pending=1", alphaPartial.Coverage)
	}
	if alphaPartial.DistinctSites != 1 || alphaPartial.Rows[0].Path != "a.go" || alphaPartial.Rows[0].Name != "Alpha" {
		t.Fatalf("alpha partial rows = %+v, want nonempty partial match in a.go", alphaPartial.Rows)
	}
	if betaPartial.Coverage.Complete || betaPartial.Coverage.AnalyzedFiles != 2 || betaPartial.Coverage.PendingFiles != 1 {
		t.Fatalf("beta partial generation = %+v, want partial analyzed=2 pending=1", betaPartial.Coverage)
	}
	if betaPartial.DistinctSites != 1 || betaPartial.Rows[0].Path != "b.go" || betaPartial.Rows[0].Name != "Beta" {
		t.Fatalf("beta partial rows = %+v, want nonempty partial match in b.go", betaPartial.Rows)
	}

	// Release blocked final file and wait for completion.
	close(releaseC)
	<-prepAlpha.Done()
	<-prepBeta.Done()

	alphaFinal := prepAlpha.Snapshot()
	betaFinal := prepBeta.Snapshot()
	if !alphaFinal.Coverage.Complete || alphaFinal.Coverage.PendingFiles != 0 || alphaFinal.DistinctSites != 2 {
		t.Fatalf("alpha final = %+v (sites=%d), want complete with 2 sites", alphaFinal.Coverage, alphaFinal.DistinctSites)
	}
	if !betaFinal.Coverage.Complete || betaFinal.Coverage.PendingFiles != 0 || betaFinal.DistinctSites != 2 {
		t.Fatalf("beta final = %+v (sites=%d), want complete with 2 sites", betaFinal.Coverage, betaFinal.DistinctSites)
	}
	if got := cat.Captures.Stats().BackgroundBuilds; got != 1 {
		t.Fatalf("expected exactly 1 shared background build across both target sets, got %d", got)
	}
	if parseCount.Load() != 3 {
		t.Fatalf("expected 3 total file parses (zero duplicate work), got %d", parseCount.Load())
	}
}

func TestActiveBuildRetentionBudgetAndRelease(t *testing.T) {
	root := t.TempDir()
	const fileCount = 50
	files := make([]navcapture.PinnedFile, 0, fileCount)
	for i := 0; i < fileCount; i++ {
		rel := fmt.Sprintf("f_%03d.go", i)
		writeTestFile(t, root, rel, fmt.Sprintf("package p\nfunc F%d() { TargetA(); TargetB() }\n", i))
		files = append(files, pinDiskFile(t, "r1", root, rel))
	}

	// Small byte budget: enough for manifest + bounded progress, must never
	// exceed budget, and must report truthful partial status (quota_cap) when exhausted.
	const tightBudget int64 = 12 * 1024
	idx := navcapture.NewCaptureIndex(nil, nil, 64, tightBudget)
	manifest := navcapture.CaptureManifest{
		ScopeID: "budget-scope", ViewID: "v1", Revision: 1, Enumerated: true, Files: files,
	}

	subA := idx.StartPreparation(t.Context(), navcapture.ReachRequest{
		Manifest: manifest, Language: "go", TargetNames: []string{"TargetA"}, Analyzer: outlineCaptureAnalyzer,
	})
	subB := idx.StartPreparation(t.Context(), navcapture.ReachRequest{
		Manifest: manifest, Language: "go", TargetNames: []string{"TargetB"}, Analyzer: outlineCaptureAnalyzer,
	})

	// Observe during build: combined cache + active-build retention must stay <= tightBudget.
	for gen := uint64(0); ; {
		snap, ok := subA.WaitGeneration(t.Context(), gen)
		st := idx.Stats()
		if st.Bytes > tightBudget {
			t.Fatalf("retained bytes %d exceeded budget %d (cache=%d active=%d)", st.Bytes, tightBudget, st.CacheBytes, st.ActiveBuildBytes)
		}
		if !ok || snap.Coverage.Complete || snap.Coverage.PartialReason == "quota_cap" {
			break
		}
		select {
		case <-subA.Done():
			goto doneWait
		default:
		}
		gen = snap.Generation
	}
doneWait:
	<-subA.Done()
	<-subB.Done()

	peakStats := idx.Stats()
	if peakStats.Bytes > tightBudget {
		t.Fatalf("peak retained bytes %d exceeded tight budget %d", peakStats.Bytes, tightBudget)
	}
	if peakStats.ActiveBuildBytes <= 0 {
		t.Fatalf("expected active-build bytes to be accounted during retention, got %+v", peakStats)
	}
	snapA := subA.Snapshot()
	if snapA.Coverage.Complete || snapA.Coverage.PartialReason != "quota_cap" {
		t.Fatalf("expected truthful partial quota_cap on tight budget exhaustion, got %+v", snapA.Coverage)
	}

	// Release both subscriptions and verify active-build retention drops to 0.
	subA.Unsubscribe()
	subB.Unsubscribe()
	afterStats := idx.Stats()
	if afterStats.ActiveBuildBytes != 0 {
		t.Fatalf("expected ActiveBuildBytes == 0 after unsubscribe, got %+v", afterStats)
	}
	if afterStats.Bytes >= peakStats.Bytes {
		t.Fatalf("expected total retained bytes to drop after release: peak=%d after=%d", peakStats.Bytes, afterStats.Bytes)
	}
}

func TestLateSubscriberCatchesUpOnEvictedCaptures(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "a.go", "package p\nfunc CallA() { TargetLate() }\n")
	writeTestFile(t, root, "b.go", "package p\nfunc CallB() { TargetOther() }\n")

	manifest := navcapture.CaptureManifest{
		ScopeID: "late-scope", ViewID: "v1", Revision: 1, Enumerated: true,
		Files: []navcapture.PinnedFile{
			pinDiskFile(t, "r1", root, "a.go"),
			pinDiskFile(t, "r1", root, "b.go"),
		},
	}
	// Keep shared grammar pools outside the scheduling bubble. The index
	// still resolves its pinned bytes, evicts captures and orders reanalysis.
	captures := map[string]navcapture.FileCapture{}
	for _, f := range manifest.Files {
		src, err := f.ReadBytes(t.Context())
		testutil.FailErr(t, "read fixture", err)
		fc, err := outlineCaptureAnalyzer(t.Context(), f.Path, src)
		testutil.FailErr(t, "analyze fixture", err)
		captures[f.Path] = fc
	}
	synctest.Test(t, func(t *testing.T) {
		idx := navcapture.NewCaptureIndex(nil, nil, 1, 1<<20)
		var parses atomic.Int64
		entered, gate := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(gate) })
		start := func(target string) *navcapture.ReachPreparation {
			return idx.StartPreparation(t.Context(), navcapture.ReachRequest{
				Manifest: manifest, Language: "go", TargetNames: []string{target},
				Analyzer: func(_ context.Context, path string, _ []byte) (navcapture.FileCapture, error) {
					if path == "a.go" && parses.Add(1) == 2 {
						close(entered)
						<-gate
					}
					return captures[path], nil
				},
			})
		}
		first := start("TargetOther")
		defer first.Unsubscribe()
		<-first.Done()
		if snap := first.Snapshot(); !snap.Coverage.Complete || idx.Stats().Evictions == 0 {
			t.Fatalf("expected completed build with eviction: %+v stats=%+v", snap.Coverage, idx.Stats())
		}

		// Quiescence proves the foreground call returned while analysis
		// remained blocked. A synchronous implementation cannot satisfy both.
		returned := make(chan *navcapture.ReachPreparation, 1)
		go func() { returned <- start("TargetLate") }()
		defer release()
		synctest.Wait()
		var late *navcapture.ReachPreparation
		select {
		case late = <-returned:
		default:
			release()
			(<-returned).Unsubscribe()
			t.Fatal("foreground waited for evicted capture")
		}
		defer late.Unsubscribe()
		select {
		case <-entered:
		default:
			t.Fatal("late subscriber did not reanalyze evicted capture")
		}
		select {
		case <-late.Done():
			t.Fatal("late subscriber finished before analysis")
		default:
		}
		partial := late.Snapshot()
		if partial.Coverage.Complete || partial.Coverage.State != "partial" || partial.Coverage.PendingFiles == 0 {
			t.Fatalf("missing pending capture: %+v", partial.Coverage)
		}
		release()
		<-late.Done()
		final := late.Snapshot()
		if !final.Coverage.Complete || final.DistinctSites != 1 || len(final.Rows) != 1 || final.Rows[0].Path != "a.go" {
			t.Fatalf("expected completed a.go match: %+v", final)
		}
	})
}

// A finished preparation keeps its parses for the next lookup and nothing else.
func TestFinishedPreparationIsReusedAndHoldsNothing(t *testing.T) {
	root := t.TempDir()
	const fileCount, matches = 240, 12
	files := make([]navcapture.PinnedFile, 0, fileCount)
	for i := range fileCount {
		rel := fmt.Sprintf("pkg%02d/file_%03d.go", i%12, i)
		call := "Other"
		if i%(fileCount/matches) == 0 {
			call = "TargetDispatch"
		}
		writeTestFile(t, root, rel, fmt.Sprintf("package p\n\nfunc Caller%d() {\n\t%s(%d)\n}\n", i, call, i))
		files = append(files, pinDiskFile(t, "r1", root, rel))
	}
	idx := navcapture.NewCaptureIndex(nil, nil, 0, 0)
	req := navcapture.ReachRequest{
		Manifest: navcapture.CaptureManifest{ScopeID: "scope", ViewID: "v1", Revision: 1, Enumerated: true, Files: files},
		Language: "go", TargetNames: []string{"TargetDispatch"}, Analyzer: outlineCaptureAnalyzer,
	}
	prep := idx.StartPreparation(t.Context(), req)
	<-prep.Done()
	cold := prep.Snapshot()
	prep.Unsubscribe()
	if held := idx.Stats().ActiveBuildBytes; held != 0 {
		t.Fatalf("a finished preparation still holds %d bytes", held)
	}
	parses := idx.Stats().Parses
	warm := idx.LookupReach(t.Context(), req)
	if !cold.Coverage.Complete || !warm.Coverage.Complete || cold.DistinctFiles != matches || !slices.Equal(cold.Rows, warm.Rows) {
		t.Fatalf("prepared %+v, looked up %+v", cold.Coverage, warm.Coverage)
	}
	if again := idx.Stats().Parses - parses; again != 0 {
		t.Fatalf("the lookup parsed %d prepared files again", again)
	}
}

func TestEmptyOverlayTruncationAndRestoration(t *testing.T) {
	root := t.TempDir()
	diskSrc := "package p\nfunc F() { Ping() }\n"
	writeTestFile(t, root, "app.go", diskSrc)

	cat := sourcecatalog.New()
	diskFile := pinDiskFile(t, "r1", root, "app.go")

	// Warm disk bloom and capture cache.
	if read := cat.Literals.BeginRead(root, sourcecatalog.Entry{RootID: diskFile.RootID, Path: diskFile.Path, Size: diskFile.Size}, diskFile.Version); read != nil {
		r := read.Wrap(t.Context(), strings.NewReader(diskSrc))
		buf := make([]byte, len(diskSrc)+16)
		for {
			if _, err := r.Read(buf); err != nil {
				break
			}
		}
		read.Commit()
		read.Close()
	}
	warmManifest := navcapture.CaptureManifest{
		ScopeID: "ov-scope", ViewID: "v-disk", Revision: 1, Enumerated: true,
		Files: []navcapture.PinnedFile{diskFile},
	}
	warmRes := cat.Captures.LookupReach(t.Context(), navcapture.ReachRequest{
		Manifest: warmManifest, Language: "go", TargetNames: []string{"Ping"}, AllowPrefilter: true, Analyzer: outlineCaptureAnalyzer,
	})
	if !warmRes.Coverage.Complete || warmRes.DistinctSites != 1 {
		t.Fatalf("warm disk lookup = %+v (sites=%d), want complete with 1 site", warmRes.Coverage, warmRes.DistinctSites)
	}

	// Truncate to empty via non-nil empty OverlayBytes ([]byte{}) while keeping disk Version populated.
	emptyOverlayFile := diskFile
	emptyOverlayFile.OverlayBytes = []byte{}
	emptyManifest := navcapture.CaptureManifest{
		ScopeID: "ov-scope", ViewID: "v-empty", Revision: 2, Enumerated: true,
		Files: []navcapture.PinnedFile{emptyOverlayFile},
	}

	fgEmpty := cat.Captures.LookupReach(t.Context(), navcapture.ReachRequest{
		Manifest: emptyManifest, Language: "go", TargetNames: []string{"Ping"}, AllowPrefilter: true, Analyzer: outlineCaptureAnalyzer,
	})
	if !fgEmpty.Coverage.Complete || fgEmpty.DistinctSites != 0 || fgEmpty.Coverage.PrefilterDischarged != 0 {
		t.Fatalf("foreground empty overlay reused disk state: cov=%+v sites=%d", fgEmpty.Coverage, fgEmpty.DistinctSites)
	}

	bgEmptyPrep := cat.Captures.StartPreparation(t.Context(), navcapture.ReachRequest{
		Manifest: emptyManifest, Language: "go", TargetNames: []string{"Ping"}, Analyzer: outlineCaptureAnalyzer,
	})
	defer bgEmptyPrep.Unsubscribe()
	<-bgEmptyPrep.Done()
	bgEmpty := bgEmptyPrep.Snapshot()
	if !bgEmpty.Coverage.Complete || bgEmpty.DistinctSites != 0 {
		t.Fatalf("background empty overlay reused disk state: cov=%+v sites=%d", bgEmpty.Coverage, bgEmpty.DistinctSites)
	}

	// Restore disk file (OverlayBytes == nil): both foreground and background see Ping() again.
	restoredManifest := navcapture.CaptureManifest{
		ScopeID: "ov-scope", ViewID: "v-restored", Revision: 3, Enumerated: true,
		Files: []navcapture.PinnedFile{diskFile},
	}
	fgRestored := cat.Captures.LookupReach(t.Context(), navcapture.ReachRequest{
		Manifest: restoredManifest, Language: "go", TargetNames: []string{"Ping"}, AllowPrefilter: true, Analyzer: outlineCaptureAnalyzer,
	})
	if !fgRestored.Coverage.Complete || fgRestored.DistinctSites != 1 {
		t.Fatalf("foreground restored = %+v (sites=%d), want 1 site", fgRestored.Coverage, fgRestored.DistinctSites)
	}
	bgRestoredPrep := cat.Captures.StartPreparation(t.Context(), navcapture.ReachRequest{
		Manifest: restoredManifest, Language: "go", TargetNames: []string{"Ping"}, Analyzer: outlineCaptureAnalyzer,
	})
	defer bgRestoredPrep.Unsubscribe()
	<-bgRestoredPrep.Done()
	bgRestored := bgRestoredPrep.Snapshot()
	if !bgRestored.Coverage.Complete || bgRestored.DistinctSites != 1 {
		t.Fatalf("background restored = %+v (sites=%d), want 1 site", bgRestored.Coverage, bgRestored.DistinctSites)
	}
}

func TestAuthoritativePinsMissingAndStaleDigest(t *testing.T) {
	cat := sourcecatalog.New()

	// 1. Missing authoritative pin (no OverlayBytes, no ContentDigest, !Version.Known).
	unpinnedManifest := navcapture.CaptureManifest{
		ScopeID: "pin-scope", ViewID: "v1", Revision: 1, Enumerated: true,
		Files: []navcapture.PinnedFile{
			{
				RootID:   "r1",
				RootPath: t.TempDir(),
				Path:     "unpinned.go",
				Size:     32,
				ReadBytes: func(context.Context) ([]byte, error) {
					return []byte("package p\nfunc F() { Ping() }\n"), nil
				},
			},
		},
	}
	unpinnedRes := cat.Captures.LookupReach(t.Context(), navcapture.ReachRequest{
		Manifest: unpinnedManifest, Language: "go", TargetNames: []string{"Ping"}, Analyzer: outlineCaptureAnalyzer,
	})
	if unpinnedRes.Coverage.Complete || unpinnedRes.Coverage.SkippedFiles != 1 || unpinnedRes.Coverage.PartialReason != "missing_pin" {
		t.Fatalf("unpinned file must report partial missing_pin: %+v", unpinnedRes.Coverage)
	}
	if cat.Captures.Stats().Entries != 0 {
		t.Fatalf("unpinned file must not populate cache, got %d entries", cat.Captures.Stats().Entries)
	}

	// 2. Stale digest with exact same-length changed content.
	oldContent := []byte("package p\nfunc F() { OldCall() }\n")
	newContent := []byte("package p\nfunc F() { NewCall() }\n")
	if len(oldContent) != len(newContent) {
		t.Fatalf("fixture length mismatch: %d vs %d", len(oldContent), len(newContent))
	}
	oldSum := sha256.Sum256(oldContent)
	staleManifest := navcapture.CaptureManifest{
		ScopeID: "pin-scope", ViewID: "v2", Revision: 2, Enumerated: true,
		Files: []navcapture.PinnedFile{
			{
				RootID:        "r1",
				RootPath:      t.TempDir(),
				Path:          "stale.go",
				Size:          int64(len(oldContent)),
				ContentDigest: hex.EncodeToString(oldSum[:]),
				ReadBytes: func(context.Context) ([]byte, error) {
					return newContent, nil
				},
			},
		},
	}
	fgStale := cat.Captures.LookupReach(t.Context(), navcapture.ReachRequest{
		Manifest: staleManifest, Language: "go", TargetNames: []string{"NewCall", "OldCall"}, Analyzer: outlineCaptureAnalyzer,
	})
	if fgStale.Coverage.Complete || fgStale.Coverage.SkippedFiles != 1 || fgStale.Coverage.PartialReason != "stale_pin" || len(fgStale.Rows) != 0 {
		t.Fatalf("foreground stale digest must report partial stale_pin with 0 rows: cov=%+v rows=%+v", fgStale.Coverage, fgStale.Rows)
	}
	if cat.Captures.Stats().Entries != 0 {
		t.Fatalf("stale reader must not populate cache for prior digest, got %d entries", cat.Captures.Stats().Entries)
	}

	bgStalePrep := cat.Captures.StartPreparation(t.Context(), navcapture.ReachRequest{
		Manifest: staleManifest, Language: "go", TargetNames: []string{"NewCall", "OldCall"}, Analyzer: outlineCaptureAnalyzer,
	})
	defer bgStalePrep.Unsubscribe()
	<-bgStalePrep.Done()
	bgStale := bgStalePrep.Snapshot()
	if bgStale.Coverage.Complete || bgStale.Coverage.SkippedFiles != 1 || bgStale.Coverage.PartialReason != "stale_pin" || len(bgStale.Rows) != 0 {
		t.Fatalf("background stale digest must report partial stale_pin with 0 rows: cov=%+v rows=%+v", bgStale.Coverage, bgStale.Rows)
	}
}

func seedMixedWarmColdFixture(t *testing.T, scopeID string) (*navcapture.CaptureIndex, string, []string, []string) {
	t.Helper()
	root := t.TempDir()
	coldNames := []string{"a01.go", "a02.go", "a03.go", "a04.go"}
	warmNames := []string{"z01.go", "z02.go", "z03.go", "z04.go", "z05.go"}
	for _, name := range append(append([]string(nil), coldNames...), warmNames...) {
		writeTestFile(t, root, name, "package p\nfunc f() { TargetFn() }\n")
	}
	idx := navcapture.NewCaptureIndex(nil, nil, 0, 0)
	warmOnly := idx.LookupReach(t.Context(), navcapture.ReachRequest{
		Manifest:    buildMixedManifest(t, root, scopeID, true, "", warmNames),
		Language:    "go",
		TargetNames: []string{"TargetFn"},
		Analyzer:    outlineCaptureAnalyzer,
	})
	if !warmOnly.Coverage.Complete || warmOnly.DistinctFiles != len(warmNames) {
		t.Fatalf("pre-warm failed: complete=%v files=%d", warmOnly.Coverage.Complete, warmOnly.DistinctFiles)
	}
	return idx, root, coldNames, warmNames
}

func buildMixedManifest(t *testing.T, root, scopeID string, enumerated bool, incompleteReason string, names []string) navcapture.CaptureManifest {
	t.Helper()
	files := make([]navcapture.PinnedFile, 0, len(names))
	for _, name := range names {
		files = append(files, pinDiskFile(t, "r1", root, name))
	}
	return navcapture.CaptureManifest{
		ScopeID:          scopeID,
		ViewID:           "v1",
		Revision:         1,
		Enumerated:       enumerated,
		IncompleteReason: incompleteReason,
		Files:            files,
	}
}

func TestLookupReachWarmFirstOverflowCancelPreservesWarmCoverage(t *testing.T) {
	scope := "scope-mixed-overflow"
	idx, root, coldNames, warmNames := seedMixedWarmColdFixture(t, scope)
	allNames := append(append([]string(nil), coldNames...), warmNames...)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var parseCalls atomic.Int32
	controlledAnalyzer := func(c context.Context, path string, src []byte) (navcapture.FileCapture, error) {
		if parseCalls.Add(1) == 2 {
			cancel()
			return navcapture.FileCapture{}, c.Err()
		}
		return outlineCaptureAnalyzer(c, path, src)
	}

	res := idx.LookupReach(ctx, navcapture.ReachRequest{
		Manifest:      buildMixedManifest(t, root, scope, true, "", allNames),
		Language:      "go",
		TargetNames:   []string{"TargetFn"},
		MaxParseFiles: 3, // queues a01..a03; a04 is overflow
		Analyzer:      controlledAnalyzer,
	})
	if res.Coverage.Complete || res.DistinctFiles != 6 || res.Coverage.AnalyzedFiles != 6 {
		t.Fatalf("expected 5 warm + 1 cold = 6 files partial, got distinct=%d cov=%+v", res.DistinctFiles, res.Coverage)
	}
	// a02 (canceled) + a03 (queued) + a04 (overflow) = 3 pending, accounted once each.
	if res.Coverage.PendingFiles != 3 || res.Coverage.EligibleFiles != 9 || res.Coverage.SkippedFiles != 0 {
		t.Fatalf("unexpected accounting: %+v", res.Coverage)
	}
	if gotCalls := parseCalls.Load(); gotCalls != 2 {
		t.Fatalf("expected exactly 2 bounded cold parse attempts, got %d", gotCalls)
	}
	if res.Coverage.PartialReason != "indexing" {
		t.Fatalf("PartialReason = %q, want indexing", res.Coverage.PartialReason)
	}
	wantOrder := []string{"a01.go", "z01.go", "z02.go", "z03.go", "z04.go", "z05.go"}
	if len(res.Rows) != len(wantOrder) {
		t.Fatalf("row count = %d, want %d", len(res.Rows), len(wantOrder))
	}
	for i, want := range wantOrder {
		if res.Rows[i].Path != want {
			t.Fatalf("row[%d].Path = %q, want %q", i, res.Rows[i].Path, want)
		}
	}
}

func TestLookupReachWarmFirstNoOverflowCancelAndIncompletePrecedence(t *testing.T) {
	scope := "scope-mixed-no-overflow"
	idx, root, coldNames, warmNames := seedMixedWarmColdFixture(t, scope)

	names := append([]string{"a01.go", "a02.go"}, warmNames...)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var parseCalls atomic.Int32
	res := idx.LookupReach(ctx, navcapture.ReachRequest{
		Manifest:      buildMixedManifest(t, root, scope, true, "", names),
		Language:      "go",
		TargetNames:   []string{"TargetFn"},
		MaxParseFiles: 4,
		Analyzer: func(c context.Context, _ string, _ []byte) (navcapture.FileCapture, error) {
			parseCalls.Add(1)
			cancel()
			return navcapture.FileCapture{}, c.Err()
		},
	})
	if res.DistinctFiles != 5 || res.Coverage.AnalyzedFiles != 5 || res.Coverage.PendingFiles != 2 || res.Coverage.EligibleFiles != 7 {
		t.Fatalf("unexpected no-overflow cancel accounting: distinct=%d cov=%+v", res.DistinctFiles, res.Coverage)
	}
	if res.Coverage.PartialReason != "canceled" || parseCalls.Load() != 1 {
		t.Fatalf("PartialReason=%q parseCalls=%d, want canceled / 1", res.Coverage.PartialReason, parseCalls.Load())
	}

	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	incRes := idx.LookupReach(ctx2, navcapture.ReachRequest{
		Manifest:      buildMixedManifest(t, root, scope, false, "walking", append(append([]string(nil), coldNames...), warmNames...)),
		Language:      "go",
		TargetNames:   []string{"TargetFn"},
		MaxParseFiles: 2,
		Analyzer: func(c context.Context, _ string, _ []byte) (navcapture.FileCapture, error) {
			cancel2()
			return navcapture.FileCapture{}, c.Err()
		},
	})
	if incRes.Coverage.PartialReason != "walking" || incRes.Coverage.PendingFiles != 0 || incRes.DistinctFiles != 5 {
		t.Fatalf("incomplete manifest precedence failed: distinct=%d cov=%+v", incRes.DistinctFiles, incRes.Coverage)
	}
}

// A capped lookup parses a bounded amount of source in all. What is already
// parsed costs nothing, and what does not fit stays pending.
func TestLookupReachParsesABoundedAmountInAll(t *testing.T) {
	scope := "scope-bounded-bytes"
	const cold = 4
	for fits := range cold + 1 {
		idx, root, coldNames, warm := seedMixedWarmColdFixture(t, scope)
		manifest := buildMixedManifest(t, root, scope, true, "", append(slices.Clone(coldNames), warm...))
		req := navcapture.ReachRequest{
			Manifest: manifest, Language: "go", TargetNames: []string{"TargetFn"}, MaxParseFiles: cold,
			MaxForegroundBytes: int64(fits)*manifest.Files[0].Size + 1, Analyzer: outlineCaptureAnalyzer,
		}
		before := idx.Stats().Parses
		got := idx.LookupReach(t.Context(), req)
		if parsed := idx.Stats().Parses - before; parsed != int64(fits) || got.DistinctFiles != len(warm)+fits || got.Coverage.PendingFiles != cold-fits || got.Coverage.Complete != (fits == cold) {
			t.Fatalf("room for %d files: parsed %d, %d files shown, %+v", fits, parsed, got.DistinctFiles, got.Coverage)
		}
	}
}

func TestLateSubscriberReplaysBeforeTailReleasesOnlyIOSlot(t *testing.T) {
	for _, mode := range []string{"analyzer", "read"} {
		t.Run(mode, func(t *testing.T) { checkBlockedTail(t, mode == "read") })
	}
}

func checkBlockedTail(t *testing.T, read bool) {
	for _, first := range []string{"A", "B"} {
		t.Run(first, func(t *testing.T) {
			root := t.TempDir()
			for _, name := range []string{"a.go", "b.go"} {
				writeTestFile(t, root, name, "package p\nfunc F(){ A(); B() }\n")
			}
			enter, release := make(chan struct{}), make(chan struct{})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			reserve := 0
			if read {
				reserve = 1
			}
			broker := backgroundwork.New(map[backgroundwork.Resource]backgroundwork.Limits{
				backgroundwork.ResourceCPU: {Total: 2, InteractiveReserve: reserve}, backgroundwork.ResourceIO: {Total: 1},
			})
			idx := navcapture.NewCaptureIndex(nil, broker, 16, 1<<20)
			req := navcapture.ReachRequest{
				Manifest: navcapture.CaptureManifest{ScopeID: "late", ViewID: "v", Revision: 1, Enumerated: true, Files: []navcapture.PinnedFile{
					pinDiskFile(t, "r", root, "a.go"), pinDiskFile(t, "r", root, "b.go"),
				}}, Language: "go", TargetNames: []string{first},
				Analyzer: func(ctx context.Context, path string, src []byte) (navcapture.FileCapture, error) {
					if !read && path == "b.go" {
						close(enter)
						select {
						case <-ctx.Done():
							return navcapture.FileCapture{}, ctx.Err()
						case <-release:
						}
					}
					return outlineCaptureAnalyzer(ctx, path, src)
				},
			}
			if read {
				tail := &req.Manifest.Files[1]
				original := tail.ReadBytes
				tail.ReadBytes = func(ctx context.Context) ([]byte, error) {
					close(enter)
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-release:
						return original(ctx)
					}
				}
			}
			active := idx.StartPreparation(ctx, req)
			defer active.Unsubscribe()
			testutil.AwaitClosed(t, "tail enters gated work", enter)
			second := "B"
			if first == "B" {
				second = "A"
			}
			req.TargetNames = []string{second}
			late := idx.StartPreparation(ctx, req)
			defer late.Unsubscribe()
			testutil.WaitFor(t, "late selector catches up during blocked tail", func() bool {
				snap := late.Snapshot()
				return snap.DistinctSites == 1 && snap.Rows[0].Name == second && !snap.Coverage.Complete
			})
			close(release)
			<-late.Done()
			<-active.Done()
			if !active.Snapshot().Coverage.Complete || !late.Snapshot().Coverage.Complete || idx.Stats().Parses != 2 || idx.Stats().BackgroundBuilds != 1 {
				t.Fatalf("lost rows or repeated work: %+v", idx.Stats())
			}
		})
	}
}

func TestPreparationGivesBackReadBytesItCannotUse(t *testing.T) {
	for _, mode := range []string{"cancel", "changed_pin"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			writeTestFile(t, root, "tail.go", "package p\nfunc F(){ A() }\n")
			broker := backgroundwork.New(map[backgroundwork.Resource]backgroundwork.Limits{backgroundwork.ResourceCPU: {Total: 2, InteractiveReserve: 1}, backgroundwork.ResourceIO: {Total: 1}})
			idx := navcapture.NewCaptureIndex(nil, broker, 16, 1<<20)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			enter, proceed := make(chan struct{}), make(chan struct{})
			file := pinDiskFile(t, "r", root, "tail.go")
			read := file.ReadBytes
			file.ReadBytes = func(ctx context.Context) ([]byte, error) {
				close(enter)
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-proceed:
					return read(ctx)
				}
			}
			prep := idx.StartPreparation(ctx, navcapture.ReachRequest{Manifest: navcapture.CaptureManifest{ScopeID: "scope", ViewID: "v", Revision: 1, Enumerated: true, Files: []navcapture.PinnedFile{file}}, Language: "go", TargetNames: []string{"A"}, Analyzer: outlineCaptureAnalyzer})
			defer prep.Unsubscribe()
			select {
			case <-ctx.Done():
				t.Fatal("disk read not started")
			case <-enter:
			}
			acquire := func(resources ...backgroundwork.Resource) func() {
				release, err := broker.Acquire(ctx, backgroundwork.Request{Priority: backgroundwork.PriorityProactive, Resources: resources})
				testutil.FailErr(t, "acquire unused grants", err)
				return release
			}
			release := acquire(backgroundwork.ResourceCPU)
			defer release()
			before := idx.Stats().ActiveBuildBytes
			close(proceed)
			testutil.WaitFor(t, "read bytes charged while queued for CPU", func() bool { return idx.Stats().ActiveBuildBytes >= before+file.Size })
			acquire(backgroundwork.ResourceIO)()
			switch mode {
			case "cancel":
				prep.Unsubscribe()
			case "changed_pin":
				writeTestFile(t, root, "tail.go", "package p\n")
				release()
			}
			select {
			case <-ctx.Done():
				t.Fatal("worker still active")
			case <-prep.Done():
			}
			if snap := prep.Snapshot(); snap.DistinctSites != 0 || mode == "changed_pin" && snap.Coverage.SkippedFiles != 1 {
				t.Fatalf("unverified result: %+v", snap)
			}
			prep.Unsubscribe()
			release()
			acquire(backgroundwork.ResourceCPU, backgroundwork.ResourceIO)()
			if st := idx.Stats(); st.ActiveBuildBytes != 0 || st.Parses != 0 || st.Entries != 0 {
				t.Fatalf("stale capture or retention: %+v", st)
			}
		})
	}
}
