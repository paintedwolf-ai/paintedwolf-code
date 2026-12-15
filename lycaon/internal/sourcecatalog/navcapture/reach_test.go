package navcapture_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/fspath"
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
		select {
		case <-sub.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("preparation timed out")
		}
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
	cat.Captures.InvalidateScope(manifest.ScopeID)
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
	select {
	case <-enteredC:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for blocked final file c.go")
	}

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

func TestInvalidateScopeFencesBlockedParseAndPreservesOtherScopes(t *testing.T) {
	rootRevoked := t.TempDir()
	rootAlive := t.TempDir()
	writeTestFile(t, rootRevoked, "rev.go", "package p\nfunc F() { SecretCall() }\n")
	writeTestFile(t, rootAlive, "ok.go", "package p\nfunc G() { AliveCall() }\n")

	cat := sourcecatalog.New()
	enteredBlocked := make(chan struct{})
	releaseBlocked := make(chan struct{})

	// Analyzer that ignores ctx on rev.go to simulate an in-flight parse that
	// finishes *after* InvalidateScope has already returned.
	blockingAnalyzer := func(ctx context.Context, path string, src []byte) (navcapture.FileCapture, error) {
		if path == "rev.go" {
			close(enteredBlocked)
			<-releaseBlocked
			return outlineCaptureAnalyzer(context.Background(), path, src)
		}
		return outlineCaptureAnalyzer(ctx, path, src)
	}

	revManifest := navcapture.CaptureManifest{
		ScopeID: "scope-revoked", ViewID: "v1", Revision: 1, Enumerated: true,
		Files: []navcapture.PinnedFile{pinDiskFile(t, "r-rev", rootRevoked, "rev.go")},
	}
	aliveManifest := navcapture.CaptureManifest{
		ScopeID: "scope-alive", ViewID: "v1", Revision: 1, Enumerated: true,
		Files: []navcapture.PinnedFile{pinDiskFile(t, "r-ok", rootAlive, "ok.go")},
	}

	revPrep := cat.Captures.StartPreparation(t.Context(), navcapture.ReachRequest{
		Manifest: revManifest, Language: "go", TargetNames: []string{"SecretCall"}, Analyzer: blockingAnalyzer,
	})
	defer revPrep.Unsubscribe()

	alivePrep := cat.Captures.StartPreparation(t.Context(), navcapture.ReachRequest{
		Manifest: aliveManifest, Language: "go", TargetNames: []string{"AliveCall"}, Analyzer: blockingAnalyzer,
	})
	defer alivePrep.Unsubscribe()

	// Wait until rev.go is blocked inside the analyzer.
	select {
	case <-enteredBlocked:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for rev.go parse to block")
	}

	// Revoke scope-revoked while its parse is blocked.
	cat.Captures.InvalidateScope("scope-revoked")

	// Release the blocked parse; it MUST NOT repopulate the cache or deliver rows.
	close(releaseBlocked)
	<-revPrep.Done()
	<-alivePrep.Done()

	revSnap := revPrep.Snapshot()
	if revSnap.Coverage.Complete || revSnap.Coverage.PartialReason != "scope_invalidated" || len(revSnap.Rows) != 0 {
		t.Fatalf("revoked scope leaked data after invalidation: %+v", revSnap)
	}

	// Unaffected scope-alive must complete normally.
	aliveSnap := alivePrep.Snapshot()
	if !aliveSnap.Coverage.Complete || aliveSnap.DistinctSites != 1 || aliveSnap.Rows[0].Name != "AliveCall" {
		t.Fatalf("unaffected scope-alive failed: %+v", aliveSnap)
	}

	// Cache must contain ONLY scope-alive's entry (revoked parse did not repopulate).
	if got := cat.Captures.Stats().Entries; got != 1 {
		t.Fatalf("expected 1 cached entry (scope-alive only), got %d", got)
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

func TestLateSubscriberAsyncCatchUpEvictionAndRevocation(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "a.go", "package p\nfunc CallA() { TargetLate() }\n")
	writeTestFile(t, root, "b.go", "package p\nfunc CallB() { TargetOther() }\n")

	// Tiny LRU entry limit (maxEntries=1) guarantees a.go is evicted once b.go is parsed.
	idx := navcapture.NewCaptureIndex(nil, nil, 1, 1<<20)

	var aParses atomic.Int64
	catchupBlocked := make(chan struct{})
	releaseCatchup := make(chan struct{})
	gatedAnalyzer := func(ctx context.Context, path string, src []byte) (navcapture.FileCapture, error) {
		if path == "a.go" {
			if aParses.Add(1) == 2 {
				close(catchupBlocked)
				select {
				case <-releaseCatchup:
				case <-ctx.Done():
					return navcapture.FileCapture{}, ctx.Err()
				}
			}
		}
		return outlineCaptureAnalyzer(ctx, path, src)
	}

	manifest := navcapture.CaptureManifest{
		ScopeID: "late-scope", ViewID: "v1", Revision: 1, Enumerated: true,
		Files: []navcapture.PinnedFile{
			pinDiskFile(t, "r1", root, "a.go"),
			pinDiskFile(t, "r1", root, "b.go"),
		},
	}

	// First subscriber runs the shared build to completion (a.go gets evicted by b.go).
	sub1 := idx.StartPreparation(t.Context(), navcapture.ReachRequest{
		Manifest: manifest, Language: "go", TargetNames: []string{"TargetOther"}, Analyzer: gatedAnalyzer,
	})
	defer sub1.Unsubscribe()
	<-sub1.Done()
	if !sub1.Snapshot().Coverage.Complete {
		t.Fatalf("sub1 expected complete, got %+v", sub1.Snapshot().Coverage)
	}

	// Late subscriber attaches AFTER sub1's build finished; foreground StartPreparation
	// must return immediately without blocking on evicted a.go re-parse.
	start := time.Now()
	subLate := idx.StartPreparation(t.Context(), navcapture.ReachRequest{
		Manifest: manifest, Language: "go", TargetNames: []string{"TargetLate"}, Analyzer: gatedAnalyzer,
	})
	defer subLate.Unsubscribe()
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("StartPreparation blocked foreground call for %s", elapsed)
	}

	select {
	case <-catchupBlocked:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for async catch-up to re-parse evicted a.go")
	}

	// While catch-up is blocked, subLate MUST remain partial even though shared build is finished.
	partialSnap := subLate.Snapshot()
	if partialSnap.Coverage.Complete || partialSnap.Coverage.State != "partial" || partialSnap.Coverage.PendingFiles == 0 {
		t.Fatalf("late subscriber must remain partial during catch-up: %+v", partialSnap.Coverage)
	}

	// Release catch-up and verify truthful transition from partial -> complete.
	close(releaseCatchup)
	<-subLate.Done()
	finalSnap := subLate.Snapshot()
	if !finalSnap.Coverage.Complete || finalSnap.DistinctSites != 1 || finalSnap.Rows[0].Path != "a.go" {
		t.Fatalf("late subscriber final = %+v (rows=%+v), want complete with a.go match", finalSnap.Coverage, finalSnap.Rows)
	}

	// Revocation during blocked late catch-up fences and stops immediately.
	idx2 := navcapture.NewCaptureIndex(nil, nil, 1, 1<<20)
	var aParses2 atomic.Int64
	revBlocked := make(chan struct{})
	revRelease := make(chan struct{})
	revAnalyzer := func(ctx context.Context, path string, src []byte) (navcapture.FileCapture, error) {
		if path == "a.go" && aParses2.Add(1) == 2 {
			close(revBlocked)
			<-revRelease
			return outlineCaptureAnalyzer(context.Background(), path, src)
		}
		return outlineCaptureAnalyzer(ctx, path, src)
	}
	subRev1 := idx2.StartPreparation(t.Context(), navcapture.ReachRequest{
		Manifest: manifest, Language: "go", TargetNames: []string{"TargetOther"}, Analyzer: revAnalyzer,
	})
	defer subRev1.Unsubscribe()
	<-subRev1.Done()

	subRevLate := idx2.StartPreparation(t.Context(), navcapture.ReachRequest{
		Manifest: manifest, Language: "go", TargetNames: []string{"TargetLate"}, Analyzer: revAnalyzer,
	})
	defer subRevLate.Unsubscribe()
	select {
	case <-revBlocked:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for revocable late catch-up")
	}
	idx2.InvalidateScope("late-scope")
	close(revRelease)
	<-subRevLate.Done()
	revSnap := subRevLate.Snapshot()
	if revSnap.Coverage.Complete || revSnap.Coverage.PartialReason != "scope_invalidated" || len(revSnap.Rows) != 0 {
		t.Fatalf("revoked late catch-up leaked data: %+v", revSnap)
	}
}

func TestCaptureIndexLargeRepoMeasurements(t *testing.T) {
	root := t.TempDir()
	const fileCount = 240
	files := make([]navcapture.PinnedFile, 0, fileCount)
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
	manifest := navcapture.CaptureManifest{
		ScopeID: "bench-scope", ViewID: "v1", Revision: 1, Enumerated: true, Files: files,
	}

	// Cold shared preparation (measures active-build + cache retention).
	prepStart := time.Now()
	prep := cat.Captures.StartPreparation(t.Context(), navcapture.ReachRequest{
		Manifest: manifest, Language: "go", TargetNames: []string{"TargetDispatch"}, Analyzer: outlineCaptureAnalyzer,
	})
	<-prep.Done()
	coldPrepDur := time.Since(prepStart)
	coldPrepRes := prep.Snapshot()
	peakPrepStats := cat.Captures.Stats()
	prep.Unsubscribe()
	postReleaseStats := cat.Captures.Stats()

	// Warm lookup hitting capture cache (0 extra parses).
	warmStart := time.Now()
	warmRes := cat.Captures.LookupReach(t.Context(), navcapture.ReachRequest{
		Manifest: manifest, Language: "go", TargetNames: []string{"TargetDispatch"}, Analyzer: outlineCaptureAnalyzer,
	})
	warmDur := time.Since(warmStart)
	warmStats := cat.Captures.Stats()

	if !coldPrepRes.Coverage.Complete || !warmRes.Coverage.Complete || coldPrepRes.DistinctFiles != 12 || warmRes.DistinctFiles != 12 {
		t.Fatalf("unexpected large repo result: cold=%+v warm=%+v", coldPrepRes.Coverage, warmRes.Coverage)
	}
	if warmStats.Parses != peakPrepStats.Parses {
		t.Fatalf("warm run triggered extra parses: cold=%d warm=%d", peakPrepStats.Parses, warmStats.Parses)
	}
	if postReleaseStats.ActiveBuildBytes != 0 {
		t.Fatalf("expected 0 active build bytes after unsubscribe, got %d", postReleaseStats.ActiveBuildBytes)
	}
	t.Logf("CT03_BENCH_SYNTHETIC files=%d cold_prep=%s warm_lookup=%s parses=%d cache_entries=%d high_water_bytes=%d completion_total_bytes=%d completion_cache_bytes=%d completion_active_build_bytes=%d post_release_bytes=%d hits=%d",
		fileCount, coldPrepDur, warmDur, warmStats.Parses, warmStats.Entries,
		warmStats.PeakBytes, peakPrepStats.Bytes, peakPrepStats.CacheBytes, peakPrepStats.ActiveBuildBytes, postReleaseStats.Bytes, warmStats.Hits)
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

type hookErrContext struct {
	context.Context
	onErr func()
}

func (c *hookErrContext) Err() error {
	if c.onErr != nil {
		c.onErr()
	}
	return c.Context.Err()
}

func TestLookupReachBetweenFileInvalidationFencesStaleRequest(t *testing.T) {
	rootRev := t.TempDir()
	rootAlive := t.TempDir()
	writeTestFile(t, rootRev, "a.go", "package p\nfunc F() { TargetA() }\n")
	writeTestFile(t, rootRev, "b.go", "package p\nfunc G() { TargetA() }\n")
	writeTestFile(t, rootAlive, "ok.go", "package p\nfunc H() { AliveCall() }\n")

	cat := sourcecatalog.New()
	var (
		analyzedA   atomic.Bool
		analyzedB   atomic.Bool
		invalidated atomic.Bool
	)
	analyzer := func(ctx context.Context, path string, src []byte) (navcapture.FileCapture, error) {
		capRes, err := outlineCaptureAnalyzer(ctx, path, src)
		if path == "a.go" {
			analyzedA.Store(true)
		}
		if path == "b.go" {
			analyzedB.Store(true)
		}
		return capRes, err
	}

	// Trigger InvalidateScope strictly between file 1 (a.go, already cached
	// with zero active flights) and file 2 (b.go).
	ctxBetween := &hookErrContext{
		Context: t.Context(),
		onErr: func() {
			if analyzedA.Load() && cat.Captures.Stats().Entries == 1 && !invalidated.Swap(true) {
				cat.Captures.InvalidateScope("scope-revoked")
			}
		},
	}

	revManifest := navcapture.CaptureManifest{
		ScopeID: "scope-revoked", ViewID: "v1", Revision: 1, Enumerated: true,
		Files: []navcapture.PinnedFile{
			pinDiskFile(t, "r-rev", rootRev, "a.go"),
			pinDiskFile(t, "r-rev", rootRev, "b.go"),
		},
	}
	revRes := cat.Captures.LookupReach(ctxBetween, navcapture.ReachRequest{
		Manifest: revManifest, Language: "go", TargetNames: []string{"TargetA"}, Analyzer: analyzer,
	})
	if !invalidated.Load() {
		t.Fatal("expected deterministic between-file invalidation hook to fire")
	}
	if revRes.Coverage.Complete || revRes.Coverage.PartialReason != "scope_invalidated" || len(revRes.Rows) != 0 || revRes.DistinctSites != 0 {
		t.Fatalf("stale LookupReach leaked rows or claimed complete after between-file invalidation: %+v", revRes)
	}
	if analyzedB.Load() {
		t.Fatal("stale LookupReach must not parse file 2 after scope invalidation")
	}
	if got := cat.Captures.Stats().Entries; got != 0 {
		t.Fatalf("stale LookupReach must not repopulate fresh cache after invalidation, got %d entries", got)
	}

	// Prefilter-only scan must also honor between-file scope invalidation.
	rootPre := t.TempDir()
	writeTestFile(t, rootPre, "p1.go", "package p\nfunc P1() {}\n")
	writeTestFile(t, rootPre, "p2.go", "package p\nfunc P2() {}\n")
	preFiles := []navcapture.PinnedFile{
		pinDiskFile(t, "r-pre", rootPre, "p1.go"),
		pinDiskFile(t, "r-pre", rootPre, "p2.go"),
	}
	for _, f := range preFiles {
		read := cat.Literals.BeginRead(rootPre, sourcecatalog.Entry{RootID: f.RootID, Path: f.Path, Size: f.Size}, f.Version)
		if read != nil {
			src, err := os.ReadFile(filepath.Join(rootPre, f.Path))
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
	var preErrCalls atomic.Int32
	var preInvalidated atomic.Bool
	ctxPre := &hookErrContext{
		Context: t.Context(),
		onErr: func() {
			if preErrCalls.Add(1) == 2 && !preInvalidated.Swap(true) {
				cat.Captures.InvalidateScope("scope-prefilter")
			}
		},
	}
	preManifest := navcapture.CaptureManifest{
		ScopeID: "scope-prefilter", ViewID: "v1", Revision: 1, Enumerated: true,
		Files: preFiles,
	}
	preRes := cat.Captures.LookupReach(ctxPre, navcapture.ReachRequest{
		Manifest:       preManifest,
		Language:       "go",
		TargetNames:    []string{"AbsentTargetSymbol"},
		AllowPrefilter: true,
		Analyzer:       outlineCaptureAnalyzer,
	})
	if !preInvalidated.Load() {
		t.Fatal("expected prefilter between-file invalidation hook to fire")
	}
	if preRes.Coverage.Complete || preRes.Coverage.PartialReason != "scope_invalidated" {
		t.Fatalf("prefilter-only LookupReach missed scope invalidation fence: %+v", preRes.Coverage)
	}

	// Independent scope must remain unaffected and complete normally.
	aliveManifest := navcapture.CaptureManifest{
		ScopeID: "scope-alive", ViewID: "v1", Revision: 1, Enumerated: true,
		Files: []navcapture.PinnedFile{pinDiskFile(t, "r-ok", rootAlive, "ok.go")},
	}
	aliveRes := cat.Captures.LookupReach(t.Context(), navcapture.ReachRequest{
		Manifest: aliveManifest, Language: "go", TargetNames: []string{"AliveCall"}, Analyzer: outlineCaptureAnalyzer,
	})
	if !aliveRes.Coverage.Complete || aliveRes.DistinctSites != 1 || aliveRes.Rows[0].Name != "AliveCall" {
		t.Fatalf("independent scope-alive failed after scope-revoked invalidation: %+v", aliveRes)
	}
	if got := cat.Captures.Stats().Entries; got != 1 {
		t.Fatalf("expected 1 cached entry (scope-alive only), got %d", got)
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

func TestLookupReachWarmFirstPhase2InvalidationDiscardsResult(t *testing.T) {
	scope := "scope-phase2-inval"
	idx, root, _, warmNames := seedMixedWarmColdFixture(t, scope)
	names := append([]string{"a01.go"}, warmNames...)
	res := idx.LookupReach(t.Context(), navcapture.ReachRequest{
		Manifest:      buildMixedManifest(t, root, scope, true, "", names),
		Language:      "go",
		TargetNames:   []string{"TargetFn"},
		MaxParseFiles: 4,
		Analyzer: func(c context.Context, path string, src []byte) (navcapture.FileCapture, error) {
			idx.InvalidateScope(scope)
			return outlineCaptureAnalyzer(c, path, src)
		},
	})
	if res.Coverage.Complete || res.Coverage.PartialReason != "scope_invalidated" || len(res.Rows) != 0 {
		t.Fatalf("expected invalidated result after Phase 2 scope invalidation, got rows=%d cov=%+v", len(res.Rows), res.Coverage)
	}
}

func TestLookupReachProgressiveReservePreservesWarmRows(t *testing.T) {
	scope := "scope-progressive-reserve"
	idx, root, _, warm := seedMixedWarmColdFixture(t, scope)
	req := navcapture.ReachRequest{
		Manifest: buildMixedManifest(t, root, scope, true, "", append([]string{"a01.go", "a02.go"}, warm...)),
		Language: "go", TargetNames: []string{"TargetFn"}, MaxParseFiles: 4,
		ColdParseReserve: time.Hour, Analyzer: outlineCaptureAnalyzer,
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	before := idx.Stats().Parses
	partial := idx.LookupReach(ctx, req)
	if partial.DistinctFiles != 5 || partial.Coverage.AnalyzedFiles != 5 || partial.Coverage.PendingFiles != 2 || partial.Coverage.SkippedFiles != 0 || partial.Coverage.PartialReason != "indexing" || idx.Stats().Parses != before {
		t.Fatalf("expected only warm rows and both cold files pending: %+v", partial)
	}
	req.ColdParseReserve = 0
	full := idx.LookupReach(ctx, req)
	if !full.Coverage.Complete || full.DistinctFiles != 7 || idx.Stats().Parses-before != 2 {
		t.Fatalf("without progressive deferral both cold files should complete: %+v", full)
	}
}

func TestLateSubscriberReplaysBeforeTailReleasesOnlyIOSlot(t *testing.T) {
	for _, mode := range []string{"analyzer", "read"} {
		for _, cpu := range []int{1, 2} {
			for _, first := range []string{"A", "B"} {
				t.Run(fmt.Sprintf("%s/%s/cpu=%d", mode, first, cpu), func(t *testing.T) {
					root := t.TempDir()
					for _, name := range []string{"a.go", "b.go"} {
						writeTestFile(t, root, name, "package p\nfunc F(){ A(); B() }\n")
					}
					enter, release := make(chan struct{}), make(chan struct{})
					resume := sync.OnceFunc(func() { close(release) })
					defer resume()
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					broker := backgroundwork.New(map[backgroundwork.Resource]backgroundwork.Limits{
						backgroundwork.ResourceCPU: {Total: cpu + 1, InteractiveReserve: 1}, backgroundwork.ResourceIO: {Total: 1},
					})
					idx := navcapture.NewCaptureIndex(nil, broker, 16, 1<<20)
					req := navcapture.ReachRequest{
						Manifest: navcapture.CaptureManifest{ScopeID: "late", ViewID: "v", Revision: 1, Enumerated: true, Files: []navcapture.PinnedFile{
							pinDiskFile(t, "r", root, "a.go"), pinDiskFile(t, "r", root, "b.go"),
						}}, Language: "go", TargetNames: []string{first},
						Analyzer: func(ctx context.Context, path string, src []byte) (navcapture.FileCapture, error) {
							if mode == "analyzer" && path == "b.go" {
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
					if mode == "read" {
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
					select {
					case <-enter:
					case <-time.After(5 * time.Second):
						t.Fatal("tail never started")
					}
					second := "B"
					if first == "B" {
						second = "A"
					}
					req.TargetNames = []string{second}
					late := idx.StartPreparation(ctx, req)
					defer late.Unsubscribe()
					// When all background CPU slots are occupied, interactive work
					// can still enter. The late selector must wait for admission.
					leave, err := broker.Acquire(ctx, backgroundwork.Request{Key: "interactive", Priority: backgroundwork.PriorityInteractive, Resources: []backgroundwork.Resource{backgroundwork.ResourceCPU}})
					testutil.FailErr(t, "interactive reserve", err)
					leave()
					if cpu == 1 && mode == "analyzer" {
						if snap := late.Snapshot(); snap.Coverage.Complete || snap.DistinctSites != 0 {
							t.Fatalf("unadmitted catchup: %+v", snap)
						}
					} else {
						testutil.WaitFor(t, "late selector catches up during blocked tail", func() bool {
							snap := late.Snapshot()
							return snap.DistinctSites == 1 && snap.Rows[0].Name == second && !snap.Coverage.Complete
						})
					}
					resume()
					<-late.Done()
					<-active.Done()
					for sub, want := range map[*navcapture.ReachPreparation]string{active: first, late: second} {
						snap := sub.Snapshot()
						if !snap.Coverage.Complete || snap.DistinctSites != 2 || snap.Rows[0].Name != want || snap.Rows[1].Name != want || snap.Rows[0].Path == snap.Rows[1].Path {
							t.Fatalf("incomplete selection for %s: %+v", want, snap)
						}
					}
					if idx.Stats().Parses != 2 || idx.Stats().BackgroundBuilds != 1 {
						t.Fatalf("lost rows or repeated work: %+v", idx.Stats())
					}
				})
			}
		}
	}
}

func TestPreparationDropsReadBytesAcrossAdmissionFence(t *testing.T) {
	for _, mode := range []string{"cancel", "invalidate", "changed_pin", "over_capacity"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			writeTestFile(t, root, "tail.go", "package p\nfunc F(){ A() }\n")
			broker := backgroundwork.New(map[backgroundwork.Resource]backgroundwork.Limits{backgroundwork.ResourceCPU: {Total: 2, InteractiveReserve: 1}, backgroundwork.ResourceIO: {Total: 1}})
			idx := navcapture.NewCaptureIndex(nil, broker, 16, 1<<20)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			enter, proceed := make(chan struct{}), make(chan struct{})
			file := pinDiskFile(t, "r", root, "tail.go")
			capacity := file.Size + 3019
			if mode == "over_capacity" {
				capacity = 1 << 20 // the manifest already holds part of this budget
			}
			read := file.ReadBytes
			file.ReadBytes = func(ctx context.Context) ([]byte, error) {
				close(enter)
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-proceed:
					data, err := read(ctx)
					return append(make([]byte, 0, capacity), data...), err
				}
			}
			prep := idx.StartPreparation(ctx, navcapture.ReachRequest{Manifest: navcapture.CaptureManifest{ScopeID: "fence", ViewID: "v", Revision: 1, Enumerated: true, Files: []navcapture.PinnedFile{file}}, Language: "go", TargetNames: []string{"A"}, Analyzer: outlineCaptureAnalyzer})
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
			if mode == "over_capacity" {
				release()
			} else {
				testutil.WaitFor(t, "read bytes charged while queued for CPU", func() bool { return idx.Stats().ActiveBuildBytes > before })
				if got := idx.Stats().ActiveBuildBytes - before; got != capacity {
					t.Fatalf("charged %d, want buffer capacity %d for %d file bytes", got, capacity, file.Size)
				}
			}
			acquire(backgroundwork.ResourceIO)()
			switch mode {
			case "cancel":
				prep.Unsubscribe()
			case "invalidate":
				idx.InvalidateScope("fence")
			case "changed_pin":
				writeTestFile(t, root, "tail.go", "package p\n")
				release()
			}
			select {
			case <-ctx.Done():
				t.Fatal("worker still active after fence")
			case <-prep.Done():
			}
			if snap := prep.Snapshot(); snap.DistinctSites != 0 || mode == "changed_pin" && snap.Coverage.SkippedFiles != 1 {
				t.Fatalf("unverified result: %+v", snap)
			}
			if snap := prep.Snapshot(); mode == "over_capacity" && (snap.Coverage.Complete || snap.Coverage.PartialReason != "quota_cap") {
				t.Fatalf("uncharged backing allocation served as complete: %+v", snap)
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
