package promptattach_test

import (
	"archive/zip"
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/promptattach"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/api/apitest"
)

const pptxMIME = "application/vnd.openxmlformats-officedocument.presentationml.presentation"

func syntheticTwoSlidePPTX(t *testing.T, slide1Text, slide2Text string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	files := map[string]string{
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
  <p:cSld><p:spTree><p:sp><p:txBody><a:bodyPr/><a:lstStyle/><a:p><a:r><a:t>` + slide1Text + `</a:t></a:r></a:p></p:txBody></p:sp></p:spTree></p:cSld>
</p:sld>`,
		"ppt/slides/slide2.xml": `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<p:sld xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main">
  <p:cSld><p:spTree><p:sp><p:txBody><a:bodyPr/><a:lstStyle/><a:p><a:r><a:t>` + slide2Text + `</a:t></a:r></a:p></p:txBody></p:sp></p:spTree></p:cSld>
</p:sld>`,
	}
	for name, content := range files {
		w, err := zw.Create(name)
		testutil.FailErr(t, "create pptx entry "+name, err)
		_, err = w.Write([]byte(content))
		testutil.FailErr(t, "write pptx entry "+name, err)
	}
	testutil.FailErr(t, "close pptx zip", zw.Close())
	return buf.Bytes()
}

// Paired document payload + path-file reference puts extracted slide 2 text into
// model input before any tool reads the repository file.
func TestRepoPPTXDocumentPayloadAndReferenceIncludeSlide2InModelInput(t *testing.T) {
	t.Parallel()
	const uniqueSlide2 = "UNIQUE_SLIDE_2_MARKER_CA03_9F4B"
	store, caps := attachFixture(t)
	pptxBytes := syntheticTwoSlidePPTX(t, "Slide One Title", uniqueSlide2)

	receipt := upload(t, store, caps, "deck.pptx", pptxMIME, pptxBytes)
	if receipt.Kind != "document" || receipt.MIME != pptxMIME {
		t.Fatalf("receipt = %+v, want document with %s", receipt, pptxMIME)
	}

	previewBudget := promptattach.NewTurnPreviewBudget(caps)
	ingested, err := promptattach.IngestAttachments(
		context.Background(),
		store,
		caps,
		previewBudget,
		nil,
		[]wire.PromptAttachmentPart{{BlobID: receipt.BlobID}},
	)
	testutil.FailErr(t, "ingest pptx attachment", err)

	refResult, err := promptattach.IngestReferences(
		promptattach.ReferenceDeps{
			SessionProjectID: "proj-1",
			ResolvePath: func(projectID, rootID, rel string) (string, wire.NavigationTarget, error) {
				if projectID != "proj-1" || rootID != "root-a" || rel != "slides/deck.pptx" {
					t.Fatalf("ResolvePath(%q, %q, %q)", projectID, rootID, rel)
				}
				return rel, wire.NavigationTarget{ProjectID: projectID, RootID: rootID, Path: rel}, nil
			},
			ReadLines: func(string, string, string, int, int) (string, error) {
				t.Fatalf("whole-file path reference must not read lines")
				return "", nil
			},
		},
		previewBudget,
		[]wire.PromptReferencePart{apitest.NewPromptReferencePathFile(wire.PromptReferencePathFilePart{
			ProjectID: "proj-1",
			RootID:    "root-a",
			Path:      "slides/deck.pptx",
		})},
	)
	testutil.FailErr(t, "ingest pptx path-file reference", err)

	modelInput := promptattach.JoinUserText("Summarize slide 2.", ingested.Fences())
	modelInput = promptattach.JoinUserText(modelInput, refResult.Fences())

	if !strings.Contains(modelInput, uniqueSlide2) {
		t.Fatalf("model input missing extracted slide 2 text %q:\n%s", uniqueSlide2, modelInput)
	}
	if !strings.Contains(modelInput, "[User attached file: slides/deck.pptx]") {
		t.Fatalf("model input missing path-file provenance:\n%s", modelInput)
	}
	if strings.Contains(strings.Join(refResult.Fences(), "\n"), uniqueSlide2) {
		t.Fatalf("path-file reference alone should defer reading, not carry slide 2 text")
	}
	if len(refResult.Parts) != 1 || refResult.Parts[0].RootID != "root-a" || refResult.Parts[0].Path != "slides/deck.pptx" {
		t.Fatalf("reference part identity = %+v", refResult.Parts)
	}
}
