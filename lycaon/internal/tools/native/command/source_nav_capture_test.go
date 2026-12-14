package command

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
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

	// Overlay isolation: allowDiskMetadata=false must never mix live disk metadata into an overlay
	// and must mark CountsKnown=false so rendering omits unknown counts instead of printing 0 files.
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
	if overlayArea.CountsKnown || overlayArea.DirectFiles != 0 || overlayArea.DirectDirs != 0 || len(overlayArea.SampleNames) != 0 || len(overlayArea.NearestGuides) != 0 {
		t.Fatalf("overlay mixed live disk metadata: %+v", overlayArea)
	}

	// Ancestor symlink rejection: a symlinked ancestor directory must never disclose
	// outside neighbors or ancestor guides.
	outsideNested := filepath.Join(outside, "nested", "sub")
	testutil.FailErr(t, "mkdir outside nested", os.MkdirAll(outsideNested, 0o755))
	testutil.FailErr(t, "write outside guide", os.WriteFile(filepath.Join(outside, "nested", "README.md"), []byte("# outside\n"), 0o644))
	testutil.FailErr(t, "write outside file", os.WriteFile(filepath.Join(outsideNested, "leaked.go"), []byte("package sub\n"), 0o644))
	testutil.FailErr(t, "symlink ancestor", os.Symlink(filepath.Join(outside, "nested"), filepath.Join(root, "esc")))
	escArea := collectBoundedAreaRead(ctx, areaReadInput{
		rootID: "r1", viewRoot: root, viewID: "primary", dirRel: "esc/sub", fileRel: "esc/sub/leaked.go",
		revision: "rev-esc", firstLine: 1, lastLine: 1, captured: []byte("package sub\n"), allowDiskMetadata: true, allowRead: allowRead,
	})
	if escArea.CountsKnown || escArea.DirectFiles != 0 || len(escArea.SampleNames) != 0 || len(escArea.NearestGuides) != 0 {
		t.Fatalf("ancestor symlink leaked outside metadata: %+v", escArea)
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

	captures := navcapture.NewCaptureIndex(nil, nil, 64, 0)
	manifest := navcapture.CaptureManifest{
		ScopeID:    "proj1",
		RootID:     "r1",
		ViewID:     "primary",
		Revision:   1,
		Enumerated: true,
		Files: []navcapture.PinnedFile{
			{RootID: "r1", Path: "caller/use.go", OverlayBytes: callerSrc},
			{RootID: "r1", Path: "pkg/a.go", OverlayBytes: aSrc},
			{RootID: "r1", Path: "pkg/b.go", OverlayBytes: bSrc},
		},
	}
	outDir := t.TempDir()
	pub := &testDiskReachPublisher{dir: outDir}
	svc := sourcenav.NewService(captures, testAreaManifestProvider{manifest: manifest}, pub)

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

	// Suppressed/disabled policy control: lines delivered, note suppressed (true, false)
	// must leave the area unclaimed for retry; subsequent real delivery (true, true)
	// must claim the area and deduplicate a third request in the same session.
	svc.Settle(cand, true, false)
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
		t.Fatalf("expected area to remain available after suppressed note delivery")
	}
	svc.Settle(cand2, true, true)
	if dupCand, okDup := svc.Prepare(ctx, sourcenav.EvaluateInput{
		SessionID:        "sess-1",
		ProjectID:        "proj1",
		SessionOutputDir: outDir,
		TurnID:           "turn-2b",
		CallerID:         "coordinator",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-2b",
			TurnID:       "turn-2b",
			CallerID:     "coordinator",
			AreaReads:    []guidance.SourceNavAreaRead{ar1, ar3},
		},
	}); okDup {
		t.Fatalf("expected area to be deduplicated after real delivery, got %+v", dupCand.Note)
	}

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

	// 3. Rendered overlay control: unknown counts (CountsKnown=false) must be omitted
	// from both the note summary and reach header while preserving actual caller evidence.
	overlayAR := collectBoundedAreaRead(ctx, areaReadInput{
		rootID: "r1", viewRoot: root, viewID: "primary", dirRel: "pkg", fileRel: "pkg/a.go",
		revision: "rev-a", firstLine: 1, lastLine: 5, captured: aSrc, allowDiskMetadata: false,
	})
	if overlayAR.CountsKnown {
		t.Fatalf("expected CountsKnown=false when allowDiskMetadata=false")
	}
	ovCand, okOv := svc.Prepare(ctx, sourcenav.EvaluateInput{
		SessionID:        "sess-overlay",
		ProjectID:        "proj1",
		SessionOutputDir: outDir,
		TurnID:           "turn-ov",
		CallerID:         "coordinator",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-ov",
			TurnID:       "turn-ov",
			CallerID:     "coordinator",
			AreaReads:    []guidance.SourceNavAreaRead{overlayAR},
		},
	})
	if !okOv || !ovCand.HasNote() {
		t.Fatalf("expected rendered overlay note with caller evidence, got ok=%v cand=%+v", okOv, ovCand)
	}
	if strings.Contains(ovCand.Note.Summary, "0 files") || strings.Contains(ovCand.Note.Summary, "0 subdirs") {
		t.Fatalf("overlay note rendered unknown counts as zero: %q", ovCand.Note.Summary)
	}
	if ovCand.Note.DistinctFiles != 1 || ovCand.Note.DistinctSites != 1 || !strings.HasPrefix(ovCand.Note.Pointer, "@output/reach/") {
		t.Fatalf("overlay note lost caller evidence: %+v", ovCand.Note)
	}
	ovBodyBytes, err := os.ReadFile(pub.last)
	testutil.FailErr(t, "read overlay reach output", err)
	ovBody := string(ovBodyBytes)
	if strings.Contains(ovBody, "direct_files=0") || !strings.Contains(ovBody, "caller/use.go") {
		t.Fatalf("overlay reach header leaked zero count or missed caller:\n%s", ovBody)
	}
	svc.Settle(ovCand, true, true)
}

func TestRecordSourceNavReadDeliveryPassesPolicyContext(t *testing.T) {
	ctx := context.Background()
	_ = repomap.TagsFromBytes(ctx, "warm.go", []byte("package warm\nfunc w() {}\n"))

	root := t.TempDir()
	sub := filepath.Join(root, "pkg")
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(sub, 0o755))

	src := []byte("package pkg\n\nfunc Alpha() {}\n\nfunc Beta() {}\n")
	targetPath := filepath.Join(sub, "target.go")
	helperPath := filepath.Join(sub, "helper.go")
	secretPath := filepath.Join(sub, "secret.go")
	readmePath := filepath.Join(root, "README.md")
	testutil.FailErr(t, "write target.go", os.WriteFile(targetPath, src, 0o644))
	testutil.FailErr(t, "write helper.go", os.WriteFile(helperPath, []byte("package pkg\n"), 0o644))
	testutil.FailErr(t, "write secret.go", os.WriteFile(secretPath, []byte("package pkg\n"), 0o600))
	testutil.FailErr(t, "write README.md", os.WriteFile(readmePath, []byte("# guide\n"), 0o644))

	policyChecked := false
	policyCtx := tools.WithAgentPolicy(ctx, func(_ context.Context, targets []agentpolicy.Target) error {
		policyChecked = true
		for _, tgt := range targets {
			if filepath.Clean(tgt.Path) == filepath.Clean(secretPath) {
				return errors.New("denied secret path")
			}
		}
		return nil
	})

	sum := sha256.Sum256(src)
	pin := toolcontract.SourcePin{
		SourceID:       "disk:r1/pkg/target.go",
		Revision:       "rev-1",
		Representation: toolcontract.UTF8SourceBytes,
		SHA256:         hex.EncodeToString(sum[:]),
		EndByte:        int64(len(src)),
	}
	delivered := []byte("package pkg\n\nfunc Alpha() {}\n")
	mapping := toolcontract.StreamSourceMapping{
		Source:          pin,
		SourceStartByte: 0,
		SourceEndByte:   int64(len(delivered)),
		OutputStartByte: 0,
		OutputEndByte:   int64(len(delivered)),
	}
	obs, err := evidence.ConfirmDeliveredSource("pkg/target.go", pin, src, delivered, mapping, "resp-1", "del-1")
	testutil.FailErr(t, "confirm delivered source", err)

	out := &tools.ToolInvocationOut{}
	run := &programRun{
		tc: tools.ToolContext{
			Source: tools.InvocationSource{
				Roots:        []projectroot.RootRef{{ID: "r1", Path: root}},
				ActiveRootID: "r1",
			},
			Effects: tools.InvocationEffects{Out: out},
		},
	}

	recordSourceNavReadDelivery(policyCtx, run, pin, src, obs)
	if !policyChecked {
		t.Fatalf("expected recordSourceNavReadDelivery to pass policy context to CheckPathPolicy")
	}
	if len(out.Facts.SourceNav.AreaReads) != 1 {
		t.Fatalf("expected 1 AreaRead, got %d", len(out.Facts.SourceNav.AreaReads))
	}
	ar := out.Facts.SourceNav.AreaReads[0]
	if !ar.CountsKnown || ar.DirectFiles != 2 {
		t.Fatalf("expected CountsKnown=true DirectFiles=2 (excluding secret.go), got %+v", ar)
	}
	if slices.Contains(ar.SampleNames, "secret.go") || !slices.Contains(ar.SampleNames, "helper.go") {
		t.Fatalf("policy filtering mismatch in SampleNames: %v", ar.SampleNames)
	}
	if !slices.Equal(ar.NearestGuides, []string{"README.md"}) {
		t.Fatalf("NearestGuides = %v, want [README.md]", ar.NearestGuides)
	}
	if !slices.Equal(ar.DeclaredCallables, []string{"Alpha"}) {
		t.Fatalf("DeclaredCallables = %v, want [Alpha] (Beta is outside delivered range)", ar.DeclaredCallables)
	}
}
