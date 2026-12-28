package page

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/browser/renderhandle"
	"github.com/lycaon/lycaon/internal/browserengine"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestVisualInspectionWorkflowSemantics(t *testing.T) {
	t.Parallel()
	store := renderhandle.NewStore()

	// 1. Markup with handle but missing mime is rejected with missing_mime.
	_, err := resolveEffectiveRender(renderViewArgs{
		Handle:   "cmd-palette-chrome",
		Markup:   `<div class="kit-surface">hello</div>`,
		Theme:    "dark",
		Viewport: &renderViewport{Width: 320, Height: 200, Scale: 2},
	}, "sess-1", store)
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.ToolArgsInvalid || reject.Data["reason"] != "missing_mime" {
		t.Fatalf("missing mime err = %v, want TOOL_ARGS_INVALID reason=missing_mime", err)
	}

	// 2. Markup with explicit mime and viewport.scale succeeds and preserves scale.
	eff, err := resolveEffectiveRender(renderViewArgs{
		Handle:   "cmd-palette-chrome",
		Markup:   `<div class="kit-surface" stroke-width="1.5">hello</div>`,
		Mime:     "text/html",
		Theme:    "dark",
		Viewport: &renderViewport{Width: 320, Height: 200, Scale: 2},
	}, "sess-1", store)
	testutil.FailErr(t, "resolve render with mime and scale", err)
	if eff.mime != "text/html" || eff.width != 320 || eff.height != 200 || eff.scale != 2 || eff.theme != "dark" {
		t.Fatalf("resolved render = %+v, want mime=text/html 320x200 scale=2 dark", eff)
	}

	// 3. Surgical patch preserves stored mime, theme, and viewport.scale while updating markup.
	pngBytes := []byte("\x89PNG\r\n\x1a\nfixture-cached-raster")
	saved, err := store.Put("sess-1", &renderhandle.RenderHandle{
		ID:       "cmd-palette-chrome",
		Markup:   eff.markup,
		Mime:     eff.mime,
		Theme:    eff.theme,
		Viewport: renderhandle.ViewportConfig{Width: eff.width, Height: eff.height, Scale: eff.scale},
		Bytes:    pngBytes,
		Canvas:   renderhandle.Dimensions{Width: 640, Height: 400},
	}, 0)
	testutil.FailErr(t, "store rendered handle", err)

	patched, err := resolveEffectiveRender(renderViewArgs{
		Handle:     "cmd-palette-chrome",
		OldString:  `stroke-width="1.5"`,
		NewString:  `stroke-width="2"`,
		ReplaceAll: true,
	}, "sess-1", store)
	testutil.FailErr(t, "resolve surgical patch", err)
	if !strings.Contains(patched.markup, `stroke-width="2"`) || patched.mime != "text/html" || patched.scale != 2 || patched.base != saved.Revision {
		t.Fatalf("patched render = %+v, want updated markup with preserved mime/scale/revision", patched)
	}

	// 4. view_image by handle returns cached handle bytes without re-rasterizing even when scale is passed.
	view := ViewImageHandler(ViewImageDeps{HandleStore: store})
	outDefault := &tools.ToolInvocationOut{}
	_, err = view(t.Context(), map[string]any{"handle": "cmd-palette-chrome"}, tools.ToolContext{
		Identity: tools.ToolIdentity{SessionID: "sess-1"},
		Effects:  tools.ToolEffects{Out: outDefault},
	})
	testutil.FailErr(t, "view_image by handle without scale", err)

	outScaled := &tools.ToolInvocationOut{}
	_, err = view(t.Context(), map[string]any{"handle": "cmd-palette-chrome", "scale": 2.0}, tools.ToolContext{
		Identity: tools.ToolIdentity{SessionID: "sess-1"},
		Effects:  tools.ToolEffects{Out: outScaled},
	})
	testutil.FailErr(t, "view_image by handle with scale", err)

	if outDefault.Visual == nil || outScaled.Visual == nil {
		t.Fatalf("view_image omitted visual capture: default=%v scaled=%v", outDefault.Visual, outScaled.Visual)
	}
	if !bytes.Equal(outDefault.Visual.Bytes, pngBytes) || !bytes.Equal(outScaled.Visual.Bytes, pngBytes) {
		t.Fatalf("view_image handle bytes diverged from cached raster")
	}
}

func TestMeasureSelectorEmptyHeldVsFreshGuidance(t *testing.T) {
	t.Parallel()
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load stock hint config", err)

	rawReject := browserengine.Reject(policycode.MeasureSelectorEmpty, map[string]any{
		"selector":         "#missing-target",
		"measure_selector": "#missing-target",
		"count":            0,
	})

	heldErr := mapMeasureReject(rawReject, "page-held-42")
	var heldReject *toolrejection.ToolReject
	if !errors.As(heldErr, &heldReject) || heldReject.Code != policycode.MeasureSelectorEmpty {
		t.Fatalf("held reject = %v, want MEASURE_SELECTOR_EMPTY", heldErr)
	}
	if heldReject.Data["capture_held_target"] != true || heldReject.Data["measure_page_id"] != "page-held-42" {
		t.Fatalf("held reject data = %+v, want capture_held_target=true measure_page_id=page-held-42", heldReject.Data)
	}

	freshErr := mapMeasureReject(rawReject, "")
	var freshReject *toolrejection.ToolReject
	if !errors.As(freshErr, &freshReject) || freshReject.Code != policycode.MeasureSelectorEmpty {
		t.Fatalf("fresh reject = %v, want MEASURE_SELECTOR_EMPTY", freshErr)
	}
	if freshReject.Data["capture_held_target"] != false || freshReject.Data["measure_page_id"] != "" {
		t.Fatalf("fresh reject data = %+v, want capture_held_target=false measure_page_id=\"\"", freshReject.Data)
	}

	nextSteps := func(_ context.Context, code string, data map[string]any) string {
		if code != policycode.MeasureSelectorEmpty.String() {
			return ""
		}
		if held, _ := data["capture_held_target"].(bool); !held {
			return ""
		}
		id, _ := data["measure_page_id"].(string)
		return "Inspect page_snapshot(id=" + id + ") on that same ID."
	}

	heldMsg := guidance.EnvelopeHintMessage(t.Context(), cfg, nextSteps, heldReject.Code.String(), heldReject.Data)
	freshMsg := guidance.EnvelopeHintMessage(t.Context(), cfg, nextSteps, freshReject.Code.String(), freshReject.Data)

	if !strings.Contains(heldMsg, "page-held-42") || !strings.Contains(heldMsg, "page_snapshot(id=page-held-42)") {
		t.Fatalf("held guidance did not preserve held page ID and next steps:\n%s", heldMsg)
	}
	if strings.Contains(freshMsg, "page-held-42") || strings.Contains(freshMsg, "page_snapshot(") {
		t.Fatalf("fresh guidance invented a held page ID or held next step:\n%s", freshMsg)
	}
	if heldMsg == freshMsg {
		t.Fatalf("held and fresh guidance rendered identically:\n%s", heldMsg)
	}
}
