package command

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCollectBoundedAreaReadControlsAndDeliveredRange(t *testing.T) {
	ctx := context.Background()
	// Warm Go grammar once before timing producer work.
	_ = repomap.TagsFromBytes(ctx, "warm.go", []byte("package warm\nfunc w() {}\n"))

	root := t.TempDir()
	outside := t.TempDir()
	sub := filepath.Join(root, "pkg")
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(sub, 0o755))

	// Positive controls: permitted neighbor + regular README.md at root.
	goSrc := []byte("package pkg\n\nfunc Alpha() {\n\tprintln(1)\n}\n\n// gap\n\nfunc Beta() {\n\tprintln(2)\n}\n")
	testutil.FailErr(t, "write target.go", os.WriteFile(filepath.Join(sub, "target.go"), goSrc, 0o644))
	testutil.FailErr(t, "write helper.go", os.WriteFile(filepath.Join(sub, "helper.go"), []byte("package pkg\n"), 0o644))
	testutil.FailErr(t, "write README.md", os.WriteFile(filepath.Join(root, "README.md"), []byte("# root guide\n"), 0o644))

	// Negative controls: denied path, hidden .env, symlinked neighbor, symlinked guide.
	deniedPath := filepath.Join(sub, "secret.go")
	testutil.FailErr(t, "write secret.go", os.WriteFile(deniedPath, []byte("package pkg\n"), 0o600))
	testutil.FailErr(t, "write .env", os.WriteFile(filepath.Join(sub, ".env"), []byte("SECRET=1\n"), 0o600))
	outsideTarget := filepath.Join(outside, "ext.go")
	testutil.FailErr(t, "write outside", os.WriteFile(outsideTarget, []byte("package ext\n"), 0o644))
	testutil.FailErr(t, "symlink neighbor", os.Symlink(outsideTarget, filepath.Join(sub, "link.go")))
	testutil.FailErr(t, "symlink guide", os.Symlink(outsideTarget, filepath.Join(sub, "README.md")))

	allowRead := func(abs string) bool {
		return filepath.Clean(abs) != filepath.Clean(deniedPath)
	}

	// Only lines 1..5 were delivered (contains Alpha, NOT Beta on lines 9..11).
	area := collectBoundedAreaRead(ctx, areaReadInput{
		rootID:            "r1",
		viewRoot:          root,
		viewID:            "primary",
		dirRel:            "pkg",
		fileRel:           "pkg/target.go",
		revision:          "rev1",
		firstLine:         1,
		lastLine:          5,
		captured:          goSrc,
		allowDiskMetadata: true,
		allowRead:         allowRead,
	})

	// Positive controls must be present.
	if area.DirectFiles != 2 || !slices.Contains(area.SampleNames, "helper.go") || !slices.Contains(area.SampleNames, "target.go") {
		t.Fatalf("positive controls missing: DirectFiles=%d SampleNames=%v", area.DirectFiles, area.SampleNames)
	}
	if len(area.NearestGuides) != 1 || area.NearestGuides[0] != "README.md" {
		t.Fatalf("NearestGuides = %v, want [README.md] (symlinked pkg/README.md must be excluded)", area.NearestGuides)
	}

	// Negative controls must be excluded.
	for _, forbidden := range []string{"secret.go", ".env", "link.go", "README.md"} {
		if slices.Contains(area.SampleNames, forbidden) {
			t.Fatalf("forbidden entry %q leaked into SampleNames: %v", forbidden, area.SampleNames)
		}
	}

	// Delivered-range restriction: only Alpha overlaps lines 1..5; Beta (lines 9..11) must NOT be extracted.
	if !slices.Equal(area.DeclaredCallables, []string{"Alpha"}) {
		t.Fatalf("DeclaredCallables = %v, want [Alpha] only for delivered range 1..5", area.DeclaredCallables)
	}

	// Overlay isolation: allowDiskMetadata=false must never mix live disk metadata into an overlay.
	overlayArea := collectBoundedAreaRead(ctx, areaReadInput{
		rootID:            "r1",
		viewRoot:          root,
		viewID:            "overlay-branch",
		dirRel:            "pkg",
		fileRel:           "pkg/target.go",
		revision:          "rev1",
		firstLine:         1,
		lastLine:          5,
		captured:          goSrc,
		allowDiskMetadata: false,
		allowRead:         allowRead,
	})
	if overlayArea.DirectFiles != 0 || overlayArea.DirectDirs != 0 || len(overlayArea.SampleNames) != 0 || len(overlayArea.NearestGuides) != 0 {
		t.Fatalf("overlay mixed live disk metadata: %+v", overlayArea)
	}

	// Expired aggregate deadline must return immediately without work.
	expiredCtx, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	expired := collectBoundedAreaRead(expiredCtx, areaReadInput{
		rootID: "r1", viewRoot: root, viewID: "primary", dirRel: "pkg", fileRel: "pkg/target.go",
		revision: "rev1", firstLine: 1, lastLine: 5, captured: goSrc, allowDiskMetadata: true, allowRead: allowRead,
	})
	if expired.ObservedLines != 0 {
		t.Fatalf("expected empty result on expired aggregate budget, got %+v", expired)
	}
}

func TestCollectBoundedAreaReadTruncationAbove256Siblings(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	sub := filepath.Join(root, "big")
	testutil.FailErr(t, "mkdir big", os.MkdirAll(sub, 0o755))

	goSrc := []byte("package big\nfunc Run() {}\n")
	for i := 0; i < 260; i++ {
		name := fmt.Sprintf("f%03d.go", i)
		testutil.FailErr(t, "write sibling", os.WriteFile(filepath.Join(sub, name), goSrc, 0o644))
	}

	start := time.Now()
	area := collectBoundedAreaRead(ctx, areaReadInput{
		rootID:            "r1",
		viewRoot:          root,
		viewID:            "primary",
		dirRel:            "big",
		fileRel:           "big/f000.go",
		revision:          "rev1",
		firstLine:         1,
		lastLine:          2,
		captured:          goSrc,
		allowDiskMetadata: true,
	})
	t.Logf("collectBoundedAreaRead (>256 siblings) elapsed=%v", time.Since(start))
	if !area.CountsTruncated {
		t.Fatalf("expected CountsTruncated=true for >256 siblings, got %+v", area)
	}
	if area.DirectFiles > maxAreaDirEntries {
		t.Fatalf("DirectFiles exceeded bound %d: %d", maxAreaDirEntries, area.DirectFiles)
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

	start := time.Now()
	ar1 := collectBoundedAreaRead(ctx, areaReadInput{
		rootID: "r1", viewRoot: root, viewID: "primary", dirRel: "pkg", fileRel: "pkg/a.go",
		revision: "rev-a", firstLine: 1, lastLine: 5, captured: aSrc, allowDiskMetadata: true,
	})
	ar2 := collectBoundedAreaRead(ctx, areaReadInput{
		rootID: "r1", viewRoot: root, viewID: "primary", dirRel: "pkg", fileRel: "pkg/a.go",
		revision: "rev-a", firstLine: 3, lastLine: 8, captured: aSrc, allowDiskMetadata: true,
	})
	ar3 := collectBoundedAreaRead(ctx, areaReadInput{
		rootID: "r1", viewRoot: root, viewID: "primary", dirRel: "pkg", fileRel: "pkg/b.go",
		revision: "rev-b", firstLine: 1, lastLine: 4, captured: bSrc, allowDiskMetadata: true,
	})
	docAR := collectBoundedAreaRead(ctx, areaReadInput{
		rootID: "r1", viewRoot: root, viewID: "primary", dirRel: "docs", fileRel: "docs/guide.md",
		revision: "rev-doc", firstLine: 1, lastLine: 4, captured: docSrc, allowDiskMetadata: true,
	})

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

	// Suppressed/disabled policy control: settle(delivered=false) leaves area unclaimed.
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

	// Non-callable control (docs/guide.md) produces area note with zero external call reach and no pointer.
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
