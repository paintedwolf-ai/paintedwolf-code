package promptadmin

import (
	"archive/zip"
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/promptattach"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/rootfacts"
	"github.com/lycaon/lycaon/internal/tooloutput"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/api/apitest"
)

// A reference into an editor-only root reaches the model as an absolute path,
// since agents cannot address that root; references into admitted roots keep
// their root-qualified spelling.
func TestPromptReferencesNameEditorOnlyRootsByAbsolutePath(t *testing.T) {
	facts := rootfacts.Install(t)
	registry := projecttest.NewRegistry(t)
	primary := true
	p, err := registry.Create(t.Context(), project.CreateParams{Roots: []project.AttachRootParams{
		{Path: facts.Work, IsPrimary: &primary}, {Path: facts.KeyMaterial},
	}})
	testutil.FailErr(t, "create project", err)
	refs := &References{Projects: registry}
	ids := map[string]string{}
	for _, root := range p.SourceRoots() {
		ids[root.Path] = root.ID
	}

	rel, target, err := refs.resolveReferencePath(t.Context(), p.ID, ids[facts.Work], "notes.txt", "")
	testutil.FailErr(t, "resolve admitted reference", err)
	if rel != "notes.txt" || target.RootID != ids[facts.Work] || target.Path != "notes.txt" {
		t.Fatalf("admitted reference = %q %+v", rel, target)
	}

	rel, target, err = refs.resolveReferencePath(t.Context(), p.ID, ids[facts.KeyMaterial], "config", "")
	testutil.FailErr(t, "resolve editor-only reference", err)
	if want := filepath.Join(facts.KeyMaterial, "config"); rel != want {
		t.Fatalf("editor-only reference = %q, want absolute %q", rel, want)
	}
	if target.RootID != ids[facts.KeyMaterial] || target.Path != "config" {
		t.Fatalf("editor-only navigation target = %+v", target)
	}
}

func makePNGBytes(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	for y := 0; y < 2; y++ {
		for x := 0; x < 2; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	testutil.FailErr(t, "encode png", png.Encode(&buf, img))
	return buf.Bytes()
}

func makeSyntheticPPTX(t *testing.T, slide1, slide2 string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	entries := map[string]string{
		"[Content_Types].xml": `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">
  <Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>
  <Default Extension="xml" ContentType="application/xml"/>
  <Override PartName="/ppt/presentation.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.presentation.main+xml"/>
  <Override PartName="/ppt/slides/slide1.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.slide+xml"/>
  <Override PartName="/ppt/slides/slide2.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.slide+xml"/>
</Types>`,
		"_rels/.rels": `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="ppt/presentation.xml"/>
</Relationships>`,
		"ppt/presentation.xml": `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<p:presentation xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main">
  <p:sldIdLst>
    <p:sldId id="256" r:id="rId1"/>
    <p:sldId id="257" r:id="rId2"/>
  </p:sldIdLst>
</p:presentation>`,
		"ppt/_rels/presentation.xml.rels": `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slide" Target="slides/slide1.xml"/>
  <Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slide" Target="slides/slide2.xml"/>
</Relationships>`,
		"ppt/slides/slide1.xml": `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<p:sld xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main">
  <p:cSld><p:spTree><p:sp><p:txBody><a:bodyPr/><a:lstStyle/><a:p><a:r><a:t>` + slide1 + `</a:t></a:r></a:p></p:txBody></p:sp></p:spTree></p:cSld>
</p:sld>`,
		"ppt/slides/slide2.xml": `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<p:sld xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main">
  <p:cSld><p:spTree><p:sp><p:txBody><a:bodyPr/><a:lstStyle/><a:p><a:r><a:t>` + slide2 + `</a:t></a:r></a:p></p:txBody></p:sp></p:spTree></p:cSld>
</p:sld>`,
	}
	for name, body := range entries {
		w, err := zw.Create(name)
		testutil.FailErr(t, "create pptx entry "+name, err)
		_, err = w.Write([]byte(body))
		testutil.FailErr(t, "write pptx entry "+name, err)
	}
	testutil.FailErr(t, "close pptx zip", zw.Close())
	return buf.Bytes()
}

func TestReferenceDepsResolveStructuredRootLiterallyAcrossPathLinesAndImages(t *testing.T) {
	caps, err := promptattach.LoadCaps()
	testutil.FailErr(t, "load bundled caps", err)

	base := t.TempDir()
	rootADir := filepath.Join(base, "main")
	rootBDir := filepath.Join(base, "assets")
	testutil.FailErr(t, "mkdir rootA @assets", os.MkdirAll(filepath.Join(rootADir, "@assets"), 0o755))
	testutil.FailErr(t, "mkdir rootA @notes", os.MkdirAll(filepath.Join(rootADir, "@notes"), 0o755))
	testutil.FailErr(t, "mkdir rootB", os.MkdirAll(rootBDir, 0o755))

	const pptxMIME = "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	pptxA := makeSyntheticPPTX(t, "Root A Slide 1", "SLIDE2_ROOT_A_AT_ASSETS_UNIQUE")
	pptxB := makeSyntheticPPTX(t, "Root B Slide 1", "SLIDE2_ROOT_B_ASSETS_UNIQUE")
	pngA := makePNGBytes(t, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	pngB := makePNGBytes(t, color.RGBA{R: 0, G: 0, B: 255, A: 255})

	testutil.FailErr(t, "write rootA deck", os.WriteFile(filepath.Join(rootADir, "@assets", "deck.pptx"), pptxA, 0o644))
	testutil.FailErr(t, "write rootA notes", os.WriteFile(filepath.Join(rootADir, "@assets", "notes.txt"), []byte("line1-A\nline2-A-unique\n"), 0o644))
	testutil.FailErr(t, "write rootA pic", os.WriteFile(filepath.Join(rootADir, "@assets", "pic.png"), pngA, 0o644))
	testutil.FailErr(t, "write rootA @notes deck", os.WriteFile(filepath.Join(rootADir, "@notes", "deck.pptx"), pptxA, 0o644))

	testutil.FailErr(t, "write rootB deck", os.WriteFile(filepath.Join(rootBDir, "deck.pptx"), pptxB, 0o644))
	testutil.FailErr(t, "write rootB notes", os.WriteFile(filepath.Join(rootBDir, "notes.txt"), []byte("line1-B\nline2-B-unique\n"), 0o644))
	testutil.FailErr(t, "write rootB pic", os.WriteFile(filepath.Join(rootBDir, "pic.png"), pngB, 0o644))

	registry := projecttest.NewRegistry(t)
	primary := true
	p, err := registry.Create(t.Context(), project.CreateParams{Roots: []project.AttachRootParams{
		{Path: rootADir, Label: "main", IsPrimary: &primary},
		{Path: rootBDir, Label: "assets"},
	}})
	testutil.FailErr(t, "create multi-root project", err)

	var rootAID, rootBID string
	for _, root := range p.SourceRoots() {
		switch root.Label {
		case "main":
			rootAID = root.ID
		case "assets":
			rootBID = root.ID
		}
	}
	if rootAID == "" || rootBID == "" {
		t.Fatalf("missing root IDs: main=%q assets=%q", rootAID, rootBID)
	}

	refs := &References{Projects: registry, Caps: caps}
	sess := &wire.Session{ID: "sess-1", ProjectID: p.ID, WorkspaceRootID: rootAID}
	deps := refs.ReferenceDeps(t.Context(), sess)

	// 1. Colliding-label structured reference + uploaded PPTX from root A.
	store := blobstore.Store{Root: t.TempDir(), Dir: tooloutput.AttachmentSpillDir}
	receipt, err := promptattach.Upload(t.Context(), store, caps, nil, "deck.pptx", pptxMIME, bytes.NewReader(pptxA))
	testutil.FailErr(t, "upload rootA deck", err)

	budget := promptattach.NewTurnPreviewBudget(caps)
	ingested, err := promptattach.IngestAttachments(t.Context(), store, caps, budget, nil, []wire.PromptAttachmentPart{{BlobID: receipt.BlobID}})
	testutil.FailErr(t, "ingest rootA deck", err)

	refResult, err := promptattach.IngestReferences(deps, budget, []wire.PromptReferencePart{
		apitest.NewPromptReferencePathFile(wire.PromptReferencePathFilePart{
			ProjectID: p.ID,
			RootID:    rootAID,
			Path:      "@assets/deck.pptx",
		}),
	})
	testutil.FailErr(t, "ingest colliding-label structured ref", err)

	modelInput := promptattach.JoinUserText("Check slide 2.", ingested.Fences())
	modelInput = promptattach.JoinUserText(modelInput, refResult.Fences())
	if !strings.Contains(modelInput, "SLIDE2_ROOT_A_AT_ASSETS_UNIQUE") || strings.Contains(modelInput, "SLIDE2_ROOT_B_ASSETS_UNIQUE") {
		t.Fatalf("model input has wrong slide 2 content:\n%s", modelInput)
	}
	if len(refResult.Parts) != 1 || refResult.Parts[0].RootID != rootAID || refResult.Parts[0].Path != "@assets/deck.pptx" {
		t.Fatalf("structured colliding-label part = %+v, want root %q path @assets/deck.pptx", refResult.Parts, rootAID)
	}
	sc := refResult.SourceContext()
	if sc == nil || len(sc.Locations) != 1 || sc.Locations[0].RootID != rootAID || sc.Locations[0].Path != "@assets/deck.pptx" {
		t.Fatalf("navigation target = %+v, want root %q path @assets/deck.pptx", sc, rootAID)
	}

	// 2. ReadLines agrees on root A's literal @assets/notes.txt.
	linesResult, err := promptattach.IngestReferences(deps, promptattach.NewTurnPreviewBudget(caps), []wire.PromptReferencePart{
		apitest.NewPromptReferencePathFile(wire.PromptReferencePathFilePart{
			ProjectID: p.ID,
			RootID:    rootAID,
			Path:      "@assets/notes.txt",
			StartLine: 2,
			EndLine:   2,
		}),
	})
	testutil.FailErr(t, "ingest colliding-label ranged ref", err)
	if len(linesResult.Fences()) != 1 || !strings.Contains(linesResult.Fences()[0], "line2-A-unique") || strings.Contains(linesResult.Fences()[0], "line2-B-unique") {
		t.Fatalf("ranged fence read wrong root:\n%v", linesResult.Fences())
	}

	// 3. ReadImage agrees on root A's literal @assets/pic.png.
	imgResult, err := promptattach.IngestReferences(deps, promptattach.NewTurnPreviewBudget(caps), []wire.PromptReferencePart{
		apitest.NewPromptReferencePathFile(wire.PromptReferencePathFilePart{
			ProjectID: p.ID,
			RootID:    rootAID,
			Path:      "@assets/pic.png",
		}),
	})
	testutil.FailErr(t, "ingest colliding-label image ref", err)
	if len(imgResult.Images) != 1 || !bytes.Equal(imgResult.Images[0].Bytes, pngA) {
		t.Fatalf("image bytes did not match root A pic.png (got %d bytes)", len(imgResult.Images))
	}

	// 4. Unmatched literal @directory (@notes/deck.pptx) succeeds in root A.
	unmatchedResult, err := promptattach.IngestReferences(deps, promptattach.NewTurnPreviewBudget(caps), []wire.PromptReferencePart{
		apitest.NewPromptReferencePathFile(wire.PromptReferencePathFilePart{
			ProjectID: p.ID,
			RootID:    rootAID,
			Path:      "@notes/deck.pptx",
		}),
	})
	testutil.FailErr(t, "ingest unmatched @notes structured ref", err)
	if len(unmatchedResult.Parts) != 1 || unmatchedResult.Parts[0].RootID != rootAID || unmatchedResult.Parts[0].Path != "@notes/deck.pptx" {
		t.Fatalf("unmatched @notes part = %+v", unmatchedResult.Parts)
	}

	// 5. Secondary-root send/restore round trip: sending {rootID: rootB, path: "notes.txt"}
	// stamps qualified display path "@assets/notes.txt" alongside rootB; restoring and
	// re-submitting {rootID: rootB, path: "@assets/notes.txt"} still resolves to rootB.
	firstSecondary, err := promptattach.IngestReferences(deps, promptattach.NewTurnPreviewBudget(caps), []wire.PromptReferencePart{
		apitest.NewPromptReferencePathFile(wire.PromptReferencePathFilePart{
			ProjectID: p.ID,
			RootID:    rootBID,
			Path:      "notes.txt",
			StartLine: 2,
			EndLine:   2,
		}),
	})
	testutil.FailErr(t, "ingest initial secondary-root ref", err)
	if len(firstSecondary.Parts) != 1 || firstSecondary.Parts[0].RootID != rootBID || firstSecondary.Parts[0].Path != "@assets/notes.txt" {
		t.Fatalf("initial secondary-root part = %+v", firstSecondary.Parts)
	}
	restoredSecondary, err := promptattach.IngestReferences(deps, promptattach.NewTurnPreviewBudget(caps), []wire.PromptReferencePart{
		apitest.NewPromptReferencePathFile(wire.PromptReferencePathFilePart{
			ProjectID: p.ID,
			RootID:    firstSecondary.Parts[0].RootID,
			Path:      firstSecondary.Parts[0].Path,
			StartLine: 2,
			EndLine:   2,
		}),
	})
	testutil.FailErr(t, "ingest restored secondary-root ref", err)
	if len(restoredSecondary.Fences()) != 1 || !strings.Contains(restoredSecondary.Fences()[0], "line2-B-unique") {
		t.Fatalf("restored secondary-root fence = %v, want line2-B-unique", restoredSecondary.Fences())
	}
	restoredLoc := restoredSecondary.SourceContext().Locations[0]
	if restoredLoc.RootID != rootBID || restoredLoc.Path != "notes.txt" {
		t.Fatalf("restored secondary-root location = %+v, want root %q path notes.txt", restoredLoc, rootBID)
	}

	// 6. Legacy unqualified @assets/deck.pptx (empty root_id) still resolves to root B.
	legacyResult, err := promptattach.IngestReferences(deps, promptattach.NewTurnPreviewBudget(caps), []wire.PromptReferencePart{
		apitest.NewPromptReferencePathFile(wire.PromptReferencePathFilePart{
			ProjectID: p.ID,
			RootID:    "",
			Path:      "@assets/deck.pptx",
		}),
	})
	testutil.FailErr(t, "ingest legacy qualified ref", err)
	legacyLoc := legacyResult.SourceContext().Locations[0]
	if legacyLoc.RootID != rootBID || legacyLoc.Path != "deck.pptx" {
		t.Fatalf("legacy qualified ref = %+v, want root %q path deck.pptx", legacyLoc, rootBID)
	}

	// 7. Traversal escaping root A is rejected.
	_, err = promptattach.IngestReferences(deps, promptattach.NewTurnPreviewBudget(caps), []wire.PromptReferencePart{
		apitest.NewPromptReferencePathFile(wire.PromptReferencePathFilePart{
			ProjectID: p.ID,
			RootID:    rootAID,
			Path:      "../escape.pptx",
		}),
	})
	if err == nil {
		t.Fatalf("expected traversal ../escape.pptx to be rejected")
	}
}
