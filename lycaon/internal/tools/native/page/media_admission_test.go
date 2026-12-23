package page

import (
	"bytes"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/browser/pagesession"
	"github.com/lycaon/lycaon/internal/browser/renderhandle"
	"github.com/lycaon/lycaon/internal/browserengine"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	attachmentformat "github.com/lycaon/lycaon/internal/promptattach/format"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/visual"
	"github.com/lycaon/lycaon/internal/visualscreen"
)

func TestVideoAdmissionDistinguishesMissingDirectoryEmptyOversizedAndUnsupportedFiles(t *testing.T) {
	root := t.TempDir()
	tc := tools.ToolContext{Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}}}
	for path, content := range map[string]string{"empty.mp4": "", "large.mp4": "12345", "text.txt": "not video"} {
		if err := os.WriteFile(filepath.Join(root, path), []byte(content), 0600); err != nil {
			testutil.FailErr(t, "write video fixture", err)
		}
	}
	if err := os.Mkdir(filepath.Join(root, "directory.mp4"), 0700); err != nil {
		testutil.FailErr(t, "create video directory fixture", err)
	}
	for _, item := range []struct {
		path, code string
		cap        int64
	}{{"missing.mp4", "VIDEO_NOT_FOUND", 100}, {"directory.mp4", "VIDEO_IS_DIRECTORY", 100}, {"empty.mp4", "VIDEO_FORMAT_UNSUPPORTED", 100}, {"large.mp4", "VIDEO_BYTES_EXCEEDED", 2}, {"text.txt", "VIDEO_FORMAT_UNSUPPORTED", 100}} {
		out, err := ViewVideoHandler(ViewVideoDeps{MaxBytes: item.cap})(t.Context(), map[string]any{"path": item.path}, tc)
		var reject *toolrejection.ToolReject
		if out != "" || !errors.As(err, &reject) || reject.Code.String() != item.code || reject.Data["path"] != item.path {
			t.Fatalf("video %s out=%q err=%v", item.path, out, err)
		}
	}
}

func TestImageHandleViewRetainsCommittedRasterRevision(t *testing.T) {
	store := renderhandle.NewStore()
	saved, err := store.Put("session", &renderhandle.RenderHandle{ID: "view", Bytes: []byte("projected raster"), Mime: "text/html", Caption: "caption", Canvas: browser.RenderCanvas{Width: 320, Height: 180}}, 0)
	if err != nil {
		testutil.FailErr(t, "save image render handle", err)
	}
	effect := &tools.ToolInvocationOut{}
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "session"}, Effects: tools.InvocationEffects{Out: effect}}
	raw, err := ViewImageHandler(ViewImageDeps{HandleStore: store})(t.Context(), map[string]any{"handle": "view"}, tc)
	if err != nil || !json.Valid([]byte(raw)) {
		t.Fatalf("view raw=%q err=%v", raw, err)
	}
	if effect.Visual == nil || string(effect.Visual.Bytes) != "projected raster" || effect.Visual.Caption != "caption" || !effect.Visual.Perceive {
		t.Fatalf("lost committed raster=%+v", effect.Visual)
	}
	var response viewImageResult
	if err := json.Unmarshal([]byte(raw), &response); err != nil {
		testutil.FailErr(t, "decode image handle result", err)
	}
	if response.Width != 320 || response.Height != 180 || response.Revision != saved.Revision {
		t.Fatalf("lost image coordinates=%+v", response)
	}
	current, _ := store.Get("session", "view")
	if current.Revision != saved.Revision {
		t.Fatal("view changed render revision")
	}
	raw, err = ViewImageHandler(ViewImageDeps{HandleStore: store})(t.Context(), map[string]any{"handle": "view"}, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "session"}})
	testutil.FailErr(t, "view render handle without invocation effects", err)
	var withoutEffects viewImageResult
	testutil.FailErr(t, "decode render handle without invocation effects", json.Unmarshal([]byte(raw), &withoutEffects))
	if withoutEffects != response {
		t.Fatalf("absent invocation effects changed render result: %+v want %+v", withoutEffects, response)
	}
}

func TestScreenedRasterNormalizationCannotPublishCorruptPixels(t *testing.T) {
	var source bytes.Buffer
	if err := png.Encode(&source, image.NewRGBA(image.Rect(0, 0, 2, 3))); err != nil {
		testutil.FailErr(t, "encode raster fixture", err)
	}
	effect := &tools.ToolInvocationOut{}
	tc := tools.ToolContext{Effects: tools.InvocationEffects{Out: effect}}
	raw, err := renderRasterView(tc, source.Bytes(), "fixture.png", screened{bytes: []byte("corrupt screen output"), mime: "image/png", perception: visualscreen.PerceptionOriginal})
	var reject *toolrejection.ToolReject
	if raw != "" || !errors.As(err, &reject) || reject.Code != policycode.ImageCorrupted || effect.Visual != nil {
		t.Fatalf("corrupt projected raster raw=%q err=%v visual=%+v", raw, err, effect.Visual)
	}
	raw, err = renderRasterView(tc, source.Bytes(), "fixture.png", screened{bytes: source.Bytes(), mime: "image/png", perception: visualscreen.PerceptionOriginal})
	if err != nil || !json.Valid([]byte(raw)) || effect.Visual == nil || !effect.Visual.Projected || !effect.Visual.Perceive {
		t.Fatalf("valid raster raw=%q err=%v visual=%+v", raw, err, effect.Visual)
	}
}

func TestRasterProjectionSupportsAbsentInvocationEffects(t *testing.T) {
	raw, err := renderRasterView(tools.ToolContext{}, visual.TestPNG1x1Bytes(), "fixture.png", screened{bytes: visual.TestPNG1x1Bytes(), mime: "image/png", perception: visualscreen.PerceptionOriginal})
	if err != nil || !json.Valid([]byte(raw)) {
		t.Fatalf("optional effects raster raw=%q err=%v", raw, err)
	}
}

func TestPageCapacityRefusalPreservesSessionAndLivePageCoordinates(t *testing.T) {
	err := capacityReject(&pagesession.CapacityError{Limit: 2, IDs: []string{"first", "second"}}, "session")
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.PageCapReached || reject.Data["session_id"] != "session" || reject.Data["max_pages"] != 2 {
		t.Fatalf("capacity refusal=%v", err)
	}
	ids, ok := reject.Data["live_pages"].([]string)
	if !ok || len(ids) != 2 || ids[0] != "first" || ids[1] != "second" {
		t.Fatalf("lost live pages=%v", reject.Data)
	}
}

func TestRenderRefusesUnsupportedMarkupWithoutCommittingHandle(t *testing.T) {
	store := renderhandle.NewStore()
	for _, item := range []struct {
		args map[string]any
		code string
	}{
		{map[string]any{"markup": "valid text", "mime": "unsupported", "handle": "new"}, "RENDER_MARKUP_INVALID"},
		{map[string]any{"markup": "<p>valid text</p>", "mime": "html", "handle": "new", "fonts": []string{"not-a-catalog-font"}}, "RENDER_KIT_UNKNOWN"},
	} {
		effects := &tools.ToolInvocationOut{}
		raw, err := RenderViewHandler(&browser.Rasterizer{}, nil, store)(t.Context(), item.args, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "session"}, Effects: tools.InvocationEffects{Out: effects}})
		var reject *toolrejection.ToolReject
		if raw != "" || !errors.As(err, &reject) || reject.Code.String() != item.code || len(store.List("session")) != 0 || effects.Visual != nil {
			t.Fatalf("render refusal raw=%q err=%v visual=%+v", raw, err, effects.Visual)
		}
		if item.code == "RENDER_KIT_UNKNOWN" && reject.Data["render_kit_kind"] != "font" {
			t.Fatalf("render refusal lost font facts: %v", reject.Data)
		}
	}
}

func TestVideoSheetProjectionKeepsFrameCoordinatesAndRefusesCorruptPixels(t *testing.T) {
	var source bytes.Buffer
	if err := png.Encode(&source, image.NewRGBA(image.Rect(0, 0, 2, 3))); err != nil {
		testutil.FailErr(t, "encode video sheet fixture", err)
	}
	effect := &tools.ToolInvocationOut{}
	tc := tools.ToolContext{Effects: tools.InvocationEffects{Out: effect}}
	sheet := browser.VideoSheet{Info: browser.VideoInfo{Width: 320, Height: 180, DurationMS: 1000}, Frames: []float64{0, 1000}, Sheet: source.Bytes()}
	raw, err := renderVideoView(t.Context(), ViewVideoDeps{}, tc, viewVideoArgs{Path: "clip.mp4"}, "clip.mp4", "video/mp4", sheet)
	if err != nil {
		testutil.FailErr(t, "project video sheet", err)
	}
	var result viewVideoResult
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		testutil.FailErr(t, "decode video sheet result", err)
	}
	if result.Width != 320 || result.Height != 180 || result.DurationMS != 1000 || len(result.Frames) != 2 || result.Frames[1].AtMS != 1000 || result.Frames[0].Label == result.Frames[1].Label || effect.Visual == nil || !effect.Visual.Perceive || !effect.Visual.Projected {
		t.Fatalf("lost frame projection: result=%+v visual=%+v", result, effect.Visual)
	}
	raw, err = renderVideoView(t.Context(), ViewVideoDeps{}, tools.ToolContext{}, viewVideoArgs{Path: "clip.mp4"}, "clip.mp4", "video/mp4", sheet)
	if err != nil || !json.Valid([]byte(raw)) {
		t.Fatalf("optional effects video raw=%q err=%v", raw, err)
	}
	effect.Visual = nil
	sheet.Sheet = []byte("corrupt decoder pixels")
	raw, err = renderVideoView(t.Context(), ViewVideoDeps{}, tc, viewVideoArgs{Path: "clip.mp4"}, "clip.mp4", "video/mp4", sheet)
	if raw != "" || err == nil || effect.Visual != nil {
		t.Fatalf("corrupt sheet published: raw=%q err=%v visual=%+v", raw, err, effect.Visual)
	}
	original := &browserengine.RejectError{Code: policycode.VideoFormatUnsupported, Data: map[string]any{"reason": "decode"}}
	mapped := videoReject(original, "clip.mp4")
	var reject *toolrejection.ToolReject
	if !errors.As(mapped, &reject) || reject.Code.String() != original.Code.String() || reject.Data["path"] != "clip.mp4" || reject.Data["reason"] != "decode" {
		t.Fatalf("decoder facts lost: %v", mapped)
	}
	if _, exists := original.Data["path"]; exists {
		t.Fatal("mapping mutated decoder facts")
	}
}

func TestWorkspaceImageAdmissionUsesSharedFormatPolicy(t *testing.T) {
	root := t.TempDir()
	tc := tools.ToolContext{Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}}}
	exts := append(attachmentformat.WorkspaceImageExtensions(), ".PNG", ".ico", ".bmp", ".tiff", ".txt", "")
	for _, ext := range exts {
		_, supported := attachmentformat.WorkspaceImageMIME(ext)
		_, err := ViewImageHandler(ViewImageDeps{})(t.Context(), map[string]any{"path": "missing" + ext}, tc)
		reject := toolrejection.AsToolReject(err)
		want := "IMAGE_FORMAT_UNSUPPORTED"
		if supported {
			want = "IMAGE_NOT_FOUND"
		}
		if reject == nil || reject.Code.String() != want {
			t.Fatalf("%s admission = %v, want %s", ext, err, want)
		}
		if !supported && reject.Data["supported_formats"] != strings.Join(attachmentformat.WorkspaceImageExtensions(), ", ") {
			t.Fatalf("viewer advertised different formats: %v", reject.Data)
		}
	}
}

func TestWithheldSVGReportsScreenedTextWithoutAttachingPixels(t *testing.T) {
	source := []byte(`<svg><text>private source text</text></svg>`)
	safe := screened{text: "public <label> & summary", perception: visualscreen.PerceptionWithheld, gap: string(secretmatch.GapEmbeddedReference)}
	effects := &tools.ToolInvocationOut{}
	tc := tools.ToolContext{Effects: tools.InvocationEffects{Out: effects}}
	raw, err := renderSVGView(t.Context(), &browser.Rasterizer{}, tc, source, "diagram.svg", viewImageArgs{}, safe)
	testutil.FailErr(t, "render withheld SVG", err)
	var result viewImageResult
	testutil.FailErr(t, "decode withheld SVG result", json.Unmarshal([]byte(raw), &result))
	if result.Path != "diagram.svg" || result.Format != "svg" || result.SizeBytes != int64(len(source)) || result.Perception != string(visualscreen.PerceptionWithheld) || result.ScreeningGap != safe.gap {
		t.Fatalf("withheld SVG metadata = %+v", result)
	}
	if effects.Visual != nil || result.Text != safe.text || !strings.Contains(raw, safe.text) || strings.Contains(raw, "private source text") {
		t.Fatalf("withheld SVG output = %s, attached visual = %v", raw, effects.Visual != nil)
	}
}
