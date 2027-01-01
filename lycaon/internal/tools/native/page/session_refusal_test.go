package page

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/contactsheet"
	"github.com/lycaon/lycaon/internal/policycode"

	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/browser/pagesession"
	"github.com/lycaon/lycaon/internal/browser/preview"
	"github.com/lycaon/lycaon/internal/browserengine"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/timelinearchive"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestPageToolsRefuseInvalidTargetsAndMissingSessions(t *testing.T) {
	pages := pagesession.NewRegistry(pagesession.Config{MaxPages: 1})
	t.Cleanup(func() { pages.Close(t.Context()) })
	ctx := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "session"}}
	cases := []struct {
		name    string
		handler tools.ToolHandler
		args    map[string]any
		code    string
	}{
		{"open missing target", OpenHandler(nil, pages, nil, nil), map[string]any{}, "CAPTURE_TARGET_INVALID"},
		{"open conflicting target", OpenHandler(nil, pages, nil, nil), map[string]any{"url": "https://example.com", "project_dir": "."}, "CAPTURE_TARGET_INVALID"},
		{"open path without root", OpenHandler(nil, pages, nil, nil), map[string]any{"url": "https://example.com", "path": "index.html"}, "CAPTURE_TARGET_INVALID"},
		{"open process with static root", OpenHandler(nil, pages, nil, nil), map[string]any{"project_dir": ".", "process_handle": "process"}, "CAPTURE_TARGET_INVALID"},
		{"open process unavailable", OpenHandler(nil, pages, nil, nil), map[string]any{"url": "https://example.com", "process_handle": "missing"}, "CAPTURE_PROCESS_NOT_RUNNING"},
		{"act missing id", ActHandler(pages, nil), map[string]any{}, "PAGE_ID_REQUIRED"},
		{"act missing actions", ActHandler(pages, nil), map[string]any{"id": "page"}, "CAPTURE_TARGET_INVALID"},
		{"act missing session", ActHandler(pages, nil), map[string]any{"id": "page", "actions": []any{map[string]any{"type": "click", "selector": "button"}}}, "PAGE_NOT_FOUND"},
		{"snapshot missing id", SnapshotHandler(pages, nil), map[string]any{}, "PAGE_ID_REQUIRED"},
		{"snapshot missing session", SnapshotHandler(pages, nil), map[string]any{"id": "page"}, "PAGE_NOT_FOUND"},
		{"close missing id", CloseHandler(pages, nil), map[string]any{}, "PAGE_ID_REQUIRED"},
		{"close missing session", CloseHandler(pages, nil), map[string]any{"id": "page"}, "PAGE_NOT_FOUND"},
		{"measure missing target", MeasureHandler(nil, pages, nil), map[string]any{}, "CAPTURE_TARGET_INVALID"},
		{"measure held navigation", MeasureHandler(nil, pages, nil), map[string]any{"id": "page", "url": "https://example.com"}, "CAPTURE_TARGET_INVALID"},
		{"measure held selectors", MeasureHandler(nil, pages, nil), map[string]any{"id": "page"}, "MEASURE_SELECTORS_REQUIRED"},
		{"measure missing session", MeasureHandler(nil, pages, nil), map[string]any{"id": "page", "selectors": []string{"body"}}, "PAGE_NOT_FOUND"},
		{"capture missing target", CaptureHandler(nil, nil, nil), map[string]any{}, "CAPTURE_TARGET_INVALID"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := tc.handler(t.Context(), tc.args, ctx)
			var reject *toolrejection.ToolReject
			if out != "" || !errors.As(err, &reject) || reject.Code.String() != tc.code {
				t.Fatalf("out=%q err=%v want=%s", out, err, tc.code)
			}
			if len(pages.List("session")) != 0 {
				t.Fatal("refused operation created a page")
			}
		})
	}
}

func TestRecordedFailurePreservesProjectedEvidenceAndOriginalReject(t *testing.T) {
	original := &browserengine.RejectError{Code: policycode.CaptureTargetInvalid, Data: map[string]any{"reason": "action_failed"}}
	effect := &tools.ToolInvocationOut{}
	ctx := tools.ToolContext{Effects: tools.InvocationEffects{Out: effect}}
	capture := browser.CaptureResult{Mime: contactsheet.FilmstripMime, Bytes: []byte("recording"), Timeline: &timelinearchive.Report{}}
	err := recordedFailure(t.Context(), ctx, capture, original)
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code.String() != original.Code.String() || reject.Data["recorded"] != true || reject.Data["timeline"] != capture.Timeline {
		t.Fatalf("recorded rejection=%v", err)
	}
	if _, exists := original.Data["recorded"]; exists {
		t.Fatal("recording mutated original rejection")
	}
	if effect.Visual == nil || !effect.Visual.Projected || !effect.Visual.Perceive || string(effect.Visual.Bytes) != "recording" {
		t.Fatalf("lost projected recording: %+v", effect.Visual)
	}
	err = recordedFailure(t.Context(), tools.ToolContext{}, capture, original)
	if !errors.As(err, &reject) || reject.Code.String() != original.Code.String() || reject.Data["recorded"] != true || reject.Data["timeline"] != capture.Timeline {
		t.Fatalf("recorded rejection without invocation effects=%v", err)
	}
	capture.Bytes[0] = 'X'
	if string(effect.Visual.Bytes) != "recording" {
		t.Fatal("visual aliases mutable source bytes")
	}
}

type stubCapturer struct {
	out browser.CaptureResult
	err error
}

func (s stubCapturer) Capture(context.Context, browser.CaptureRequest) (browser.CaptureResult, error) {
	return s.out, s.err
}

func TestCapturePageFailureSurfacesCompletedDownloadsWithAndWithoutRecording(t *testing.T) {
	downloaded := []browser.DownloadRecord{{
		URL:               "http://127.0.0.1:8080/report.csv",
		SuggestedFilename: "report.csv",
		State:             browser.DownloadCompleted,
		Path:              "/tmp/downloads/report.csv",
		Bytes:             42,
	}}
	original := &browserengine.RejectError{
		Code: policycode.CaptureTargetInvalid,
		Data: map[string]any{"reason": "later_step_failed"},
	}

	cases := []struct {
		name       string
		out        browser.CaptureResult
		wantRec    bool
		wantVisual bool
	}{
		{
			name: "without recording",
			out:  browser.CaptureResult{Downloads: downloaded},
		},
		{
			name: "with recording",
			out: browser.CaptureResult{
				Mime:      contactsheet.FilmstripMime,
				Bytes:     []byte("recording"),
				Timeline:  &timelinearchive.Report{},
				Downloads: downloaded,
			},
			wantRec:    true,
			wantVisual: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			effect := &tools.ToolInvocationOut{}
			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: "session"},
				Effects:  tools.InvocationEffects{Out: effect},
			}
			handler := captureHandlerWith(stubCapturer{out: tc.out, err: original}, nil, nil)
			res, err := handler(t.Context(), map[string]any{"url": "https://example.com"}, tctx)
			if res != "" {
				t.Fatalf("result = %q, want empty on failure", res)
			}
			var reject *toolrejection.ToolReject
			if !errors.As(err, &reject) {
				t.Fatalf("err = %v, want *toolrejection.ToolReject", err)
			}
			gotDownloads, ok := reject.Data["downloads"].([]capturedDownload)
			if !ok || len(gotDownloads) != 1 || gotDownloads[0].Path != "/tmp/downloads/report.csv" {
				t.Fatalf("reject.Data[downloads] = %#v, want %+v", reject.Data["downloads"], downloaded)
			}
			if _, mutated := original.Data["downloads"]; mutated {
				t.Fatal("failure mutated original rejection Data")
			}
			if tc.wantRec && reject.Data["recorded"] != true {
				t.Fatalf("expected recorded=true in reject.Data: %#v", reject.Data)
			}
			if tc.wantVisual && effect.Visual == nil {
				t.Fatal("expected projected visual when recording is present")
			}
		})
	}
}

func TestPageOperationsReportUnavailableBrowserBeforeCreatingSessionState(t *testing.T) {
	pages := pagesession.NewRegistry(pagesession.Config{MaxPages: 1})
	t.Cleanup(func() { pages.Close(t.Context()) })
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "session"}}
	live := &silentPreview{}
	for _, item := range []struct {
		handle tools.ToolHandler
		args   map[string]any
	}{
		{OpenHandler(nil, pages, nil, live), map[string]any{"url": "https://example.com", "viewport": map[string]any{"width": 320, "height": 180}}},
		{CaptureHandler(nil, nil, live), map[string]any{"url": "https://example.com", "viewport": map[string]any{"width": 320, "height": 180}, "capture": "timeline", "record": map[string]any{"tail_ms": 1}}},
		{MeasureHandler(nil, pages, nil), map[string]any{"url": "https://example.com", "selectors": []string{"body"}, "viewport": map[string]any{"width": 320, "height": 180}}},
	} {
		out, err := item.handle(t.Context(), item.args, tc)
		var reject *toolrejection.ToolReject
		if out != "" || !errors.As(err, &reject) || reject.Code != policycode.BrowserUnavailable {
			t.Fatalf("browser absence out=%q err=%v", out, err)
		}
		if len(pages.List("session")) != 0 || live.called {
			t.Fatal("unavailable browser created page or preview")
		}
	}
}

type silentPreview struct{ called bool }

func (p *silentPreview) Attach(context.Context, preview.AttachOpts)            { p.called = true }
func (p *silentPreview) Claim(context.Context, string, string, string, string) { p.called = true }
func (p *silentPreview) Detach(context.Context, string, string)                { p.called = true }
func (p *silentPreview) PublishAction(context.Context, string, string, browser.CaptureAction, json.RawMessage) {
	p.called = true
}
func (p *silentPreview) PublishDriving(context.Context, string, string, bool) { p.called = true }

func TestPageOpenRefusesProjectRootEscapeBeforeBrowserAccess(t *testing.T) {
	tc := tools.ToolContext{Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: t.TempDir(), IsPrimary: true}}}}
	out, err := OpenHandler(nil, nil, nil, nil)(t.Context(), map[string]any{"project_dir": ".."}, tc)
	var reject *toolrejection.ToolReject
	if out != "" || !errors.As(err, &reject) || reject.Code != policycode.CaptureNavigationDenied || reject.Data["capture_project_escape"] != true {
		t.Fatalf("project escape out=%q err=%v", out, err)
	}
}

func TestPageToolsRefuseMissingStaticEntryBeforeBrowserAccess(t *testing.T) {
	pages := pagesession.NewRegistry(pagesession.Config{MaxPages: 1})
	t.Cleanup(func() { pages.Close(t.Context()) })
	root := t.TempDir()
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "session"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}},
	}
	for _, item := range []struct {
		name      string
		handle    tools.ToolHandler
		args      map[string]any
		wantEntry string
	}{
		{"page_open missing root index", OpenHandler(nil, pages, nil, nil), map[string]any{"project_dir": "."}, "index.html"},
		{"page_open missing explicit path", OpenHandler(nil, pages, nil, nil), map[string]any{"project_dir": ".", "path": "board.html"}, "board.html"},
		{"capture_page missing root index", CaptureHandler(nil, nil, nil), map[string]any{"project_dir": "."}, "index.html"},
		{"measure_page missing root index", MeasureHandler(nil, pages, nil), map[string]any{"project_dir": ".", "selectors": []string{"body"}}, "index.html"},
	} {
		t.Run(item.name, func(t *testing.T) {
			out, err := item.handle(t.Context(), item.args, tc)
			var reject *toolrejection.ToolReject
			if out != "" || !errors.As(err, &reject) || reject.Code != policycode.CaptureStaticEntryMissing || reject.Data["entry"] != item.wantEntry {
				t.Fatalf("out=%q err=%v want CAPTURE_STATIC_ENTRY_MISSING entry=%q", out, err, item.wantEntry)
			}
		})
	}
}

// A capture that breaks without a refusal code still names the files it saved.
func TestCapturePageNamesSavedFilesWhenTheBrowserBreaks(t *testing.T) {
	broken := errors.New("browser went away")
	out := browser.CaptureResult{Downloads: []browser.DownloadRecord{
		{SuggestedFilename: "saved.csv", State: browser.DownloadCompleted, Path: "/tmp/downloads/saved.csv"},
		{SuggestedFilename: "named-only.csv", State: browser.DownloadCompleted},
	}}
	handler := captureHandlerWith(stubCapturer{out: out, err: broken}, nil, nil)
	_, err := handler(t.Context(), map[string]any{"url": "https://example.com"}, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "session"}})
	if !errors.Is(err, broken) || !strings.Contains(err.Error(), "/tmp/downloads/saved.csv") || !strings.Contains(err.Error(), "named-only.csv") {
		t.Fatalf("error = %v, want the cause and both files", err)
	}
}
