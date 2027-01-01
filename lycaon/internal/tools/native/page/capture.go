package page

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/contactsheet"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/browser/preview"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/timelinearchive"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// CaptureToolName is the capture_page tool name.
const CaptureToolName = "capture_page"

// captureScope identifies the task tree used for secret matching.
func captureScope(tctx tools.ToolContext) captureprojection.Scope {
	return captureprojection.ScopeFor(tctx.Identity.ProjectID, tctx.Identity.ParentSessionID, tctx.Identity.SessionID)
}

type capturePageArgs struct {
	URL           string                  `json:"url"`
	ProjectDir    string                  `json:"project_dir"`
	Path          string                  `json:"path"`
	ProcessHandle string                  `json:"process_handle"`
	Actions       []browser.CaptureAction `json:"actions"`
	Selector      string                  `json:"selector"`
	Viewport      *captureViewport        `json:"viewport"`
	Wait          string                  `json:"wait"`
	Caption       string                  `json:"caption"`
	Capture       string                  `json:"capture"`
	Routes        []browser.RouteRule     `json:"routes"`
	Record        *browser.RecordOpts     `json:"record"`
	DownloadDir   string                  `json:"download_dir"`
}

type captureViewport struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

type capturePageFrame struct {
	Index          int                   `json:"index"`
	Caption        string                `json:"caption"`
	State          json.RawMessage       `json:"state"`
	Snapshot       json.RawMessage       `json:"snapshot"`
	EvidenceHandle string                `json:"evidence_handle,omitempty"`
	Coverage       *browser.MaskCoverage `json:"coverage,omitempty"`
}

type capturePageResult struct {
	State    json.RawMessage `json:"state"`
	Snapshot json.RawMessage `json:"snapshot"`
	browser.PageEvidence
	RoutesActive  int               `json:"routes_active,omitempty"`
	Mime          string            `json:"mime"`
	Width         int               `json:"width"`
	Height        int               `json:"height"`
	Caption       string            `json:"caption,omitempty"`
	FinalURL      string            `json:"final_url,omitempty"`
	ActionResults []json.RawMessage `json:"action_results,omitempty"`
	Capture       string            `json:"capture,omitempty"`
	// Coverage tells the reader whether the frame's text was fully screened.
	Coverage  *browser.MaskCoverage   `json:"coverage,omitempty"`
	Frames    []capturePageFrame      `json:"frames,omitempty"`
	Timeline  *timelinearchive.Report `json:"timeline,omitempty"`
	Downloads []capturedDownload      `json:"downloads,omitempty"`
	// Hint says what a refused attachment means for the capture.
	Hint string `json:"hint,omitempty"`
}

type pageCapturer interface {
	Capture(context.Context, browser.CaptureRequest) (browser.CaptureResult, error)
}

// CaptureHandler builds the capture_page handler for driving a user's web app.
func CaptureHandler(pool *browser.Pool, bg *bgprocess.Registry, live LivePreview) tools.ToolHandler {
	return captureHandlerWith(&browser.CapturePool{Pool: pool}, bg, live)
}

func captureHandlerWith(cap pageCapturer, bg *bgprocess.Registry, live LivePreview) tools.ToolHandler {
	return func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		in, err := parseCapturePageArgs(args)
		if err != nil {
			return "", err
		}
		in.ProjectDir, err = resolveCaptureProjectDir(ctx, tctx, in.ProjectDir)
		if err != nil {
			return "", err
		}
		downloadDir, err := resolveCaptureDownloadDir(ctx, tctx, in.DownloadDir)
		if err != nil {
			return "", err
		}
		if err := requireCaptureProcess(bg, tctx.Identity.SessionID, in.URL, in.ProcessHandle); err != nil {
			return "", err
		}
		if err := requireLoopbackAuthority(in.URL, tctx); err != nil {
			return "", err
		}
		if err := resolveDriveFixtures(ctx, tctx, in.Routes, in.Actions); err != nil {
			return "", err
		}
		if in.ProjectDir != "" {
			if _, err := browser.ResolveTarget(browser.CaptureRequest{
				ProjectDir: in.ProjectDir, Path: in.Path, Routes: in.Routes,
			}); err != nil {
				return "", mapBrowserReject(err)
			}
		}
		width, height := 0, 0
		if in.Viewport != nil {
			width = in.Viewport.Width
			height = in.Viewport.Height
		}
		req := browser.CaptureRequest{
			URL:            in.URL,
			ProjectDir:     in.ProjectDir,
			Path:           in.Path,
			Actions:        in.Actions,
			Selector:       in.Selector,
			Width:          width,
			Height:         height,
			Wait:           in.Wait,
			Caption:        in.Caption,
			Mode:           in.Capture,
			Routes:         in.Routes,
			CaptureScope:   captureScope(tctx),
			Loopback:       loopbackPolicy(tctx),
			AdmitFile:      admitFile(tctx),
			DownloadDir:    downloadDir.Abs,
			AdmitDownloads: downloadAdmission(tctx, downloadDir),
		}
		if in.Record != nil {
			req.Record = *in.Record
		}
		if live != nil {
			driveID := "drive:" + tctx.Identity.ToolCallID
			if strings.TrimSpace(tctx.Identity.ToolCallID) == "" {
				driveID = "drive:oneshot"
			}
			req.Preview = &browser.CapturePreview{
				Attach: func(held *browser.HeldPage) {
					live.Attach(ctx, preview.AttachOpts{
						ProjectID:          tctx.Identity.ProjectID,
						SessionID:          tctx.Identity.SessionID,
						ParentSessionID:    tctx.Identity.ParentSessionID,
						PageID:             driveID,
						AssistantMessageID: tctx.Invocation.MessageID,
						ToolCallID:         tctx.Identity.ToolCallID,
						Held:               held,
					})
				},
				Action: func(act browser.CaptureAction, result json.RawMessage) {
					live.PublishAction(ctx, tctx.Identity.SessionID, driveID, act, result)
				},
				Driving: func(driving bool) {
					live.PublishDriving(ctx, tctx.Identity.SessionID, driveID, driving)
				},
				Detach: func() {
					live.Detach(ctx, tctx.Identity.SessionID, driveID)
				},
			}
		}
		out, err := cap.Capture(ctx, req)
		if err != nil {
			return "", recordedFailure(ctx, tctx, out, err)
		}
		attachPageVisual(tctx, out)
		notePendingNavigation(tctx, out.PageEvidence)
		frames := make([]capturePageFrame, 0, len(out.Frames))
		for _, fr := range out.Frames {
			frames = append(frames, capturePageFrame{
				Index: fr.Index, Caption: fr.Caption,
				State: fr.State, Snapshot: fr.Snapshot, Coverage: fr.Coverage,
			})
		}
		payload, _ := literaljson.Marshal(capturePageResult{
			State:         out.State,
			Snapshot:      out.Snapshot,
			PageEvidence:  out.PageEvidence,
			RoutesActive:  out.RoutesActive,
			Mime:          out.Mime,
			Width:         out.Width,
			Height:        out.Height,
			Caption:       out.Caption,
			FinalURL:      out.FinalURL,
			ActionResults: out.ActionLog,
			Capture:       captureMode(out.Mime),
			Coverage:      out.Coverage,
			Frames:        frames,
			Timeline:      out.Timeline,
			Downloads:     capturedDownloads(ctx, out.Downloads),
			Hint:          refusedDownloadHint(ctx, out.Downloads),
		})
		return string(payload), nil
	}
}

func captureMode(mime string) string {
	switch mime {
	case contactsheet.FilmstripMime:
		return browser.CaptureModeFilmstrip
	case timelinearchive.Mime:
		return browser.CaptureModeTimeline
	default:
		return browser.CaptureModeScreenshot
	}
}

func parseCapturePageArgs(args map[string]any) (capturePageArgs, error) {
	raw, err := literaljson.Marshal(args)
	if err != nil {
		return capturePageArgs{}, err
	}
	var in capturePageArgs
	if err := json.Unmarshal(raw, &in); err != nil {
		return capturePageArgs{}, err
	}
	in.URL = strings.TrimSpace(in.URL)
	in.ProjectDir = strings.TrimSpace(in.ProjectDir)
	in.Path = strings.TrimSpace(in.Path)
	in.ProcessHandle = strings.TrimSpace(in.ProcessHandle)
	in.Selector = strings.TrimSpace(in.Selector)
	in.Wait = strings.TrimSpace(in.Wait)
	in.Caption = strings.TrimSpace(in.Caption)
	in.Capture = strings.TrimSpace(in.Capture)
	in.DownloadDir = strings.TrimSpace(in.DownloadDir)
	mode, err := browser.NormalizeCaptureMode(in.Capture)
	if err != nil {
		return capturePageArgs{}, mapBrowserReject(err)
	}
	if in.Record != nil && mode != browser.CaptureModeTimeline {
		return capturePageArgs{}, &toolrejection.ToolReject{Code: policycode.CaptureRecordInvalid, Data: map[string]any{"reason": "record_without_timeline", "capture": in.Capture}}
	}
	if in.Record != nil {
		if err := browser.ValidateRecordOpts(*in.Record); err != nil {
			return capturePageArgs{}, mapBrowserReject(err)
		}
	}
	if in.URL == "" && in.ProjectDir == "" {
		return capturePageArgs{}, &toolrejection.ToolReject{Code: policycode.CaptureTargetInvalid, Data: map[string]any{"reason": "missing_target"}}
	}
	if in.URL != "" && in.ProjectDir != "" {
		return capturePageArgs{}, &toolrejection.ToolReject{Code: policycode.CaptureTargetInvalid, Data: map[string]any{"reason": "url_and_project_dir"}}
	}
	if in.Path != "" && in.ProjectDir == "" {
		return capturePageArgs{}, &toolrejection.ToolReject{Code: policycode.CaptureTargetInvalid, Data: map[string]any{"reason": "path_without_project_dir"}}
	}
	if in.ProcessHandle != "" && in.ProjectDir != "" {
		return capturePageArgs{}, &toolrejection.ToolReject{Code: policycode.CaptureTargetInvalid, Data: map[string]any{"reason": "process_handle_with_project_dir"}}
	}
	if in.Path != "" {
		if _, err := browser.JoinStaticEntry(in.Path); err != nil {
			return capturePageArgs{}, mapBrowserReject(err)
		}
	}
	return in, nil
}

// requireCaptureProcess enforces host-tracked process handles for url-mode captures.
// url without process_handle remains allowed for user-started loopback servers.
func requireCaptureProcess(bg *bgprocess.Registry, sessionID, urlStr, handle string) error {
	handle = strings.TrimSpace(handle)
	if handle == "" {
		return nil
	}
	if strings.TrimSpace(urlStr) == "" {
		return &toolrejection.ToolReject{Code: policycode.CaptureTargetInvalid, Data: map[string]any{"reason": "process_handle_without_url"}}
	}
	if bg == nil {
		return &toolrejection.ToolReject{Code: policycode.CaptureProcessNotRunning, Data: map[string]any{"reason": "registry_unavailable", "handle": handle}}
	}
	if err := bg.RequireRunning(sessionID, handle); err != nil {
		code := policycode.CaptureProcessNotRunning
		reason := "not_running"
		if errors.Is(err, bgprocess.ErrProcessNotFound) {
			reason = "not_found"
		}
		return &toolrejection.ToolReject{Code: code, Data: map[string]any{"handle": handle, "reason": reason}}
	}
	return nil
}
