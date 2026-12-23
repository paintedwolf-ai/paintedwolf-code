package page

import (
	"context"
	"encoding/json"
	"github.com/lycaon/lycaon/internal/progress"
	"strings"

	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/browser/pagesession"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/timelinearchive"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// ActHandler builds the page_act handler. With record, the drive is also recorded as a
// timeline the model perceives as its contact sheet.
func ActHandler(pages *pagesession.Registry, live LivePreview, objectives ...progress.Store) tools.ToolHandler {
	return func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		in, err := parsePageActArgs(args)
		if err != nil {
			return "", err
		}
		if err := resolveDriveFixtures(ctx, tctx, nil, in.Actions); err != nil {
			return "", err
		}
		if live != nil {
			live.Claim(ctx, tctx.Identity.SessionID, in.ID, tctx.Invocation.MessageID, tctx.Identity.ToolCallID)
		}
		entry, err := requirePage(pages, tctx.Identity.SessionID, in.ID)
		if err != nil {
			return "", err
		}
		entry.Held.SetLoopbackPolicy(loopbackPolicy(tctx))
		if live != nil {
			live.PublishDriving(ctx, tctx.Identity.SessionID, in.ID, true)
			defer live.PublishDriving(ctx, tctx.Identity.SessionID, in.ID, false)
		}
		onAction := func(act browser.CaptureAction, raw json.RawMessage) {
			if live != nil {
				live.PublishAction(ctx, tctx.Identity.SessionID, in.ID, act, raw)
			}
		}
		var objective *pageTransition
		if id, _ := args["objective_id"].(string); id != "" {
			objective, err = prepareTransition(ctx, objectives, pages, tctx, entry, id, in.Actions)
			if err != nil {
				return "", err
			}
		}
		result := pageActResult{ID: in.ID}
		if in.Record != nil {
			rec, err := entry.Held.Record(ctx, in.Actions, *in.Record, onAction)
			recorded := browser.CaptureResult{
				Mime: timelinearchive.Mime, Bytes: rec.Archive, Width: entry.Held.Width, Height: entry.Held.Height,
				Coverage: rec.Coverage, Timeline: rec.Report(),
			}
			if err != nil {
				return "", recordedFailure(tctx, recorded, err)
			}
			attachPageVisual(tctx, recorded)
			result.ActionResults, result.PageEvidence, result.RoutesActive = rec.Results, rec.Evidence, rec.RoutesActive
			result.Timeline, result.Coverage = recorded.Timeline, rec.Coverage
		} else {
			ctx, cancel := context.WithTimeout(ctx, browser.RasterizeTimeout)
			defer cancel()
			report, err := entry.Held.Act(ctx, in.Actions, onAction)
			if err != nil {
				return "", mapBrowserReject(err)
			}
			result.ActionResults, result.PageEvidence, result.RoutesActive = report.Results, report.Evidence, report.RoutesActive
		}
		if objective != nil {
			result.Verification, err = objective.finish(ctx)
			if err != nil {
				return "", err
			}
		}
		result.LivePages = pages.List(tctx.Identity.SessionID)
		payload, _ := literaljson.Marshal(result)
		return string(payload), nil
	}
}

type pageSnapshotCaptureFunc func(ctx context.Context, entry *pagesession.Entry, opts browser.SnapshotOpts) (browser.CaptureResult, error)

// SnapshotHandler builds the page_snapshot handler.
func SnapshotHandler(pages *pagesession.Registry, live LivePreview) tools.ToolHandler {
	return snapshotHandlerWith(pages, live, func(ctx context.Context, entry *pagesession.Entry, opts browser.SnapshotOpts) (browser.CaptureResult, error) {
		return entry.Held.Snapshot(ctx, opts)
	})
}

func snapshotHandlerWith(pages *pagesession.Registry, live LivePreview, capture pageSnapshotCaptureFunc) tools.ToolHandler {
	return func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		in, err := parsePageSnapshotArgs(args)
		if err != nil {
			return "", err
		}
		saveAs, hasSaveAs, saveErr := tools.SaveAsArg(args)
		if saveErr != nil {
			return "", saveErr
		}
		if hasSaveAs {
			effect, replayed, preErr := tools.PreflightSaveAs(ctx, tctx, SnapshotToolName, saveAs)
			if preErr != nil {
				return "", preErr
			}
			if replayed != nil {
				return tools.FormatReplayedSaveAs(replayed)
			}
			saveAs = effect.RelPath
		}
		if live != nil {
			live.Claim(ctx, tctx.Identity.SessionID, in.ID, tctx.Invocation.MessageID, tctx.Identity.ToolCallID)
		}
		entry, err := requirePage(pages, tctx.Identity.SessionID, in.ID)
		if err != nil {
			return "", err
		}
		entry.Held.SetLoopbackPolicy(loopbackPolicy(tctx))
		out, err := capture(ctx, entry, browser.SnapshotOpts{Selector: in.Selector, Caption: in.Caption})
		if err != nil {
			return "", mapBrowserReject(err)
		}
		// Single capture preserves visual receipt on tctx.Effects.Out.Visual
		// whether returned inline or exported via save_as.
		attachPageVisual(tctx, out)
		result := universalResult(in.ID, out, in.Caption)
		result.LivePages = pages.List(tctx.Identity.SessionID)
		payload, _ := literaljson.Marshal(result)
		if hasSaveAs {
			var urls []string
			if u := strings.TrimSpace(out.FinalURL); u != "" {
				urls = []string{u}
			}
			origin := scratchexport.OriginInput{
				Custody:           scratchexport.CustodyExternal,
				ExternalUntrusted: true,
				SourceTool:        SnapshotToolName,
				SourceURLs:        urls,
				ExactMappingValid: false,
			}
			meta := map[string]any{
				"id":         in.ID,
				"final_url":  out.FinalURL,
				"mime":       out.Mime,
				"width":      out.Width,
				"height":     out.Height,
				"live_pages": result.LivePages,
			}
			if result.RoutesActive > 0 {
				meta["routes_active"] = result.RoutesActive
			}
			if result.Closed {
				meta["closed"] = true
			}
			return tools.PublishSingleJSONResponse(ctx, tctx, saveAs, string(payload), origin, meta, tools.SingleJSONExportFacts{})
		}
		return string(payload), nil
	}
}

// CloseHandler builds the page_close handler.
func CloseHandler(pages *pagesession.Registry, live LivePreview) tools.ToolHandler {
	return func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		in, err := parsePageCloseArgs(args)
		if err != nil {
			return "", err
		}
		if live != nil {
			live.Claim(ctx, tctx.Identity.SessionID, in.ID, tctx.Invocation.MessageID, tctx.Identity.ToolCallID)
		}
		entry, err := requirePage(pages, tctx.Identity.SessionID, in.ID)
		if err != nil {
			return "", err
		}
		entry.Held.SetLoopbackPolicy(loopbackPolicy(tctx))
		result := pageUniversalResult{ID: in.ID}
		if in.Snapshot {
			out, serr := entry.Held.Snapshot(ctx, browser.SnapshotOpts{Selector: in.Selector, Caption: in.Caption})
			if serr != nil {
				return "", mapBrowserReject(serr)
			}
			attachPageVisual(tctx, out)
			result = universalResult(in.ID, out, in.Caption)
		}
		if err := pages.ClosePage(ctx, tctx.Identity.SessionID, in.ID); err != nil {
			return "", mapPageLifecycleReject(err, in.ID)
		}
		result.Closed = true
		result.LivePages = pages.List(tctx.Identity.SessionID)
		payload, _ := literaljson.Marshal(result)
		return string(payload), nil
	}
}

func universalResult(id string, out browser.CaptureResult, caption string) pageUniversalResult {
	return pageUniversalResult{
		ID: id, State: out.State, Snapshot: out.Snapshot, PageEvidence: out.PageEvidence,
		RoutesActive: out.RoutesActive, Mime: out.Mime, Width: out.Width, Height: out.Height,
		Caption: strings.TrimSpace(caption), FinalURL: out.FinalURL,
	}
}
