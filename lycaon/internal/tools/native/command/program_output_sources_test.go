package command

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestOptionalSourceCaptureAdmitsAndReleasesMemory(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(root, "file"), []byte("source\n"), 0600))
	for _, limit := range []int64{1024, 1 << 20} {
		memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: limit, State: 1 << 20})
		testutil.FailErr(t, "memory owner", err)
		run := &programRun{memory: memory, tc: tools.ToolContext{Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: root, IsPrimary: true}}}}}
		pin := toolcontract.SourcePin{SourceID: "disk:r1/file", Representation: toolcontract.OriginalEncodedBytes, EndByte: 7}
		path, captured, release, ok := loadCapturedSourceForPin(t.Context(), run, pin, 7)
		if limit == 1024 {
			if ok || captured != nil || release != nil || memory.InUse().Working != 0 {
				t.Fatalf("unadmitted capture=%q %q %v memory=%+v", path, captured, ok, memory.InUse())
			}
			continue
		}
		if !ok || path != "file" || string(captured) != "source\n" || memory.InUse().Working == 0 {
			t.Fatalf("admitted capture=%q %q %v memory=%+v", path, captured, ok, memory.InUse())
		}
		release()
		if memory.InUse().Working != 0 {
			t.Fatalf("capture lease leaked %+v", memory.InUse())
		}
		pin.Representation = toolcontract.LogicalUTF8LF
		testutil.FailErr(t, "seed unsupported text", os.WriteFile(filepath.Join(root, "file"), []byte{0xff}, 0600))
		if _, _, _, ok := loadCapturedSourceForPin(t.Context(), run, pin, 1); ok || memory.InUse().Working != 0 {
			t.Fatal("failed decoding retained capture memory or granted credit")
		}
	}
}

func TestOptionalSourceCaptureReadsWorkerBytes(t *testing.T) {
	root, branch := t.TempDir(), t.TempDir()
	testutil.FailErr(t, "seed project source", os.WriteFile(filepath.Join(root, "file"), []byte("project\n"), 0600))
	testutil.FailErr(t, "seed worker source", os.WriteFile(filepath.Join(branch, "file"), []byte("worker\n"), 0600))
	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1 << 20, State: 1 << 20})
	testutil.FailErr(t, "memory owner", err)
	run := &programRun{memory: memory, tc: tools.ToolContext{Source: tools.InvocationSource{
		Roots: []projectroot.RootRef{{ID: "r1", Path: root, IsPrimary: true}}, WorkerBranchRoot: branch,
	}}}
	pin := toolcontract.SourcePin{SourceID: "disk:worker-branch/file", Representation: toolcontract.OriginalEncodedBytes, EndByte: 7}
	path, captured, release, ok := loadCapturedSourceForPin(t.Context(), run, pin, 7)
	if !ok {
		t.Fatal("worker source capture unavailable")
	}
	release()
	if path != "file" || string(captured) != "worker\n" || memory.InUse().Working != 0 {
		t.Fatalf("worker capture = %q %q, memory = %+v", path, captured, memory.InUse())
	}
}

type noopProgramProvenance struct{}

func (noopProgramProvenance) BeginProgramPublication(context.Context, string, string) error {
	return nil
}

func (noopProgramProvenance) StageProgramPublication(context.Context, evidence.ProgramProvenanceTarget, evidence.ProgramHTTPProvenance) error {
	return nil
}

func (noopProgramProvenance) CommitProgramPublication(context.Context, string, string) error {
	return nil
}

func (noopProgramProvenance) MarkProgramPublicationMaterialized(context.Context, string, string) error {
	return nil
}

func (noopProgramProvenance) ListRecoverableProgramPublications(context.Context, string, int) ([]evidence.ProgramPublicationKey, error) {
	return nil, nil
}

func (noopProgramProvenance) ExternalCustodyURLsForPaths(context.Context, string, string, []string) ([]string, error) {
	return nil, nil
}

func TestBeginProgramRedactedSourceClearsSourceExact(t *testing.T) {
	db := testdbfixture.Open(t, "source-redaction.db")
	testdbseed.InsertSession(t, db, "sess-redacted", testdbseed.DefaultProjectID)
	recorder := invocation.NewSQLRecorder(db)
	rawToken := "PW_SYNTH_SECRET_ABCDEF123456"
	matcher := &secretmatch.Matcher{}
	fp, err := secretmatch.NewFingerprinter(bytes.Repeat([]byte{7}, 32))
	testutil.FailErr(t, "fingerprinter", err)
	matcher.SetFingerprinter(fp)
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{{
			Name:           "token",
			Secret:         rawToken,
			RuleID:         secretmatch.ManagedRuleID,
			Title:          secretmatch.ManagedRuleTitle,
			Source:         secretmatch.SourceRememberedMatch,
			NonDisclosable: true,
		}}
	})
	blobs := blobstore.Store{Root: t.TempDir()}
	runtime := &ProgramRuntime{
		Recorder:   recorder,
		Blobs:      blobs,
		Projector:  captureprojection.New(matcher, nil),
		Provenance: noopProgramProvenance{},
	}

	source := "echo " + rawToken
	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 32 << 20, State: 64 << 20})
	testutil.FailErr(t, "program memory", err)
	parsed, lease, err := parseProgram(t.Context(), memory, "command", source)
	testutil.FailErr(t, "parse program", err)
	defer func() { _ = parsed.Close() }()
	defer lease.Close()

	contract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command contract missing")
	}
	parentReceipt, err := recorder.Begin(t.Context(), invocation.Start{
		ProjectID:  testdbseed.DefaultProjectID,
		SessionID:  "sess-redacted",
		ToolCallID: "call-redacted",
		ToolName:   "command",
		Args:       map[string]any{"command": source},
		Contract:   contract,
	})
	testutil.FailErr(t, "begin parent invocation", err)

	run := &programRun{
		source:        source,
		memory:        memory,
		parentReceipt: parentReceipt.ID,
		tc:            tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "sess-redacted", ToolCallID: "call-redacted"}},
	}
	run.root.Identity = toolcontract.ExecutionIdentity{
		ProgramID:   "prog-redacted",
		ExecutionID: "exec-root",
	}

	outputs, err := invocation.NewProgramOutputRetention(t.Context(), recorder, blobs, "sess-redacted", runtime.sessionResources("sess-redacted"))
	testutil.FailErr(t, "new program output retention", err)
	testutil.FailErr(t, "restore output retention", outputs.Restore(t.Context()))
	defer func() { _ = outputs.Close(t.Context()) }()

	screening := captureprojection.StreamOptions{
		WorkingMemory: memory,
		Bounds: secretmatch.StreamBounds{
			InputBytes:   invocation.MaximumProgramInputBytes,
			OutputBytes:  invocation.MaximumProgramInputBytes,
			MemoryBytes:  32 << 20,
			DetectorWork: 1 << 30,
		},
	}
	err = runtime.beginProgram(t.Context(), run, outputs, lease.Plan, captureprojection.Scope{SessionID: "sess-redacted"}, screening)
	testutil.FailErr(t, "beginProgram with secret-bearing command source", err)

	var sourceExact int
	err = db.QueryRowContext(t.Context(), `SELECT source_exact FROM invocation_programs WHERE id = ?`, "prog-redacted").Scan(&sourceExact)
	testutil.FailErr(t, "query source_exact", err)
	if sourceExact != 0 {
		t.Fatalf("expected source_exact=0 for redacted command source, got %d", sourceExact)
	}

	var redacted int
	var preview string
	err = db.QueryRowContext(t.Context(), `SELECT redacted, preview FROM invocation_program_outputs WHERE program_id = ? AND stream = 'source'`, "prog-redacted").Scan(&redacted, &preview)
	testutil.FailErr(t, "query source output", err)
	if redacted != 1 {
		t.Fatalf("expected redacted=1 for command source output, got %d", redacted)
	}
	if strings.Contains(preview, rawToken) {
		t.Fatalf("raw secret leaked into durable source preview: %q", preview)
	}
}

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
	area, _ := collectBoundedAreaRead(ctx, areaReadInput{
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
	overlayArea, _ := collectBoundedAreaRead(ctx, areaReadInput{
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
	escArea, _ := collectBoundedAreaRead(ctx, areaReadInput{
		rootID: "r1", viewRoot: root, viewID: "primary", dirRel: "esc/sub", fileRel: "esc/sub/leaked.go",
		revision: "rev-esc", firstLine: 1, lastLine: 1, captured: []byte("package sub\n"), allowDiskMetadata: true, allowRead: allowRead,
	})
	if escArea.CountsKnown || escArea.DirectFiles != 0 || len(escArea.SampleNames) != 0 || len(escArea.NearestGuides) != 0 {
		t.Fatalf("ancestor symlink leaked outside metadata: %+v", escArea)
	}

	// Expired aggregate deadline must return immediately without work.
	expiredCtx, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	expired, _ := collectBoundedAreaRead(expiredCtx, areaReadInput{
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

	area, _ := collectBoundedAreaRead(ctx, areaReadInput{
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

func (p *testDiskReachPublisher) PublishReach(_ context.Context, req sourcenav.ReachPublishRequest) sourcenav.PublishedReach {
	p.seq++
	name := fmt.Sprintf("reach-%d.txt", p.seq)
	full := filepath.Join(p.dir, name)
	if err := os.WriteFile(full, []byte(req.Body), 0o644); err != nil {
		return sourcenav.PublishedReach{}
	}
	p.last = full
	return sourcenav.PublishedReach{Path: "@output/reach/" + name}
}

type producerReachFixture struct {
	root   string
	outDir string
	aSrc   []byte
	ar1    guidance.SourceNavAreaRead
	ar2    guidance.SourceNavAreaRead
	ar3    guidance.SourceNavAreaRead
	docAR  guidance.SourceNavAreaRead
	pub    *testDiskReachPublisher
	svc    *sourcenav.Service
}

func seedProducerReachFixture(t *testing.T, ctx context.Context) producerReachFixture {
	t.Helper()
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

	ar1, _ := collectBoundedAreaRead(ctx, areaReadInput{
		rootID: "r1", viewRoot: root, viewID: "primary", dirRel: "pkg", fileRel: "pkg/a.go",
		revision: "rev-a", firstLine: 1, lastLine: 5, captured: aSrc, allowDiskMetadata: true,
	})
	ar2, _ := collectBoundedAreaRead(ctx, areaReadInput{
		rootID: "r1", viewRoot: root, viewID: "primary", dirRel: "pkg", fileRel: "pkg/a.go",
		revision: "rev-a", firstLine: 3, lastLine: 8, captured: aSrc, allowDiskMetadata: true,
	})
	ar3, _ := collectBoundedAreaRead(ctx, areaReadInput{
		rootID: "r1", viewRoot: root, viewID: "primary", dirRel: "pkg", fileRel: "pkg/b.go",
		revision: "rev-b", firstLine: 1, lastLine: 4, captured: bSrc, allowDiskMetadata: true,
	})
	docAR, _ := collectBoundedAreaRead(ctx, areaReadInput{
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
	return producerReachFixture{
		root: root, outDir: outDir, aSrc: aSrc,
		ar1: ar1, ar2: ar2, ar3: ar3, docAR: docAR, pub: pub, svc: svc,
	}
}

// prepareInTurn announces the turn first, as the prompt loop does.
func prepareInTurn(ctx context.Context, svc *sourcenav.Service, in sourcenav.EvaluateInput) (sourcenav.PendingNote, bool) {
	svc.BeginTurn(in.SessionID, in.TurnID)
	return svc.Prepare(ctx, in)
}

func assertOverlayUnknownCountsPreserveReach(t *testing.T, ctx context.Context, fx producerReachFixture) {
	t.Helper()
	overlayAR, _ := collectBoundedAreaRead(ctx, areaReadInput{
		rootID: "r1", viewRoot: fx.root, viewID: "primary", dirRel: "pkg", fileRel: "pkg/a.go",
		revision: "rev-a", firstLine: 1, lastLine: 5, captured: fx.aSrc, allowDiskMetadata: false,
	})
	if overlayAR.CountsKnown {
		t.Fatalf("expected CountsKnown=false when allowDiskMetadata=false")
	}
	ovCand, okOv := prepareInTurn(ctx, fx.svc, sourcenav.EvaluateInput{
		SessionID:        "sess-overlay",
		ProjectID:        "proj1",
		SessionOutputDir: fx.outDir,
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
	ovBodyBytes, err := os.ReadFile(fx.pub.last)
	testutil.FailErr(t, "read overlay reach output", err)
	ovBody := string(ovBodyBytes)
	if strings.Contains(ovBody, "direct_files=0") || !strings.Contains(ovBody, "caller/use.go") {
		t.Fatalf("overlay reach header leaked zero count or missed caller:\n%s", ovBody)
	}
	fx.svc.Settle(ovCand, true, true)
}

func TestProducerToRenderedNoteAndReadableReachOutputWithExternalCallers(t *testing.T) {
	synctest.Test(t, checkProducerToRenderedNoteAndReadableReachOutputWithExternalCallers)
}

func checkProducerToRenderedNoteAndReadableReachOutputWithExternalCallers(t *testing.T) {
	ctx := context.Background()
	_ = repomap.TagsFromBytes(ctx, "warm.go", []byte("package warm\nfunc w() {}\n"))

	fx := seedProducerReachFixture(t, ctx)

	cand, ok := prepareInTurn(ctx, fx.svc, sourcenav.EvaluateInput{
		SessionID:        "sess-1",
		ProjectID:        "proj1",
		SessionOutputDir: fx.outDir,
		TurnID:           "turn-1",
		CallerID:         "coordinator",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-1",
			TurnID:       "turn-1",
			CallerID:     "coordinator",
			AreaReads:    []guidance.SourceNavAreaRead{fx.ar1, fx.ar2, fx.ar3},
		},
	})
	if !ok || cand.Note.Policy != sourcenav.PolicyAreaContext {
		t.Fatalf("expected SOURCE_AREA_CONTEXT candidate, got ok=%v policy=%q", ok, cand.Note.Policy)
	}
	if cand.Note.DistinctFiles != 1 || cand.Note.DistinctSites != 2 || !cand.Note.CoverageComplete {
		t.Fatalf("unexpected reach counts: files=%d sites=%d complete=%v summary=%q",
			cand.Note.DistinctFiles, cand.Note.DistinctSites, cand.Note.CoverageComplete, cand.Note.Summary)
	}
	if !strings.HasPrefix(cand.Note.Pointer, "@output/reach/") {
		t.Fatalf("expected @output/reach/ pointer, got %q", cand.Note.Pointer)
	}
	bodyBytes, err := os.ReadFile(fx.pub.last)
	testutil.FailErr(t, "read published reach output", err)
	body := string(bodyBytes)
	if !strings.Contains(body, "caller/use.go") || !strings.Contains(body, "Alpha") || !strings.Contains(body, "Beta") {
		t.Fatalf("published reach output missing expected caller or merged declarations:\n%s", body)
	}

	// Suppressed/disabled policy control: lines delivered, note suppressed (true, false)
	// must leave the area unclaimed for retry; subsequent real delivery (true, true)
	// must claim the area and deduplicate a third request in the same session.
	fx.svc.Settle(cand, true, false)
	cand2, ok2 := prepareInTurn(ctx, fx.svc, sourcenav.EvaluateInput{
		SessionID:        "sess-1",
		ProjectID:        "proj1",
		SessionOutputDir: fx.outDir,
		TurnID:           "turn-2",
		CallerID:         "coordinator",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-2",
			TurnID:       "turn-2",
			CallerID:     "coordinator",
			AreaReads:    []guidance.SourceNavAreaRead{fx.ar1, fx.ar3},
		},
	})
	if !ok2 {
		t.Fatalf("expected area to remain available after suppressed note delivery")
	}
	fx.svc.Settle(cand2, true, true)
	if dupCand, okDup := prepareInTurn(ctx, fx.svc, sourcenav.EvaluateInput{
		SessionID:        "sess-1",
		ProjectID:        "proj1",
		SessionOutputDir: fx.outDir,
		TurnID:           "turn-2b",
		CallerID:         "coordinator",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-2b",
			TurnID:       "turn-2b",
			CallerID:     "coordinator",
			AreaReads:    []guidance.SourceNavAreaRead{fx.ar1, fx.ar3},
		},
	}); okDup {
		t.Fatalf("expected area to be deduplicated after real delivery, got %+v", dupCand.Note)
	}

	// Non-callable control (docs/guide.md) produces area note with zero external call reach and no pointer.
	docCand, okDoc := prepareInTurn(ctx, fx.svc, sourcenav.EvaluateInput{
		SessionID:        "sess-1",
		ProjectID:        "proj1",
		SessionOutputDir: fx.outDir,
		TurnID:           "turn-3",
		CallerID:         "coordinator",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-3",
			TurnID:       "turn-3",
			CallerID:     "coordinator",
			AreaReads:    []guidance.SourceNavAreaRead{fx.docAR},
		},
	})
	if !okDoc {
		t.Fatalf("expected area note for non-callable control")
	}
	if docCand.Note.DistinctFiles != 0 || docCand.Note.DistinctSites != 0 || docCand.Note.Pointer != "" {
		t.Fatalf("non-callable control should not publish reach: %+v", docCand.Note)
	}
	fx.svc.Settle(docCand, true, true)

	// Rendered overlay control: unknown counts omitted while preserving actual caller evidence.
	assertOverlayUnknownCountsPreserveReach(t, ctx, fx)
}

func TestRecordSourceNavReadDeliveryPassesPolicyContext(t *testing.T) {
	synctest.Test(t, checkRecordSourceNavReadDeliveryPassesPolicyContext)
}

func checkRecordSourceNavReadDeliveryPassesPolicyContext(t *testing.T) {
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

	// Verify automatic nonzero per-invocation CaptureDeadline initialization,
	// deterministic reuse without extension on a second delivery, and an
	// independent nonzero budget on a separate invocation (without sleeping).
	if out.Facts.SourceNav.CaptureDeadline.IsZero() {
		t.Fatalf("expected non-zero per-invocation CaptureDeadline")
	}
	pinnedDeadline := time.Now().Add(5 * time.Millisecond)
	out.Facts.SourceNav.CaptureDeadline = pinnedDeadline
	recordSourceNavReadDelivery(policyCtx, run, pin, src, obs)
	if !out.Facts.SourceNav.CaptureDeadline.Equal(pinnedDeadline) {
		t.Fatalf("second delivery extended CaptureDeadline: got %v, want %v", out.Facts.SourceNav.CaptureDeadline, pinnedDeadline)
	}
	otherOut := &tools.ToolInvocationOut{}
	otherRun := &programRun{tc: run.tc}
	otherRun.tc.Effects.Out = otherOut
	recordSourceNavReadDelivery(policyCtx, otherRun, pin, src, obs)
	if otherOut.Facts.SourceNav.CaptureDeadline.IsZero() || !otherOut.Facts.SourceNav.CaptureDeadline.After(pinnedDeadline) {
		t.Fatalf("separate invocation did not receive its own deadline: pinned=%v other=%v", pinnedDeadline, otherOut.Facts.SourceNav.CaptureDeadline)
	}
}

func TestReadParseAdmissionRetainsOnlyDeliveredSpanUntilComplete(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		release := make(chan struct{})
		entered := make(chan struct{})
		units := &guidance.SourceNavParsedUnits{RootID: "r", ViewID: "v", Path: "a.go", Revision: "one"}
		pool := readParsePool{slots: make(chan struct{}, 1)}
		var calls int
		pool.parse = func(ctx context.Context, in areaReadInput) (string, []string, *guidance.SourceNavParsedUnits) {
			calls++
			if calls == 1 {
				close(entered)
				<-release // Non-interruptible cold initialization.
				if ctx.Err() == nil || string(in.captured) != "alpha" || in.allowRead != nil {
					t.Error("worker lost cancellation or retained borrowed command state")
				}
			}
			return "go", []string{"Alpha"}, units
		}
		in := areaReadInput{rootID: "r", viewID: "v", fileRel: "a.go", revision: "one", firstLine: 2, lastLine: 3,
			captured: []byte("alpha"), allowRead: func(string) bool { return true }}
		var slow, saturated, fast guidance.SourceNavObservation
		started := time.Now()
		if _, ok := pool.record(ctx, &slow, in); ok || time.Since(started) != sourcenav.DefaultForegroundBudget {
			t.Fatalf("foreground did not stop on its deadline after %v", time.Since(started))
		}
		<-entered
		in.captured[0] = 'X'
		if _, ok := pool.record(ctx, &saturated, in); ok || len(pool.slots) != 1 || time.Since(started) != sourcenav.DefaultForegroundBudget {
			t.Fatal("a second miss queued behind or displaced the blocked parse")
		}
		close(release)
		synctest.Wait()
		if calls != 1 || len(pool.slots) != 0 || slow.CaptureWorkElapsed != sourcenav.DefaultForegroundBudget {
			t.Fatalf("calls=%d occupied=%d elapsed=%v", calls, len(pool.slots), slow.CaptureWorkElapsed)
		}
		for _, nav := range []*guidance.SourceNavObservation{&slow, &saturated} {
			if len(nav.Reads) != 1 || len(nav.AreaReads) != 0 {
				t.Fatalf("lost settlement or published optional facts: %+v", nav)
			}
			w := nav.Reads[0]
			_, _, cached := nav.LookupReadCache("r", "v", "a.go", "one")
			if w.FirstLine != 2 || w.LastLine != 3 || w.SourceBytes != nil || w.ParsedUnits != nil || cached {
				t.Fatalf("late or unadmitted work reached the observation: %+v", w)
			}
		}
		in.captured[0] = 'a'
		first, ok := pool.record(ctx, &fast, in)
		if !ok || first.units != units || first.lang != "go" || len(first.callables) != 1 {
			t.Fatalf("fast parse missing after release: %+v", first)
		}
		synctest.Wait()
		in.captured[0] = 'X'
		pool.slots <- struct{}{}
		again, ok := pool.record(ctx, &fast, in)
		<-pool.slots
		if !ok || calls != 2 || again.units != units || string(again.source) != "alpha" || &again.source[0] != &first.source[0] {
			t.Fatalf("same-revision cache hit was copied or required a new slot: %+v", again)
		}
	})
}

func TestReadParseParentCancellationAndWorkerExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		pool := readParsePool{slots: make(chan struct{}, 1)}
		in := areaReadInput{fileRel: "read.go", firstLine: 1, lastLine: 2, captured: []byte("package demo")}
		release := make(chan struct{})
		pool.parse = func(context.Context, areaReadInput) (string, []string, *guidance.SourceNavParsedUnits) {
			cancel()
			<-release
			return "go", nil, &guidance.SourceNavParsedUnits{}
		}
		var nav guidance.SourceNavObservation
		before := time.Now()
		if _, ok := pool.record(ctx, &nav, in); ok || !time.Now().Equal(before) || len(pool.slots) != 1 {
			t.Fatal("parent cancellation did not release the foreground immediately")
		}
		close(release)
		synctest.Wait()
		if len(pool.slots) != 0 || nav.Reads[0].ParsedUnits != nil {
			t.Fatal("canceled work left a slot or published units")
		}
		if _, ok := pool.capture(ctx, in); ok || len(pool.slots) != 0 {
			t.Fatal("pre-canceled parse admitted")
		}
		pool.parse = func(context.Context, areaReadInput) (string, []string, *guidance.SourceNavParsedUnits) {
			panic("optional analysis failure")
		}
		if _, ok := pool.record(t.Context(), &guidance.SourceNavObservation{}, in); ok || len(pool.slots) != 0 {
			t.Fatal("analysis failure escaped or leaked admission")
		}
	})
}

func TestRecordSourceNavReadDeliveryReusesParseAndSkipsWhenDisabled(t *testing.T) {
	// Initialize shared grammar tables outside the clock and before parallel
	// tests can compete for parse slots. Real wall time is measured separately.
	_ = repomap.TagsFromBytes(t.Context(), "warm.go", []byte("package warm\nfunc W() {}\n"))
	synctest.Test(t, func(t *testing.T) {
		// Charge real capture work through the directory policy hook. The virtual
		// clock advances only during this work and the ordinary settlement delay.
		ctx := tools.WithAgentPolicy(t.Context(), func(context.Context, []agentpolicy.Target) error {
			time.Sleep(time.Millisecond)
			return nil
		})
		root := t.TempDir()
		var b strings.Builder
		b.WriteString("package demo\n\nfunc Alpha() {\n")
		for i := 1; i <= 20; i++ {
			b.WriteString("\tprintln(1)\n")
		}
		b.WriteString("}\nfunc (d Demo) Alpha() {}\n")
		src := []byte(b.String())
		srcPath := filepath.Join(root, "alpha.go")
		testutil.FailErr(t, "write alpha.go", os.WriteFile(srcPath, src, 0o600))

		sum := sha256.Sum256(src)
		pin := toolcontract.SourcePin{
			SourceID:       "disk:r1/alpha.go",
			Revision:       "rev-alpha",
			Representation: toolcontract.UTF8SourceBytes,
			SHA256:         hex.EncodeToString(sum[:]),
			EndByte:        int64(len(src)),
		}
		offset := bytes.Index(src, []byte("func Alpha()"))
		delivered := []byte("func Alpha() {\n\tprintln(1)\n\tprintln(1)\n")
		mapping := toolcontract.StreamSourceMapping{
			Source:          pin,
			SourceStartByte: int64(offset),
			SourceEndByte:   int64(offset + len(delivered)),
			OutputStartByte: 0,
			OutputEndByte:   int64(len(delivered)),
		}
		obs, err := evidence.ConfirmDeliveredSource("alpha.go", pin, src, delivered, mapping, "resp-1", "del-1")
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

		recordSourceNavReadDelivery(ctx, run, pin, src, obs)
		if len(out.Facts.SourceNav.Reads) != 1 || out.Facts.SourceNav.Reads[0].ParsedUnits == nil {
			t.Fatalf("expected captured read with ParsedUnits, got %+v", out.Facts.SourceNav.Reads)
		}
		if out.Facts.SourceNav.CaptureWorkElapsed <= 0 {
			t.Fatalf("expected positive CaptureWorkElapsed, got %v", out.Facts.SourceNav.CaptureWorkElapsed)
		}
		firstParsed := out.Facts.SourceNav.Reads[0].ParsedUnits
		if got := firstParsed.DeclarationCounts["Alpha"]; got != 2 {
			t.Fatalf("whole-revision declaration count = %d, want both functions despite the narrow delivered window", got)
		}

		// Second delivery of the same file revision in the same invocation reuses
		// both ParsedUnits and the shared SourceBytes slice without another full copy.
		recordSourceNavReadDelivery(ctx, run, pin, src, obs)
		if len(out.Facts.SourceNav.Reads) != 2 || out.Facts.SourceNav.Reads[1].ParsedUnits != firstParsed {
			t.Fatalf("expected second delivery to reuse ParsedUnits pointer")
		}
		if &out.Facts.SourceNav.Reads[0].SourceBytes[0] != &out.Facts.SourceNav.Reads[1].SourceBytes[0] {
			t.Fatalf("expected repeated window to share SourceBytes backing slice")
		}

		// Simulate intervening ordinary settlement time past CaptureDeadline:
		// sourcenav.Service.Prepare still delivers SOURCE_READ_CONTEXT from the reused parse.
		time.Sleep(2 * sourcenav.DefaultForegroundBudget)
		if !time.Now().After(out.Facts.SourceNav.CaptureDeadline) || out.Facts.SourceNav.CaptureWorkElapsed >= sourcenav.DefaultForegroundBudget {
			t.Fatalf("expected expired capture deadline with work remaining, elapsed=%v", out.Facts.SourceNav.CaptureWorkElapsed)
		}
		svc := sourcenav.NewService(nil, nil, nil)
		cand, ok := prepareInTurn(ctx, svc, sourcenav.EvaluateInput{
			SessionID:   "s-e2e",
			TurnID:      "t1",
			CallerID:    "coordinator",
			Observation: out.Facts.SourceNav,
		})
		if !ok || !cand.HasNote() || cand.Note.Policy != sourcenav.PolicyReadContext {
			t.Fatalf("expected SOURCE_READ_CONTEXT from captured parse, got ok=%v cand=%+v", ok, cand)
		}

		// When all optional SOURCE_* policies are disabled, optional directory and
		// parsing work must be skipped completely.
		policyChecked := false
		policyCtx := tools.WithAgentPolicy(ctx, func(_ context.Context, _ []agentpolicy.Target) error {
			policyChecked = true
			return nil
		})
		disabledOut := &tools.ToolInvocationOut{}
		disabledRun := &programRun{tc: run.tc}
		disabledRun.tc.Host.SourceNavDisabled = true
		disabledRun.tc.Effects.Out = disabledOut
		recordSourceNavReadDelivery(policyCtx, disabledRun, pin, src, obs)
		if policyChecked {
			t.Fatalf("expected SourceNavDisabled to skip optional directory policy checks")
		}
		if !disabledOut.Facts.SourceNav.Empty() || disabledOut.Facts.SourceNav.CaptureWorkElapsed != 0 {
			t.Fatalf("expected no optional navigation work when disabled, got %+v", disabledOut.Facts.SourceNav)
		}
	})
}

func TestRecordSourceNavReadDeliveryExhaustedBudgetAndNoUnits(t *testing.T) {
	t.Parallel()
	synctest.Test(t, checkRecordSourceNavReadDeliveryExhaustedBudgetAndNoUnits)
}

func checkRecordSourceNavReadDeliveryExhaustedBudgetAndNoUnits(t *testing.T) {

	ctx := t.Context()
	root := t.TempDir()
	emptySrc := []byte("package empty\n\n// comment only\n")
	otherSrc := []byte("package other\n\nfunc Other() {}\n")
	testutil.FailErr(t, "write empty.go", os.WriteFile(filepath.Join(root, "empty.go"), emptySrc, 0o600))
	testutil.FailErr(t, "write other.go", os.WriteFile(filepath.Join(root, "other.go"), otherSrc, 0o600))

	makeDelivery := func(rel string, raw []byte) (toolcontract.SourcePin, evidence.DeliveredSourceObservation) {
		sum := sha256.Sum256(raw)
		pin := toolcontract.SourcePin{
			SourceID:       "disk:r1/" + rel,
			Revision:       "rev-" + rel,
			Representation: toolcontract.UTF8SourceBytes,
			SHA256:         hex.EncodeToString(sum[:]),
			EndByte:        int64(len(raw)),
		}
		mapping := toolcontract.StreamSourceMapping{
			Source: pin, SourceStartByte: 0, SourceEndByte: int64(len(raw)),
			OutputStartByte: 0, OutputEndByte: int64(len(raw)),
		}
		obs, err := evidence.ConfirmDeliveredSource(rel, pin, raw, raw, mapping, "resp-1", "del-"+rel)
		testutil.FailErr(t, "confirm delivered "+rel, err)
		return pin, obs
	}

	emptyPin, emptyObs := makeDelivery("empty.go", emptySrc)
	otherPin, otherObs := makeDelivery("other.go", otherSrc)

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

	_ = repomap.TagsFromBytes(ctx, "warm.go", []byte("package warm\nfunc W() {}\n"))

	// No-unit file caches a non-nil empty ParsedUnits and reuses it on repeat delivery.
	recordSourceNavReadDelivery(ctx, run, emptyPin, emptySrc, emptyObs)
	if len(out.Facts.SourceNav.Reads) != 1 || out.Facts.SourceNav.Reads[0].ParsedUnits == nil {
		t.Fatalf("expected non-nil empty ParsedUnits on no-unit file, got %+v", out.Facts.SourceNav.Reads)
	}
	if len(out.Facts.SourceNav.Reads[0].ParsedUnits.Units) != 0 {
		t.Fatalf("expected 0 units for comment-only file, got %+v", out.Facts.SourceNav.Reads[0].ParsedUnits.Units)
	}
	firstEmptyParsed := out.Facts.SourceNav.Reads[0].ParsedUnits
	recordSourceNavReadDelivery(ctx, run, emptyPin, emptySrc, emptyObs)
	if len(out.Facts.SourceNav.Reads) != 2 || out.Facts.SourceNav.Reads[1].ParsedUnits != firstEmptyParsed {
		t.Fatalf("expected repeat no-unit delivery to reuse cached ParsedUnits")
	}

	// Exhaust optional budget: both repeated and distinct windows must skip
	// optional directory/parsing work and avoid copying SourceBytes while still
	// recording delivered line spans for settlement.
	out.Facts.SourceNav.CaptureWorkElapsed = sourcenav.DefaultForegroundBudget
	areaCountBefore := len(out.Facts.SourceNav.AreaReads)
	policyChecked := false
	policyCtx := tools.WithAgentPolicy(ctx, func(_ context.Context, _ []agentpolicy.Target) error {
		policyChecked = true
		return nil
	})
	recordSourceNavReadDelivery(policyCtx, run, emptyPin, emptySrc, emptyObs)
	recordSourceNavReadDelivery(policyCtx, run, otherPin, otherSrc, otherObs)

	if policyChecked {
		t.Fatalf("expected exhausted budget to skip optional directory policy checks")
	}
	if len(out.Facts.SourceNav.AreaReads) != areaCountBefore {
		t.Fatalf("expected no new AreaReads after budget exhaustion: before=%d after=%d", areaCountBefore, len(out.Facts.SourceNav.AreaReads))
	}
	if len(out.Facts.SourceNav.Reads) != 4 {
		t.Fatalf("expected 4 delivered read spans (2 before + 2 after exhaustion), got %d", len(out.Facts.SourceNav.Reads))
	}
	for _, idx := range []int{2, 3} {
		w := out.Facts.SourceNav.Reads[idx]
		if w.SourceBytes != nil || w.ParsedUnits != nil {
			t.Fatalf("read[%d] after exhaustion should not retain SourceBytes or ParsedUnits: bytes=%d parsed=%v", idx, len(w.SourceBytes), w.ParsedUnits != nil)
		}
		if w.FirstLine < 1 || w.LastLine < w.FirstLine {
			t.Fatalf("read[%d] lost delivered line span after exhaustion: %+v", idx, w)
		}
	}
}

func collectBoundedAreaRead(ctx context.Context, in areaReadInput) (guidance.SourceNavAreaRead, *guidance.SourceNavParsedUnits) {
	if ctx.Err() != nil || in.firstLine < 1 || in.lastLine < in.firstLine {
		return guidance.SourceNavAreaRead{}, nil
	}
	lang, declaredCallables, parsed := parseSourceNavUnits(ctx, in)
	if ctx.Err() != nil {
		return guidance.SourceNavAreaRead{}, parsed
	}
	return collectAreaDiskMetadata(ctx, in, lang, declaredCallables), parsed
}

// Wherever the budget ends in a listing, its counts are the folder's or unknown.
func TestAreaCountsAreExactOrUnknown(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const files = 3
	for i := range files {
		testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, fmt.Sprintf("file_%d.txt", i)), []byte("text\n"), 0o600))
	}
	for stopAt := 1; stopAt <= files+1; stopAt++ {
		t.Run(fmt.Sprintf("budget ends in check %d", stopAt), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				nav := &guidance.SourceNavObservation{}
				checks := 0
				collectOptionalAreaReadWithAllow(t.Context(), nav, areaReadInput{
					rootID: "r1", viewRoot: root, viewID: "primary", dirRel: ".", fileRel: "file_0.txt", revision: "rev",
					firstLine: 1, lastLine: 1, captured: []byte("text\n"), allowDiskMetadata: true,
				}, "", []string{"Declared"}, func(ctx context.Context, _ string) bool {
					if checks++; checks == stopAt {
						<-ctx.Done()
					}
					return ctx.Err() == nil
				})
				if len(nav.AreaReads) != 1 {
					t.Fatalf("area reads = %+v, want one", nav.AreaReads)
				}
				area := nav.AreaReads[0]
				if listed := stopAt > files; area.CountsKnown != listed {
					t.Fatalf("counts known = %t with the listing complete = %t", area.CountsKnown, listed)
				}
				if area.CountsKnown && area.DirectFiles != files || !area.CountsKnown && (area.DirectFiles != 0 || len(area.SampleNames) != 0) {
					t.Fatalf("a folder of %d files is reported as %+v", files, area)
				}
			})
		})
	}
}

func TestRecordSourceNavReadDeliveryPrioritizesStructuralParseOverSlowDirScan(t *testing.T) {
	t.Parallel()
	synctest.Test(t, checkRecordSourceNavReadDeliveryPrioritizesStructuralParseOverSlowDirScan)
}

func checkRecordSourceNavReadDeliveryPrioritizesStructuralParseOverSlowDirScan(t *testing.T) {

	ctx := t.Context()
	root := t.TempDir()
	var md strings.Builder
	md.WriteString("# Architecture\n\n## Overview\n")
	for i := 0; i < 30; i++ {
		md.WriteString("Details line.\n")
	}
	mdSrc := []byte(md.String())
	testutil.FailErr(t, "write guide.md", os.WriteFile(filepath.Join(root, "guide.md"), mdSrc, 0o600))
	for i := 0; i < 20; i++ {
		testutil.FailErr(t, "write sibling", os.WriteFile(filepath.Join(root, fmt.Sprintf("sib_%02d.md", i)), []byte("# sib\n"), 0o600))
	}

	sum := sha256.Sum256(mdSrc)
	pin := toolcontract.SourcePin{
		SourceID:       "disk:r1/guide.md",
		Revision:       "rev-md",
		Representation: toolcontract.UTF8SourceBytes,
		SHA256:         hex.EncodeToString(sum[:]),
		EndByte:        int64(len(mdSrc)),
	}
	offset := bytes.Index(mdSrc, []byte("## Overview"))
	delivered := []byte("## Overview\nDetails line.\nDetails line.\n")
	mapping := toolcontract.StreamSourceMapping{
		Source: pin, SourceStartByte: int64(offset), SourceEndByte: int64(offset + len(delivered)),
		OutputStartByte: 0, OutputEndByte: int64(len(delivered)),
	}
	obs, err := evidence.ConfirmDeliveredSource("guide.md", pin, mdSrc, delivered, mapping, "resp-1", "del-md")
	testutil.FailErr(t, "confirm delivered guide.md", err)

	// Block directory policy checks until the lower-priority area sub-context
	// expires (bounded <= maxAreaCaptureBudget with a 2s fallback timer) so
	// SOURCE_READ_CONTEXT still succeeds well before the 25ms cap.
	policyCalls := 0
	var deadlineErr error
	slowPolicyCtx := tools.WithAgentPolicy(ctx, func(pCtx context.Context, _ []agentpolicy.Target) error {
		policyCalls++
		dl, hasDL := pCtx.Deadline()
		if !hasDL || !dl.Equal(time.Now().Add(maxAreaCaptureBudget)) {
			deadlineErr = fmt.Errorf("area policy context missing bounded sub-budget: hasDL=%v deadline=%v", hasDL, dl)
			return deadlineErr
		}
		<-pCtx.Done()
		if pCtx.Err() != context.DeadlineExceeded {
			deadlineErr = fmt.Errorf("unexpected area cancellation: %w", pCtx.Err())
		}
		return pCtx.Err()
	})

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

	recordSourceNavReadDelivery(slowPolicyCtx, run, pin, mdSrc, obs)
	if deadlineErr != nil {
		t.Fatal(deadlineErr)
	}
	if policyCalls == 0 {
		t.Fatalf("expected bounded area policy callback to be reached at least once")
	}
	if len(out.Facts.SourceNav.Reads) != 1 || out.Facts.SourceNav.Reads[0].ParsedUnits == nil {
		t.Fatalf("expected structural ParsedUnits captured before slow directory scan, got %+v", out.Facts.SourceNav.Reads)
	}
	if len(out.Facts.SourceNav.AreaReads) != 0 {
		t.Fatalf("expected slow directory scan on non-callable markdown to time out cleanly, got %+v", out.Facts.SourceNav.AreaReads)
	}

	svc := sourcenav.NewService(nil, nil, nil)
	cand, ok := prepareInTurn(ctx, svc, sourcenav.EvaluateInput{
		SessionID:   "s-prio",
		TurnID:      "t1",
		CallerID:    "coordinator",
		Observation: out.Facts.SourceNav,
	})
	if !ok || !cand.HasNote() || cand.Note.Policy != sourcenav.PolicyReadContext {
		t.Fatalf("expected SOURCE_READ_CONTEXT within budget after bounded area timeout, got ok=%v cand=%+v", ok, cand)
	}
}

func TestRecordSourceNavReadDeliveryPreservesAreaContextForSmallDirArmBAndNestedUnit(t *testing.T) {
	t.Parallel()
	synctest.Test(t, checkRecordSourceNavReadDeliveryPreservesAreaContextForSmallDirArmBAndNestedUnit)
}

func checkRecordSourceNavReadDeliveryPreservesAreaContextForSmallDirArmBAndNestedUnit(t *testing.T) {

	ctx := t.Context()
	root := t.TempDir()
	pkgDir := filepath.Join(root, "pkg")
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(pkgDir, 0o755))
	// Inner spans lines 6–9, including the blank line before Next.
	mdSrc := []byte("# Doc\n\n## Outer\nIntro.\n\n### Inner\nLine 1.\nLine 2.\n\n### Next\nMore outer lines.\nLine A.\nLine B.\n")
	testutil.FailErr(t, "write doc.md", os.WriteFile(filepath.Join(pkgDir, "doc.md"), mdSrc, 0o600))
	testutil.FailErr(t, "write sibling.md", os.WriteFile(filepath.Join(pkgDir, "sibling.md"), []byte("# sib\n"), 0o600))

	sum := sha256.Sum256(mdSrc)
	pin := toolcontract.SourcePin{
		SourceID:       "disk:r1/pkg/doc.md",
		Revision:       "rev-nested",
		Representation: toolcontract.UTF8SourceBytes,
		SHA256:         hex.EncodeToString(sum[:]),
		EndByte:        int64(len(mdSrc)),
	}
	innerOff := bytes.Index(mdSrc, []byte("### Inner"))
	innerDelivered := []byte("### Inner\nLine 1.\nLine 2.\n\n")
	innerMap := toolcontract.StreamSourceMapping{
		Source: pin, SourceStartByte: int64(innerOff), SourceEndByte: int64(innerOff + len(innerDelivered)),
		OutputStartByte: 0, OutputEndByte: int64(len(innerDelivered)),
	}
	innerObs, err := evidence.ConfirmDeliveredSource("pkg/doc.md", pin, mdSrc, innerDelivered, innerMap, "resp-1", "del-inner")
	testutil.FailErr(t, "confirm inner", err)

	runCapture := func(obs evidence.DeliveredSourceObservation) guidance.SourceNavObservation {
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
		recordSourceNavReadDelivery(ctx, run, pin, mdSrc, obs)
		return out.Facts.SourceNav
	}

	// 1. Complete inner unit nested in a larger outer section preserves AreaReads and delivers SOURCE_AREA_CONTEXT.
	nestedNav := runCapture(innerObs)
	if len(nestedNav.AreaReads) == 0 {
		t.Fatalf("expected AreaReads preserved for complete inner unit nested inside outer section")
	}
	svc := sourcenav.NewService(nil, nil, nil)
	cand, ok := prepareInTurn(ctx, svc, sourcenav.EvaluateInput{
		SessionID:   "s-nested",
		TurnID:      "t1",
		CallerID:    "coordinator",
		Observation: nestedNav,
	})
	if !ok || !cand.HasNote() || cand.Note.Policy != sourcenav.PolicyAreaContext {
		t.Fatalf("expected SOURCE_AREA_CONTEXT for complete inner unit, got ok=%v cand=%+v", ok, cand)
	}

	// 2. Arm B (SOURCE_READ_CONTEXT disabled, SOURCE_AREA_CONTEXT enabled) on a
	// partial slice inside ## Outer still preserves AreaReads and delivers SOURCE_AREA_CONTEXT.
	partOff := bytes.Index(mdSrc, []byte("## Outer"))
	partDelivered := []byte("## Outer\nIntro.\n")
	partMap := toolcontract.StreamSourceMapping{
		Source: pin, SourceStartByte: int64(partOff), SourceEndByte: int64(partOff + len(partDelivered)),
		OutputStartByte: 0, OutputEndByte: int64(len(partDelivered)),
	}
	partObs, err := evidence.ConfirmDeliveredSource("pkg/doc.md", pin, mdSrc, partDelivered, partMap, "resp-2", "del-part")
	testutil.FailErr(t, "confirm partial", err)
	armBNav := runCapture(partObs)
	if len(armBNav.AreaReads) == 0 {
		t.Fatalf("expected AreaReads preserved for Arm B partial slice")
	}
	candB, okB := prepareInTurn(ctx, svc, sourcenav.EvaluateInput{
		SessionID:        "s-arm-b",
		TurnID:           "t1",
		CallerID:         "coordinator",
		Observation:      armBNav,
		DisabledPolicies: map[string]bool{sourcenav.PolicyReadContext: true},
	})
	if !okB || !candB.HasNote() || candB.Note.Policy != sourcenav.PolicyAreaContext {
		t.Fatalf("expected SOURCE_AREA_CONTEXT when SOURCE_READ_CONTEXT is disabled (Arm B), got ok=%v cand=%+v", okB, candB)
	}
}

func TestRecordSourceNavReadDeliverySetsInvocationIDAndPreventsDoubleMerge(t *testing.T) {
	t.Parallel()
	synctest.Test(t, checkRecordSourceNavReadDeliverySetsInvocationIDAndPreventsDoubleMerge)
}

func checkRecordSourceNavReadDeliverySetsInvocationIDAndPreventsDoubleMerge(t *testing.T) {

	ctx := t.Context()
	root := t.TempDir()
	pkgDir := filepath.Join(root, "pkg")
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(pkgDir, 0o755))
	mdSrc := []byte("# Doc\n\n## Outer\nIntro.\n\n### Inner\nLine 1.\nLine 2.\n\n### Next\nMore.\n")
	testutil.FailErr(t, "write doc.md", os.WriteFile(filepath.Join(pkgDir, "doc.md"), mdSrc, 0o600))
	testutil.FailErr(t, "write sib.md", os.WriteFile(filepath.Join(pkgDir, "sib.md"), []byte("# sib\n"), 0o600))

	sum := sha256.Sum256(mdSrc)
	pin := toolcontract.SourcePin{
		SourceID:       "disk:r1/pkg/doc.md",
		Revision:       "rev-inv-id",
		Representation: toolcontract.UTF8SourceBytes,
		SHA256:         hex.EncodeToString(sum[:]),
		EndByte:        int64(len(mdSrc)),
	}
	partOff := bytes.Index(mdSrc, []byte("## Outer"))
	partDelivered := []byte("## Outer\nIntro.\n")
	partMap := toolcontract.StreamSourceMapping{
		Source: pin, SourceStartByte: int64(partOff), SourceEndByte: int64(partOff + len(partDelivered)),
		OutputStartByte: 0, OutputEndByte: int64(len(partDelivered)),
	}
	obs, err := evidence.ConfirmDeliveredSource("pkg/doc.md", pin, mdSrc, partDelivered, partMap, "resp-1", "del-1")
	testutil.FailErr(t, "confirm delivered", err)

	captureWithID := func(invID, callID string) guidance.SourceNavObservation {
		out := &tools.ToolInvocationOut{}
		run := &programRun{
			tc: tools.ToolContext{
				Invocation: tools.Invocation{ID: invID},
				Identity:   tools.InvocationIdentity{ToolCallID: callID},
				Source: tools.InvocationSource{
					Roots:        []projectroot.RootRef{{ID: "r1", Path: root}},
					ActiveRootID: "r1",
				},
				Effects: tools.InvocationEffects{Out: out},
			},
		}
		recordSourceNavReadDelivery(ctx, run, pin, mdSrc, obs)
		return out.Facts.SourceNav
	}

	first := captureWithID("inv-1", "call-1")
	if first.InvocationID != "inv-1" {
		t.Fatalf("expected InvocationID %q, got %q", "inv-1", first.InvocationID)
	}
	if len(first.Reads) != 1 {
		t.Fatalf("expected 1 read, got reads=%d", len(first.Reads))
	}
	// Seed deterministic AreaReads and elapsed so assertions do not depend on
	// real-time directory scans beating 25 ms under -race load.
	first.AreaReads = []guidance.SourceNavAreaRead{{RootID: "r1", ViewID: "primary", Dir: "pkg", Revision: "rev-inv-id"}}
	if first.CaptureWorkElapsed == 0 {
		first.CaptureWorkElapsed = 7 * time.Millisecond
	}

	// Merging the same invocation's observation with itself must be idempotent
	// and never double Reads, AreaReads, or CaptureWorkElapsed.
	mergedSame := first.Merge(first)
	if len(mergedSame.Reads) != len(first.Reads) ||
		len(mergedSame.AreaReads) != len(first.AreaReads) ||
		mergedSame.CaptureWorkElapsed != first.CaptureWorkElapsed {
		t.Fatalf("same-invocation merge doubled facts: before=(reads=%d areas=%d elapsed=%v) after=(reads=%d areas=%d elapsed=%v)",
			len(first.Reads), len(first.AreaReads), first.CaptureWorkElapsed,
			len(mergedSame.Reads), len(mergedSame.AreaReads), mergedSame.CaptureWorkElapsed)
	}

	// Same-invocation incremental merge (e.g., compound sub-commands or
	// TakeCommitted stages) must preserve later distinct read spans, committed
	// writes, and distinct area reads without duplicating identical entries.
	laterSameInv := guidance.SourceNavObservation{
		InvocationID: "inv-1",
		Reads: []guidance.SourceNavReadWindow{
			first.Reads[0],
			{RootID: "r1", ViewID: "primary", Path: "pkg/doc.md", Revision: "rev-inv-id", FirstLine: 6, LastLine: 9},
		},
		Writes: []guidance.SourceNavCommittedWrite{
			{RootID: "r1", ViewID: "primary", Path: "pkg/out.go", BeforeRevision: "r0", AfterRevision: "r1"},
		},
		AreaReads: []guidance.SourceNavAreaRead{
			first.AreaReads[0],
			{RootID: "r1", ViewID: "primary", Dir: "other", Revision: "rev-inv-id"},
		},
		CaptureWorkElapsed: first.CaptureWorkElapsed + 2*time.Millisecond,
	}
	mergedIncremental := first.Merge(laterSameInv)
	if len(mergedIncremental.Reads) != 2 || len(mergedIncremental.Writes) != 1 || len(mergedIncremental.AreaReads) != 2 ||
		mergedIncremental.CaptureWorkElapsed != laterSameInv.CaptureWorkElapsed {
		t.Fatalf("same-invocation incremental merge lost distinct facts: reads=%d writes=%d areas=%d elapsed=%v",
			len(mergedIncremental.Reads), len(mergedIncremental.Writes), len(mergedIncremental.AreaReads), mergedIncremental.CaptureWorkElapsed)
	}

	// Fallback to Identity.ToolCallID when Invocation.ID is empty, and distinct
	// InvocationIDs still accumulate Reads, AreaReads, and CaptureWorkElapsed.
	second := captureWithID("", "call-2")
	if second.InvocationID != "call-2" {
		t.Fatalf("expected fallback InvocationID %q, got %q", "call-2", second.InvocationID)
	}
	second.AreaReads = []guidance.SourceNavAreaRead{{RootID: "r1", ViewID: "primary", Dir: "pkg", Revision: "rev-inv-id"}}
	if second.CaptureWorkElapsed == 0 {
		second.CaptureWorkElapsed = 5 * time.Millisecond
	}
	mergedDistinct := first.Merge(second)
	if len(mergedDistinct.Reads) != len(first.Reads)+len(second.Reads) ||
		len(mergedDistinct.AreaReads) != len(first.AreaReads)+len(second.AreaReads) ||
		mergedDistinct.CaptureWorkElapsed != first.CaptureWorkElapsed+second.CaptureWorkElapsed {
		t.Fatalf("distinct-invocation merge did not sum: first=(%d,%d,%v) second=(%d,%d,%v) merged=(%d,%d,%v)",
			len(first.Reads), len(first.AreaReads), first.CaptureWorkElapsed,
			len(second.Reads), len(second.AreaReads), second.CaptureWorkElapsed,
			len(mergedDistinct.Reads), len(mergedDistinct.AreaReads), mergedDistinct.CaptureWorkElapsed)
	}
}

// Model a parent whose deadline has arrived before its timer callback runs.
type expiredAreaParent struct {
	context.Context
	at time.Time
}

func (p expiredAreaParent) Deadline() (time.Time, bool) { return p.at, true }

func TestAreaMetadataRespectsParentDeadlineBeforeCancellation(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "seed area", os.WriteFile(filepath.Join(root, "main.go"), []byte("package demo\n"), 0600))
	run := &programRun{tc: tools.ToolContext{Source: tools.InvocationSource{
		Roots: []projectroot.RootRef{{ID: "r1", Path: root, IsPrimary: true}},
	}}}
	in := areaReadInput{rootID: "r1", viewRoot: root, viewID: "primary", dirRel: ".", fileRel: "main.go",
		firstLine: 1, lastLine: 1, allowDiskMetadata: true}
	synctest.Test(t, func(t *testing.T) {
		checks := 0
		ctx := tools.WithAgentPolicy(t.Context(), func(context.Context, []agentpolicy.Target) error {
			checks++
			return nil
		})
		var active, expired guidance.SourceNavObservation
		collectOptionalAreaRead(ctx, run, &active, in, "go", nil)
		if checks == 0 || len(active.AreaReads) != 1 || active.AreaReads[0].DirectFiles != 1 {
			t.Fatalf("active parent lost authorized metadata: checks=%d reads=%+v", checks, active.AreaReads)
		}
		checks = 0
		parent := expiredAreaParent{Context: ctx, at: time.Now()}
		collectOptionalAreaRead(parent, run, &expired, in, "go", nil)
		if parent.Err() != nil || checks != 0 || len(expired.AreaReads) != 0 || !expired.CaptureDeadline.IsZero() {
			t.Fatalf("expired parent admitted area work: err=%v checks=%d reads=%+v deadline=%v", parent.Err(), checks, expired.AreaReads, expired.CaptureDeadline)
		}
	})
}
