package browser

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/browser/designkit"
	"github.com/lycaon/lycaon/internal/browserengine"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
)

func requireBrowserRefusal(t *testing.T, label string, err error, want policycode.Code) {
	t.Helper()
	var rej *browserengine.RejectError
	if !errors.As(err, &rej) || rej.Code != want {
		t.Fatalf("%s = %v, want %s", label, err, want)
	}
}

// Requests the host refuses before any browser starts carry the code of the
// bound they cross.
func TestBrowserRequestsRefusedBeforeLaunchCarryTheirCode(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	writeTestFile(t, filepath.Join(project, "index.html"), "<p>ok</p>")
	brandProject := t.TempDir()
	testutil.FailErr(t, "brand css directory", os.MkdirAll(filepath.Join(brandProject, filepath.FromSlash(designkit.BrandCSSRel())), 0o755))
	tooManySelectors := make([]string, MaxMeasureSelectors+1)
	for i := range tooManySelectors {
		tooManySelectors[i] = "#s" + strings.Repeat("x", i+1)
	}
	tooManyWatch := make([]string, MaxRecordWatch+1)
	for i := range tooManyWatch {
		tooManyWatch[i] = "#w"
	}
	body := strings.Repeat("a", MaxRouteBodyBytes)
	var heavyRoutes []RouteRule
	for range MaxRouteBodiesBytes/MaxRouteBodyBytes + 1 {
		heavyRoutes = append(heavyRoutes, RouteRule{URL: "/api", Status: 200, Body: body})
	}
	rasterize := func(req RasterizeRequest) error {
		_, err := NewRasterizer(t.TempDir(), testRenderBudgets(t)).Rasterize(t.Context(), req)
		return err
	}
	var held *HeldPage
	cases := []struct {
		label string
		err   error
		want  policycode.Code
	}{
		{"url with project_dir", resolveTargetErr(CaptureRequest{URL: "http://127.0.0.1:3000/", ProjectDir: project}), policycode.CaptureTargetInvalid},
		{"path without project_dir", resolveTargetErr(CaptureRequest{URL: "http://127.0.0.1:3000/", Path: "/a"}), policycode.CaptureTargetInvalid},
		{"url without scheme", resolveTargetErr(CaptureRequest{URL: "localhost-3000"}), policycode.CaptureTargetInvalid},
		{"url without host", resolveTargetErr(CaptureRequest{URL: "http:///index.html"}), policycode.CaptureTargetInvalid},
		{"missing project_dir", resolveTargetErr(CaptureRequest{ProjectDir: filepath.Join(project, "missing")}), policycode.CaptureProjectDirMissing},
		{"entry with query", resolveTargetErr(CaptureRequest{ProjectDir: project, Path: "index.html?x=1"}), policycode.CaptureTargetInvalid},
		{"capture fetch without a page", attachErr(t.Context()), policycode.CaptureServeFailed},
		{"empty markup", ValidateMarkup(" ", "html"), policycode.RenderMarkupInvalid},
		{"no measure selectors", measureErr(MeasureRequest{Selectors: []string{" "}}), policycode.MeasureSelectorsRequired},
		{"too many measure selectors", measureErr(MeasureRequest{Selectors: tooManySelectors}), policycode.MeasureSelectorsBounds},
		{"route bodies over the total", ValidateRoutes(heavyRoutes), policycode.CaptureRouteInvalid},
		{"too many watch selectors", ValidateRecordOpts(RecordOpts{Watch: tooManyWatch}), policycode.CaptureRecordInvalid},
		{"empty watch selector", ValidateRecordOpts(RecordOpts{Watch: []string{" "}}), policycode.CaptureRecordInvalid},
		{"filmstrip without a page", filmstripErr(t.Context(), held), policycode.BrowserUnavailable},
		{"record without a page", recordErr(t.Context(), held), policycode.BrowserUnavailable},
		{"timeline without frames", timelineErr(t.Context()), policycode.CaptureRecordEmpty},
		{"too many video frames", videoErr(t.Context()), policycode.VideoFramesBounds},
		{"unknown theme", rasterize(RasterizeRequest{Markup: "<div>ok</div>", Mime: "html", Theme: "no-such-theme"}), policycode.RenderKitUnknown},
		{"unreadable brand css", rasterize(RasterizeRequest{Markup: "<div>ok</div>", Mime: "html", ProjectRoot: brandProject}), policycode.RenderMarkupInvalid},
	}
	for _, tc := range cases {
		requireBrowserRefusal(t, tc.label, tc.err, tc.want)
	}
}

func resolveTargetErr(req CaptureRequest) error {
	_, err := ResolveTarget(req)
	return err
}

func attachErr(ctx context.Context) error {
	_, err := AttachCaptureFetch(ctx, nil, "", nil, nil, nil)
	return err
}

func measureErr(req MeasureRequest) error {
	_, _, err := normalizeMeasureRequest(req)
	return err
}

func filmstripErr(ctx context.Context, h *HeldPage) error {
	_, err := h.Filmstrip(ctx, nil, "", "")
	return err
}

func recordErr(ctx context.Context, h *HeldPage) error {
	_, err := h.Record(ctx, nil, RecordOpts{}, nil)
	return err
}

func timelineErr(ctx context.Context) error {
	_, err := buildTimeline(ctx, nil, timelineInput{})
	return err
}

func videoErr(ctx context.Context) error {
	var pool *Pool
	_, _, err := pool.DecodeVideo(ctx, VideoMedia{}, VideoFrameRequest{Spread: MaxVideoFrames + 1})
	return err
}

func TestAssetPathsThatNameNoFileAreNotFound(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeTestPNG(t, filepath.Join(root, "assets", "logo.png"))
	m := newTestAssetMount(t, root, testRenderBudgets(t))
	for _, urlPath := range []string{"/", "/assets"} {
		_, _, rej := m.serveAsset(urlPath)
		wantAssetReject(t, rej, policycode.RenderAssetNotFound.String())
	}
}
