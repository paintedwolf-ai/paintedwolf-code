package page

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/browser/pagesession"
	"github.com/lycaon/lycaon/internal/browser/preview"
	"github.com/lycaon/lycaon/internal/browserengine"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/timelinearchive"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// LivePreview is the optional read-only screencast sink for held pages.
type LivePreview interface {
	Attach(ctx context.Context, opts preview.AttachOpts)
	Claim(ctx context.Context, sessionID, pageID, assistantMessageID, toolCallID string)
	Detach(ctx context.Context, sessionID, pageID string)
	PublishAction(ctx context.Context, sessionID, pageID string, act browser.CaptureAction, result json.RawMessage)
	PublishDriving(ctx context.Context, sessionID, pageID string, driving bool)
}

// Tool names for the page session family.
const (
	OpenToolName     = "page_open"
	ActToolName      = "page_act"
	SnapshotToolName = "page_snapshot"
	CloseToolName    = "page_close"
)

type pageOpenArgs struct {
	URL           string              `json:"url"`
	ProjectDir    string              `json:"project_dir"`
	Path          string              `json:"path"`
	ProcessHandle string              `json:"process_handle"`
	Viewport      *captureViewport    `json:"viewport"`
	Wait          string              `json:"wait"`
	Routes        []browser.RouteRule `json:"routes"`
}

type pageActArgs struct {
	ID      string                  `json:"id"`
	Actions []browser.CaptureAction `json:"actions"`
	Record  *browser.RecordOpts     `json:"record"`
}

type pageSnapshotArgs struct {
	ID       string `json:"id"`
	Selector string `json:"selector"`
	Caption  string `json:"caption"`
}

type pageCloseArgs struct {
	ID       string `json:"id"`
	Snapshot bool   `json:"snapshot"`
	Selector string `json:"selector"`
	Caption  string `json:"caption"`
}

// OpenResult is the page_open tool payload.
type OpenResult struct {
	SourceArtifact  *progress.VerificationArtifact `json:"source_artifact,omitempty"`
	DocumentVersion string                         `json:"document_version,omitempty"`
	ID              string                         `json:"id"`
	FinalURL        string                         `json:"final_url,omitempty"`
	RoutesActive    int                            `json:"routes_active,omitempty"`
	LivePages       []string                       `json:"live_pages"`
	MaxPages        int                            `json:"max_pages"`
}

// pageActResult reports each action and what the page did while they ran.
type pageActResult struct {
	Verification  *progress.VerificationDecision `json:"verification,omitempty"`
	ID            string                         `json:"id"`
	ActionResults []json.RawMessage              `json:"action_results,omitempty"`
	browser.PageEvidence
	RoutesActive int                     `json:"routes_active,omitempty"`
	Timeline     *timelinearchive.Report `json:"timeline,omitempty"`
	// Coverage tells the reader whether the recording's text was fully screened.
	Coverage  *browser.MaskCoverage `json:"coverage,omitempty"`
	LivePages []string              `json:"live_pages"`
}

type pageUniversalResult struct {
	ID       string          `json:"id"`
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
	LivePages     []string          `json:"live_pages"`
	Closed        bool              `json:"closed,omitempty"`
}

// OpenHandler builds the page_open handler. Opening the page already held for a target
// reloads it with the given viewport and routes.
func OpenHandler(pool *browser.Pool, pages *pagesession.Registry, bg *bgprocess.Registry, live LivePreview) tools.ToolHandler {
	return func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		in, err := parsePageOpenArgs(args)
		if err != nil {
			return "", err
		}
		in.ProjectDir, err = resolveCaptureProjectDir(ctx, tctx, in.ProjectDir)
		if err != nil {
			return "", err
		}
		if err := requireCaptureProcess(bg, tctx.Identity.SessionID, in.URL, in.ProcessHandle); err != nil {
			return "", err
		}
		if err := requireLoopbackAuthority(in.URL, tctx); err != nil {
			return "", err
		}
		if err := resolveDriveFixtures(ctx, tctx, in.Routes, nil); err != nil {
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
			width, height = in.Viewport.Width, in.Viewport.Height
		}
		var openingRevision, openingRoot string
		bindSource, _ := args["bind_source"].(bool)
		if bindSource {
			if in.ProjectDir == "" || len(in.Routes) > 0 || in.URL != "" {
				return "", fmt.Errorf("source verification requires an unmodified project-folder mount")
			}
			openingRevision, openingRoot = sourceledger.VerificationState(ctx, tctx.Source.Observations, in.ProjectDir)
		}
		entry, err := reopenHeld(ctx, pages, tctx, in, width, height)
		if err != nil {
			return "", err
		}
		if entry == nil {
			held, err := browser.OpenHeld(ctx, pool, browser.OpenOpts{
				URL: in.URL, ProjectDir: in.ProjectDir, Path: in.Path,
				Width: width, Height: height, Wait: in.Wait, Routes: in.Routes,
				CaptureScope: captureScope(tctx),
				Loopback:     loopbackPolicy(tctx),
				AdmitFile:    admitFile(tctx),
			})
			if err != nil {
				return "", mapBrowserReject(err)
			}
			if entry, err = pages.Open(ctx, tctx.Identity.SessionID, held); err != nil {
				return "", capacityReject(err, tctx.Identity.SessionID)
			}
		}
		if live != nil {
			live.Attach(ctx, preview.AttachOpts{
				ProjectID:          tctx.Identity.ProjectID,
				SessionID:          tctx.Identity.SessionID,
				ParentSessionID:    tctx.Identity.ParentSessionID,
				PageID:             entry.ID,
				AssistantMessageID: tctx.Invocation.MessageID,
				ToolCallID:         tctx.Identity.ToolCallID,
				Held:               entry.Held,
			})
		}
		loader := documentVersion(ctx, entry)
		var artifact *progress.VerificationArtifact
		if bindSource && openingRevision != "" && openingRoot != "" {
			rev, root := sourceledger.VerificationState(ctx, tctx.Source.Observations, in.ProjectDir)
			if rev == openingRevision && root == openingRoot && loader != "" {
				pages.BindDocumentSource(tctx.Identity.SessionID, entry.ID, loader, rev, root, in.ProjectDir)
				artifact = &progress.VerificationArtifact{Kind: progress.VerificationArtifactSourceTree, Identity: root, Version: rev}
			}
		}
		payload, _ := literaljson.Marshal(OpenResult{SourceArtifact: artifact,
			ID: entry.ID, DocumentVersion: loader, FinalURL: entry.Held.CurrentURL(), RoutesActive: len(in.Routes),
			LivePages: pages.List(tctx.Identity.SessionID), MaxPages: pages.MaxPages(),
		})
		return string(payload), nil
	}
}

// reopenHeld reloads the page already held for the target, or returns nil when there is none.
func reopenHeld(ctx context.Context, pages *pagesession.Registry, tctx tools.ToolContext, in pageOpenArgs, width, height int) (*pagesession.Entry, error) {
	target, err := browser.ResolveTarget(browser.CaptureRequest{
		URL: in.URL, ProjectDir: in.ProjectDir, Path: in.Path, Routes: in.Routes,
	})
	if err != nil {
		return nil, nil //nolint:nilerr // An unresolvable target opens fresh and reports its own rejection.
	}
	liveID, ok := pages.FindByTarget(tctx.Identity.SessionID, target)
	if !ok {
		return nil, nil
	}
	entry, err := pages.RequireRunning(tctx.Identity.SessionID, liveID)
	if err != nil || entry == nil || entry.Held == nil {
		return nil, nil //nolint:nilerr // A page that stopped running is replaced by a fresh one.
	}
	limitToCall(entry.Held, tctx)
	if err := entry.Held.Reload(ctx, width, height, in.Wait, in.Routes); err != nil {
		return nil, mapBrowserReject(err)
	}
	return entry, nil
}

func capacityReject(err error, sessionID string) error {
	var capacity *pagesession.CapacityError
	if errors.As(err, &capacity) {
		return &toolrejection.ToolReject{
			Code: policycode.PageCapReached,
			Data: map[string]any{
				"max_pages":     capacity.Limit,
				"live_pages":    capacity.IDs,
				"page_live_ids": capacity.IDs,
				"session_id":    sessionID,
			},
		}
	}
	return err
}

func requirePage(pages *pagesession.Registry, sessionID, id string) (*pagesession.Entry, error) {
	entry, err := pages.RequireRunning(sessionID, id)
	if err != nil {
		return nil, mapPageLifecycleReject(err, id, pages.List(sessionID))
	}
	return entry, nil
}

func mapPageLifecycleReject(err error, id string, open []string) error {
	code := policycode.PageNotFound
	reason := "not_found"
	if errors.Is(err, pagesession.ErrPageNotRunning) {
		code = policycode.PageNotRunning
		reason = "not_running"
	}
	return &toolrejection.ToolReject{Code: code, Data: toolrejection.WithOpenHandles(map[string]any{"id": id, "reason": reason}, open)}
}

// attachPageVisual makes a page result's raster or recording the tool's visual. A timeline
// or filmstrip is perceived as its contact sheet.
func attachPageVisual(tctx tools.ToolContext, out browser.CaptureResult) {
	if tctx.Effects.Out == nil {
		return
	}
	tctx.Effects.Out.Visual = &tools.VisualCapture{
		Mime:      out.Mime,
		Bytes:     append([]byte(nil), out.Bytes...),
		Source:    api.VisualArtifactSourceCapture,
		Caption:   out.Caption,
		Perceive:  true,
		Projected: true,
		Width:     out.Width,
		Height:    out.Height,
	}
}

// mapBrowserReject carries a browser's structured rejection to the tool result.
func mapBrowserReject(err error) error {
	rej := &browserengine.RejectError{}
	if errors.As(err, &rej) {
		return &toolrejection.ToolReject{Code: rej.Code, Data: rej.Data}
	}
	return err
}

// notePendingNavigation says that the page was still loading another document when the
// result was taken.
func notePendingNavigation(tctx tools.ToolContext, evidence browser.PageEvidence) {
	pending := evidence.PendingNavigation
	if pending == nil || tctx.Effects.Out == nil {
		return
	}
	tctx.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) {
		out.Facts = out.Facts.WithFeedback(policycode.PageNavigationPending, map[string]any{
			"navigation_pending": true, "navigation_method": pending.Method, "navigation_url": pending.URL,
		}, nil)
	})
}

// recordedFailure carries a drive's rejection with any recording or completed
// downloads it still produced: the archive becomes the call's visual and the
// rejection names the timeline and downloads so saved files stay visible.
func recordedFailure(ctx context.Context, tctx tools.ToolContext, out browser.CaptureResult, err error) error {
	hasRecording := len(out.Bytes) > 0 && out.Timeline != nil
	hasDownloads := len(out.Downloads) > 0
	if !hasRecording && !hasDownloads {
		return mapBrowserReject(err)
	}
	if hasRecording {
		attachPageVisual(tctx, out)
	}
	rej := &browserengine.RejectError{}
	if !errors.As(err, &rej) {
		if hasDownloads {
			paths := make([]string, 0, len(out.Downloads))
			for _, d := range out.Downloads {
				if d.Path != "" {
					paths = append(paths, d.Path)
				} else if d.SuggestedFilename != "" {
					paths = append(paths, d.SuggestedFilename)
				}
			}
			if len(paths) > 0 {
				return fmt.Errorf("%w (downloads: %s)", err, strings.Join(paths, ", "))
			}
		}
		return err
	}
	data := make(map[string]any, len(rej.Data)+3)
	for k, v := range rej.Data {
		data[k] = v
	}
	if hasRecording {
		data["timeline"], data["recorded"] = out.Timeline, true
	}
	if hasDownloads {
		data["downloads"] = capturedDownloads(ctx, out.Downloads)
	}
	return &toolrejection.ToolReject{Code: rej.Code, Data: data}
}
