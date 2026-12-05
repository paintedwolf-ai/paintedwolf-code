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

func TestReferenceDepsResolveLiteralAndQualifiedPathsDeterministically(t *testing.T) {
	caps, err := promptattach.LoadCaps()
	testutil.FailErr(t, "load bundled caps", err)

	base := t.TempDir()
	rootADir := filepath.Join(base, "main")
	rootBDir := filepath.Join(base, "assets")
	testutil.FailErr(t, "mkdir rootA @assets", os.MkdirAll(filepath.Join(rootADir, "@assets"), 0o755))
	testutil.FailErr(t, "mkdir rootA @notes", os.MkdirAll(filepath.Join(rootADir, "@notes"), 0o755))
	testutil.FailErr(t, "mkdir rootB @assets", os.MkdirAll(filepath.Join(rootBDir, "@assets"), 0o755))

	const pptxMIME = "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	pptxA := makeSyntheticPPTX(t, "Root A Slide 1", "SLIDE2_ROOT_A_AT_ASSETS_UNIQUE")
	pptxB := makeSyntheticPPTX(t, "Root B Slide 1", "SLIDE2_ROOT_B_ASSETS_UNIQUE")
	pngA := makePNGBytes(t, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	pngBRoot := makePNGBytes(t, color.RGBA{R: 0, G: 0, B: 255, A: 255})
	pngBAtAssets := makePNGBytes(t, color.RGBA{R: 0, G: 255, B: 0, A: 255})

	testutil.FailErr(t, "write rootA deck", os.WriteFile(filepath.Join(rootADir, "@assets", "deck.pptx"), pptxA, 0o644))
	testutil.FailErr(t, "write rootA notes", os.WriteFile(filepath.Join(rootADir, "@assets", "notes.txt"), []byte("line1-A\nline2-A-unique\n"), 0o644))
	testutil.FailErr(t, "write rootA pic", os.WriteFile(filepath.Join(rootADir, "@assets", "pic.png"), pngA, 0o644))
	testutil.FailErr(t, "write rootA @notes deck", os.WriteFile(filepath.Join(rootADir, "@notes", "deck.pptx"), pptxA, 0o644))

	// Secondary root B (labeled "assets") simultaneously holds B/notes.txt and B/@assets/notes.txt.
	testutil.FailErr(t, "write rootB deck", os.WriteFile(filepath.Join(rootBDir, "deck.pptx"), pptxB, 0o644))
	testutil.FailErr(t, "write rootB notes", os.WriteFile(filepath.Join(rootBDir, "notes.txt"), []byte("line1-B-root\nline2-B-root-unique\n"), 0o644))
	testutil.FailErr(t, "write rootB pic", os.WriteFile(filepath.Join(rootBDir, "pic.png"), pngBRoot, 0o644))
	testutil.FailErr(t, "write rootB @assets notes", os.WriteFile(filepath.Join(rootBDir, "@assets", "notes.txt"), []byte("line1-B-at\nline2-B-at-assets-unique\n"), 0o644))
	testutil.FailErr(t, "write rootB @assets pic", os.WriteFile(filepath.Join(rootBDir, "@assets", "pic.png"), pngBAtAssets, 0o644))

	registry := projecttest.NewRegistry(t)
	primary := true
	p, err := registry.Create(t.Context(), project.CreateParams{Roots: []project.AttachRootParams{
		{Path: rootADir, Label: "main", IsPrimary: &primary},
		{Path: rootBDir, Label: "assets"},
	}})
	testutil.FailErr(t, "create multi-root project", err)

	var rootAID, rootBID, rootBPath string
	for _, root := range p.SourceRoots() {
		switch root.Label {
		case "main":
			rootAID = root.ID
		case "assets":
			rootBID = root.ID
			rootBPath = root.Path
		}
	}
	if rootAID == "" || rootBID == "" {
		t.Fatalf("missing root IDs: main=%q assets=%q", rootAID, rootBID)
	}

	refs := &References{Projects: registry, Caps: caps}
	sess := &wire.Session{ID: "sess-1", ProjectID: p.ID, WorkspaceRootID: rootAID}
	deps := refs.ReferenceDeps(t.Context(), sess)

	// 1. Colliding-label across roots: root A "./@assets/deck.pptx" + uploaded PPTX from root A.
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
			Path:      "./@assets/deck.pptx",
		}),
	})
	testutil.FailErr(t, "ingest colliding-label literal ref", err)

	modelInput := promptattach.JoinUserText("Check slide 2.", ingested.Fences())
	modelInput = promptattach.JoinUserText(modelInput, refResult.Fences())
	if !strings.Contains(modelInput, "SLIDE2_ROOT_A_AT_ASSETS_UNIQUE") || strings.Contains(modelInput, "SLIDE2_ROOT_B_ASSETS_UNIQUE") {
		t.Fatalf("model input has wrong slide 2 content:\n%s", modelInput)
	}
	if len(refResult.Parts) != 1 || refResult.Parts[0].RootID != rootAID || refResult.Parts[0].Path != "./@assets/deck.pptx" {
		t.Fatalf("structured colliding-label part = %+v, want root %q path ./@assets/deck.pptx", refResult.Parts, rootAID)
	}
	sc := refResult.SourceContext()
	if sc == nil || len(sc.Locations) != 1 || sc.Locations[0].RootID != rootAID || sc.Locations[0].Path != "@assets/deck.pptx" {
		t.Fatalf("navigation target = %+v, want root %q path @assets/deck.pptx", sc, rootAID)
	}
	// Replaying active-root FramedPart.Path ("./@assets/deck.pptx") resolves back to root A.
	replayedA, err := promptattach.IngestReferences(deps, promptattach.NewTurnPreviewBudget(caps), []wire.PromptReferencePart{
		apitest.NewPromptReferencePathFile(wire.PromptReferencePathFilePart{
			ProjectID: p.ID,
			RootID:    refResult.Parts[0].RootID,
			Path:      refResult.Parts[0].Path,
		}),
	})
	testutil.FailErr(t, "replay active-root @assets/deck.pptx", err)
	if replayedLoc := replayedA.SourceContext().Locations[0]; replayedLoc.RootID != rootAID || replayedLoc.Path != "@assets/deck.pptx" {
		t.Fatalf("replayed root A location = %+v, want root %q path @assets/deck.pptx", replayedLoc, rootAID)
	}

	checkSecondaryRootReferenceReplay(t, deps, caps, p.ID, rootBID, pngBAtAssets)

	// 3. Unmatched literal @directory ("./@notes/deck.pptx") succeeds in root A.
	unmatchedResult, err := promptattach.IngestReferences(deps, promptattach.NewTurnPreviewBudget(caps), []wire.PromptReferencePart{
		apitest.NewPromptReferencePathFile(wire.PromptReferencePathFilePart{
			ProjectID: p.ID,
			RootID:    rootAID,
			Path:      "./@notes/deck.pptx",
		}),
	})
	testutil.FailErr(t, "ingest unmatched ./@notes/deck.pptx", err)
	if len(unmatchedResult.Parts) != 1 || unmatchedResult.Parts[0].RootID != rootAID || unmatchedResult.Parts[0].Path != "./@notes/deck.pptx" {
		t.Fatalf("unmatched @notes part = %+v", unmatchedResult.Parts)
	}

	// 4. Legacy absolute path with stamped rootID still resolves.
	absResult, err := promptattach.IngestReferences(deps, promptattach.NewTurnPreviewBudget(caps), []wire.PromptReferencePart{
		apitest.NewPromptReferencePathFile(wire.PromptReferencePathFilePart{
			ProjectID: p.ID,
			RootID:    rootAID,
			Path:      filepath.Join(rootBPath, "notes.txt"),
			StartLine: 2,
			EndLine:   2,
		}),
	})
	testutil.FailErr(t, "ingest legacy absolute ref with stamped rootID", err)
	if len(absResult.Fences()) != 1 || !strings.Contains(absResult.Fences()[0], "line2-B-root-unique") {
		t.Fatalf("legacy absolute ref fence = %v", absResult.Fences())
	}

	// 5. Traversal escaping root A is rejected.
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

func checkSecondaryRootReferenceReplay(
	t *testing.T, deps promptattach.ReferenceDeps, caps promptattach.Caps, projectID, rootID string, pngAtAssets []byte,
) {
	t.Helper()
	// Secondary root B has both notes.txt and @assets/notes.txt.
	// Fresh ./@assets/notes.txt is framed as @assets/@assets/notes.txt and replays that file.
	// Fresh notes.txt and historical @assets/notes.txt both replay the root's notes.txt.
	bAtLines, err := promptattach.IngestReferences(deps, promptattach.NewTurnPreviewBudget(caps), []wire.PromptReferencePart{
		apitest.NewPromptReferencePathFile(wire.PromptReferencePathFilePart{
			ProjectID: projectID,
			RootID:    rootID,
			Path:      "./@assets/notes.txt",
			StartLine: 2,
			EndLine:   2,
		}),
	})
	testutil.FailErr(t, "ingest B/@assets/notes.txt", err)
	if len(bAtLines.Fences()) != 1 || !strings.Contains(bAtLines.Fences()[0], "line2-B-at-assets-unique") {
		t.Fatalf("B/@assets/notes.txt fence = %v", bAtLines.Fences())
	}
	if bAtLines.Parts[0].RootID != rootID || bAtLines.Parts[0].Path != "@assets/@assets/notes.txt" {
		t.Fatalf("B/@assets/notes.txt display part = %+v, want @assets/@assets/notes.txt", bAtLines.Parts[0])
	}
	bAtReplayed, err := promptattach.IngestReferences(deps, promptattach.NewTurnPreviewBudget(caps), []wire.PromptReferencePart{
		apitest.NewPromptReferencePathFile(wire.PromptReferencePathFilePart{
			ProjectID: projectID,
			RootID:    bAtLines.Parts[0].RootID,
			Path:      bAtLines.Parts[0].Path,
			StartLine: 2,
			EndLine:   2,
		}),
	})
	testutil.FailErr(t, "replay B/@assets/notes.txt via @assets/@assets/notes.txt", err)
	if len(bAtReplayed.Fences()) != 1 || !strings.Contains(bAtReplayed.Fences()[0], "line2-B-at-assets-unique") {
		t.Fatalf("replayed B/@assets/notes.txt fence = %v", bAtReplayed.Fences())
	}

	bAtImg, err := promptattach.IngestReferences(deps, promptattach.NewTurnPreviewBudget(caps), []wire.PromptReferencePart{
		apitest.NewPromptReferencePathFile(wire.PromptReferencePathFilePart{
			ProjectID: projectID,
			RootID:    rootID,
			Path:      "./@assets/pic.png",
		}),
	})
	testutil.FailErr(t, "ingest B/@assets/pic.png", err)
	if len(bAtImg.Images) != 1 || !bytes.Equal(bAtImg.Images[0].Bytes, pngAtAssets) {
		t.Fatalf("B/@assets/pic.png bytes did not match")
	}

	for _, wirePath := range []string{"notes.txt", "@assets/notes.txt"} {
		bRootLines, err := promptattach.IngestReferences(deps, promptattach.NewTurnPreviewBudget(caps), []wire.PromptReferencePart{
			apitest.NewPromptReferencePathFile(wire.PromptReferencePathFilePart{
				ProjectID: projectID,
				RootID:    rootID,
				Path:      wirePath,
				StartLine: 2,
				EndLine:   2,
			}),
		})
		testutil.FailErr(t, "ingest B/notes.txt via "+wirePath, err)
		if len(bRootLines.Fences()) != 1 || !strings.Contains(bRootLines.Fences()[0], "line2-B-root-unique") {
			t.Fatalf("B/notes.txt via %q fence = %v", wirePath, bRootLines.Fences())
		}
		if bRootLines.Parts[0].RootID != rootID || bRootLines.Parts[0].Path != "@assets/notes.txt" {
			t.Fatalf("B/notes.txt via %q display part = %+v, want @assets/notes.txt", wirePath, bRootLines.Parts[0])
		}
		if loc := bRootLines.SourceContext().Locations[0]; loc.RootID != rootID || loc.Path != "notes.txt" {
			t.Fatalf("B/notes.txt via %q location = %+v, want notes.txt", wirePath, loc)
		}
	}
}
