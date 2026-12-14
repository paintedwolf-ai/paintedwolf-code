package command

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCollectBoundedAreaReadTruncationAndRestrictedPaths(t *testing.T) {
	ctx := context.Background()
	// Warm Go grammar once before timing producer work.
	_ = repomap.TagsFromBytes(ctx, "warm.go", []byte("package warm\nfunc w() {}\n"))

	root := t.TempDir()
	sub := filepath.Join(root, "pkg")
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(sub, 0o755))
	testutil.FailErr(t, "write AGENTS.md", os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("# guide\n"), 0o644))
	// Hidden/secret files must never be disclosed in samples or counts.
	testutil.FailErr(t, "write .env", os.WriteFile(filepath.Join(sub, ".env"), []byte("SECRET=1\n"), 0o600))

	goSrc := []byte("package pkg\n\nfunc Alpha() {}\nfunc Beta() {}\n")
	// Create 260 visible sibling files (>256 cap) to verify bounded ReadDir(257) + truncation flag.
	for i := 0; i < 260; i++ {
		name := fmt.Sprintf("f%03d.go", i)
		testutil.FailErr(t, "write sibling", os.WriteFile(filepath.Join(sub, name), goSrc, 0o644))
	}

	start := time.Now()
	area := collectBoundedAreaRead(ctx, "r1", root, "primary", "pkg", "pkg/f000.go", "rev1", 1, 4, goSrc)
	elapsed := time.Since(start)
	t.Logf("collectBoundedAreaRead (>256 siblings + Go callables) elapsed=%v", elapsed)

	if !area.CountsTruncated {
		t.Fatalf("expected CountsTruncated=true for >256 siblings, got %+v", area)
	}
	if area.DirectFiles > maxAreaDirEntries {
		t.Fatalf("DirectFiles exceeded bound %d: %d", maxAreaDirEntries, area.DirectFiles)
	}
	for _, s := range area.SampleNames {
		if s == ".env" {
			t.Fatalf("restricted hidden file .env leaked into SampleNames: %v", area.SampleNames)
		}
	}
	if len(area.NearestGuides) != 1 || area.NearestGuides[0] != "AGENTS.md" {
		t.Fatalf("NearestGuides = %v, want [AGENTS.md]", area.NearestGuides)
	}
	if area.Language != "go" {
		t.Fatalf("Language = %q, want go", area.Language)
	}
	if len(area.DeclaredCallables) != 2 || area.DeclaredCallables[0] != "Alpha" || area.DeclaredCallables[1] != "Beta" {
		t.Fatalf("DeclaredCallables = %v, want [Alpha Beta]", area.DeclaredCallables)
	}
}

type testAreaManifestProvider struct {
	manifest navcapture.CaptureManifest
}

func (p testAreaManifestProvider) SnapshotManifest(_ context.Context, rootID, viewID string) (navcapture.CaptureManifest, bool) {
	if rootID == "r1" && viewID == "primary" {
		return p.manifest, true
	}
	return navcapture.CaptureManifest{}, false
}

type testDiskReachPublisher struct {
	dir  string
	seq  int
	last string
}

func (p *testDiskReachPublisher) PublishReach(_ context.Context, req sourcenav.ReachPublishRequest) (string, bool) {
	p.seq++
	name := fmt.Sprintf("reach-%d.txt", p.seq)
	full := filepath.Join(p.dir, name)
	if err := os.WriteFile(full, []byte(req.Body), 0o644); err != nil {
		return "", false
	}
	p.last = full
	return "@output/reach/" + name, true
}

func TestProducerToRenderedNoteAndReadableReachOutputWithExternalCallers(t *testing.T) {
	ctx := context.Background()
	_ = repomap.TagsFromBytes(ctx, "warm.go", []byte("package warm\nfunc w() {}\n"))

	root := t.TempDir()
	pkgDir := filepath.Join(root, "pkg")
	callerDir := filepath.Join(root, "caller")
	docsDir := filepath.Join(root, "docs")
	for _, d := range []string{pkgDir, callerDir, docsDir} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(d, 0o755))
	}

	aSrc := []byte("package pkg\n\nfunc Alpha() int {\n\treturn 1\n}\n// pad1\n// pad2\n// pad3\n")
	bSrc := []byte("package pkg\n\nfunc Beta() int {\n\treturn 2\n}\n")
	callerSrc := []byte("package caller\n\nimport \"example.com/pkg\"\n\nfunc Use() int {\n\treturn pkg.Alpha() + pkg.Beta()\n}\n")
	docSrc := []byte("# Architecture Notes\nThis file has no callables.\nLine 3\nLine 4\n")

	testutil.FailErr(t, "write a.go", os.WriteFile(filepath.Join(pkgDir, "a.go"), aSrc, 0o644))
	testutil.FailErr(t, "write b.go", os.WriteFile(filepath.Join(pkgDir, "b.go"), bSrc, 0o644))
	testutil.FailErr(t, "write use.go", os.WriteFile(filepath.Join(callerDir, "use.go"), callerSrc, 0o644))
	testutil.FailErr(t, "write guide.md", os.WriteFile(filepath.Join(docsDir, "guide.md"), docSrc, 0o644))

	// Produce area reads with overlapping windows on pkg/a.go (1..5 and 3..8 => 8 distinct lines, NOT 11)
	// plus a second file pkg/b.go declaring Beta (1..4 => 4 distinct lines, total 12 for pkg).
	// Also produce a competing area docs (1..10 => 10 lines) that would lose to 12 distinct lines
	// and verify non-callable control separately.
	start := time.Now()
	ar1 := collectBoundedAreaRead(ctx, "r1", root, "primary", "pkg", "pkg/a.go", "rev-a", 1, 5, aSrc)
	ar2 := collectBoundedAreaRead(ctx, "r1", root, "primary", "pkg", "pkg/a.go", "rev-a", 3, 8, aSrc)
	ar3 := collectBoundedAreaRead(ctx, "r1", root, "primary", "pkg", "pkg/b.go", "rev-b", 1, 4, bSrc)
	docAR := collectBoundedAreaRead(ctx, "r1", root, "primary", "docs", "docs/guide.md", "rev-doc", 1, 4, docSrc)

	if len(docAR.DeclaredCallables) != 0 {
		t.Fatalf("non-callable control produced DeclaredCallables: %v", docAR.DeclaredCallables)
	}

	captures := navcapture.NewCaptureIndex(navcapture.Config{MaxEntries: 64})
	manifest := navcapture.CaptureManifest{
		ScopeID:    "proj1",
		RootID:     "r1",
		ViewID:     "primary",
		Generation: 1,
		Files: []navcapture.PinnedFile{
			{RootID: "r1", RelPath: "caller/use.go", Language: "go", OverlayBytes: callerSrc},
			{RootID: "r1", RelPath: "pkg/a.go", Language: "go", OverlayBytes: aSrc},
			{RootID: "r1", RelPath: "pkg/b.go", Language: "go", OverlayBytes: bSrc},
		},
	}
	outDir := t.TempDir()
	pub := &testDiskReachPublisher{dir: outDir}
	svc := sourcenav.NewService(sourcenav.ServiceConfig{
		Captures:  captures,
		Manifests: testAreaManifestProvider{manifest: manifest},
		Publisher: pub,
	})

	// 1. Overlapping windows + later declaration merge => note + readable reach file containing Alpha and Beta.
	cand, ok := svc.Prepare(ctx, sourcenav.EvaluateInput{
		SessionID:        "sess-1",
		ProjectID:        "proj1",
		SessionOutputDir: outDir,
		TurnID:           "turn-1",
		CallerID:         "coordinator",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-1",
			TurnID:       "turn-1",
			CallerID:     "coordinator",
			AreaReads:    []guidance.SourceNavAreaRead{ar1, ar2, ar3},
		},
	})
	elapsed := time.Since(start)
	t.Logf("producer + Prepare (area reach) elapsed=%v", elapsed)
	if !ok {
		t.Fatalf("expected SOURCE_AREA_CONTEXT candidate")
	}
	if cand.Note.Policy != sourcenav.PolicyAreaContext {
		t.Fatalf("policy = %q, want %q", cand.Note.Policy, sourcenav.PolicyAreaContext)
	}
	if cand.Note.DistinctFiles != 1 || cand.Note.DistinctSites != 2 || !cand.Note.CoverageComplete {
		t.Fatalf("unexpected reach counts: files=%d sites=%d complete=%v summary=%q",
			cand.Note.DistinctFiles, cand.Note.DistinctSites, cand.Note.CoverageComplete, cand.Note.Summary)
	}
	if !strings.HasPrefix(cand.Note.Pointer, "@output/reach/") {
		t.Fatalf("expected @output/reach/ pointer, got %q", cand.Note.Pointer)
	}
	bodyBytes, err := os.ReadFile(pub.last)
	testutil.FailErr(t, "read published reach output", err)
	body := string(bodyBytes)
	if !strings.Contains(body, "caller/use.go") || !strings.Contains(body, "Alpha") || !strings.Contains(body, "Beta") {
		t.Fatalf("published reach output missing expected caller or merged declarations:\n%s", body)
	}

	// Simulate disabled/suppressed policy: settle(delivered=false) must NOT claim the area,
	// leaving it available for a subsequent enabled delivery.
	svc.Settle(cand, false, true)
	cand2, ok2 := svc.Prepare(ctx, sourcenav.EvaluateInput{
		SessionID:        "sess-1",
		ProjectID:        "proj1",
		SessionOutputDir: outDir,
		TurnID:           "turn-2",
		CallerID:         "coordinator",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-2",
			TurnID:       "turn-2",
			CallerID:     "coordinator",
			AreaReads:    []guidance.SourceNavAreaRead{ar1, ar3},
		},
	})
	if !ok2 {
		t.Fatalf("expected area to remain available after suppressed delivery")
	}
	svc.Settle(cand2, true, true)

	// 2. Non-callable control (docs/guide.md) produces area note with zero external call reach and no pointer.
	docCand, okDoc := svc.Prepare(ctx, sourcenav.EvaluateInput{
		SessionID:        "sess-1",
		ProjectID:        "proj1",
		SessionOutputDir: outDir,
		TurnID:           "turn-3",
		CallerID:         "coordinator",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-3",
			TurnID:       "turn-3",
			CallerID:     "coordinator",
			AreaReads:    []guidance.SourceNavAreaRead{docAR},
		},
	})
	if !okDoc {
		t.Fatalf("expected area note for non-callable control")
	}
	if docCand.Note.DistinctFiles != 0 || docCand.Note.DistinctSites != 0 || docCand.Note.Pointer != "" {
		t.Fatalf("non-callable control should not publish reach: %+v", docCand.Note)
	}
	svc.Settle(docCand, true, true)
}
