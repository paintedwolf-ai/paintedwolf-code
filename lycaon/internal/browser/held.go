package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"

	"github.com/lycaon/lycaon/internal/browserengine"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/timelinearchive"
)

// HeldPage is a live CDP page kept open across tool calls. It has its own browser
// context, so cookies and storage persist for this page and are shared with no other.
type HeldPage struct {
	Page         *rod.Page
	Mount        *CaptureFetch
	proxy        *loopbackProxy
	Evidence     *pageEvidence
	drive        *pageDrive
	Origin       string
	TargetURL    string
	urlMu        sync.RWMutex
	liveURL      *string
	RootDir      string
	Width        int
	Height       int
	WaitIdle     bool
	Projector    *captureprojection.Projector
	CaptureScope captureprojection.Scope
	downloads    *pageDownloads
}

// OpenOpts opens a held page (navigate + driver inject + initial idle).
type OpenOpts struct {
	URL          string
	ProjectDir   string
	Path         string
	Width        int
	Height       int
	Wait         string
	Routes       []RouteRule
	CaptureScope captureprojection.Scope
	Loopback     LoopbackPolicy
	// AdmitFile decides about each file served from ProjectDir.
	AdmitFile AdmitFile
	// DownloadDir is the user-chosen destination for attachments; empty denies downloads.
	DownloadDir string
	// AdmitDownloads reviews the attachments at their final paths before any
	// file appears there.
	AdmitDownloads AdmitDownloads
}

// SnapshotOpts configures one settled screenshot of a held page.
type SnapshotOpts struct {
	Selector string
	Caption  string
}

// NormalizeViewport enforces device-frame bounds.
func NormalizeViewport(width, height int) (int, int, error) {
	if width <= 0 {
		width = DefaultViewportWidth
	}
	if height <= 0 {
		height = DefaultViewportHeight
	}
	if width < MinViewportDim || height < MinViewportDim ||
		width > MaxViewportDim || height > MaxViewportDim {
		return 0, 0, browserengine.Reject(policycode.CaptureViewportBounds, map[string]any{
			"width":          width,
			"height":         height,
			"min_edge":       MinViewportDim,
			"max_edge":       MaxViewportDim,
			"viewport_width": width, "viewport_height": height,
			"viewport_min_edge": MinViewportDim, "viewport_max_edge": MaxViewportDim,
		})
	}
	return width, height, nil
}

// OpenHeld resolves the target, creates a page, mounts fetch, navigates, and waits idle.
func OpenHeld(ctx context.Context, pool *Pool, opts OpenOpts) (*HeldPage, error) {
	if pool == nil {
		return nil, browserengine.Reject(policycode.BrowserUnavailable, map[string]any{"reason": "nil_pool"})
	}
	width, height, err := NormalizeViewport(opts.Width, opts.Height)
	if err != nil {
		return nil, err
	}
	if err := ValidateRoutes(opts.Routes); err != nil {
		return nil, err
	}
	target, err := resolveCaptureTarget(CaptureRequest{
		URL: opts.URL, ProjectDir: opts.ProjectDir, Path: opts.Path, Routes: opts.Routes,
	})
	if err != nil {
		return nil, err
	}
	var proxy *loopbackProxy
	proxyAddr := ""
	if opts.Loopback.Enforced {
		var perr error
		proxy, perr = startLoopbackProxy(ctx, opts.Loopback)
		if perr != nil {
			return nil, browserengine.Reject(policycode.CaptureServeFailed, map[string]any{"reason": "loopback_proxy", "detail": perr.Error()})
		}
		proxyAddr = proxy.Addr()
	}
	page, staging, err := pool.newPageWithProxy(ctx, width, height, proxyAddr, opts.DownloadDir != "")
	if err != nil {
		_ = proxy.Close()
		return nil, err
	}
	downloads := watchDownloads(ctx, page, staging, pool.holdRoot, opts.DownloadDir, opts.AdmitDownloads)
	projector := pool.captureProjector()
	evidence := attachPageEvidence(ctx, page, projector, opts.CaptureScope)
	drive := newPageDrive(newRouteTable(opts.Routes))
	mount, merr := AttachCaptureFetch(ctx, page, target.RootDir, drive.routes, evidence, opts.AdmitFile, opts.Loopback)
	if merr != nil {
		_ = closePage(ctx, page)
		_ = proxy.Close()
		return nil, merr
	}
	ctx, cancel := pageOperationContext(ctx, page, RasterizeTimeout)
	defer cancel()
	op := page.Context(ctx)
	if err := navigateInject(ctx, op, target.URL, target.Origin); err != nil {
		_ = mount.Close(ctx)
		_ = closePage(ctx, page)
		_ = proxy.Close()
		return nil, err
	}
	waitMode := strings.TrimSpace(opts.Wait)
	if waitMode == "" {
		waitMode = DefaultWaitIdle
	}
	idle := waitMode == "idle"
	waitIdleQuiet(op, evidence, idle)
	if err := op.GetContext().Err(); err != nil {
		_ = mount.Close(ctx)
		_ = closePage(ctx, page)
		_ = proxy.Close()
		return nil, err
	}
	held := &HeldPage{
		Page: page, Mount: mount, proxy: proxy, Evidence: evidence, drive: drive,
		Origin: target.Origin, TargetURL: target.URL, RootDir: target.RootDir,
		Width: width, Height: height, WaitIdle: idle,
		Projector: projector, CaptureScope: opts.CaptureScope, downloads: downloads,
	}
	if _, err := held.captureURL(op); err != nil {
		_ = held.Close(ctx)
		return nil, err
	}
	return held, nil
}

// CurrentURL returns the live address observed on the page after navigation,
// falling back to TargetURL before a live page address is available.
func (h *HeldPage) CurrentURL() string {
	if h == nil {
		return ""
	}
	h.urlMu.RLock()
	defer h.urlMu.RUnlock()
	if h.liveURL == nil {
		return h.TargetURL
	}
	return *h.liveURL
}

// syncLiveURL reads the live page address from CDP and updates h.liveURL.
// It is the single writer for the held page's observed address.
func (h *HeldPage) syncLiveURL(page *rod.Page) string {
	if h == nil {
		return ""
	}
	var address string
	if page != nil {
		if info, err := PageInfo(page); err == nil && info != nil {
			address = strings.TrimSpace(info.URL)
		}
	}
	h.urlMu.Lock()
	h.liveURL = &address
	h.urlMu.Unlock()
	return address
}

func (h *HeldPage) captureURL(page *rod.Page) (string, error) {
	address := h.syncLiveURL(page)
	if address == "" {
		return "", browserengine.Reject(policycode.BrowserUnavailable, map[string]any{"reason": "page_address"})
	}
	if !SameOrigin(h.Origin, address) && !strings.HasPrefix(address, "about:") && !strings.HasPrefix(address, "data:") {
		return "", browserengine.Reject(policycode.CaptureNavigationDenied, map[string]any{
			"url": address, "origin": h.Origin, "navigation_url": address, "navigation_origin": h.Origin,
		})
	}
	return address, nil
}

// SetLoopbackPolicy updates the loopback port policy enforced on this held page.
func (h *HeldPage) SetLoopbackPolicy(policy LoopbackPolicy) {
	if h == nil {
		return
	}
	if h.Mount != nil {
		h.Mount.SetLoopbackPolicy(policy)
	}
	if h.proxy != nil {
		h.proxy.SetPolicy(policy)
	}
}

// SetAdmitFile updates which project files this held page may have.
func (h *HeldPage) SetAdmitFile(admit AdmitFile) {
	if h != nil {
		h.Mount.SetAdmitFile(admit)
	}
}

// LoopbackPolicy returns the currently active loopback port policy on this held page.
func (h *HeldPage) LoopbackPolicy() LoopbackPolicy {
	if h == nil || h.Mount == nil {
		return LoopbackPolicy{}
	}
	return h.Mount.LoopbackPolicy()
}

// Reload re-navigates the held page with a new route table, re-injecting its driver.
func (h *HeldPage) Reload(ctx context.Context, width, height int, wait string, routes []RouteRule) error {
	if h == nil || h.Page == nil || h.Page.GetContext() == nil {
		return browserengine.Reject(policycode.BrowserUnavailable, map[string]any{"reason": "nil_page"})
	}
	if err := ValidateRoutes(routes); err != nil {
		return err
	}
	if h.RootDir != "" {
		if err := requireStaticEntry(h.RootDir, "", h.TargetURL, routes); err != nil {
			return err
		}
	}
	h.drive.routes.replace(routes)
	ctx, cancel := pageOperationContext(ctx, h.Page, RasterizeTimeout)
	defer cancel()
	page := h.Page.Context(ctx)
	if width > 0 && height > 0 {
		w, hgt, err := NormalizeViewport(width, height)
		if err != nil {
			return err
		}
		h.Width, h.Height = w, hgt
		_ = page.SetViewport(&proto.EmulationSetDeviceMetricsOverride{
			Width: w, Height: hgt, DeviceScaleFactor: RasterScale(w, hgt), Mobile: false,
		})
	}
	if err := navigateInject(ctx, page, h.TargetURL, h.Origin); err != nil {
		h.syncLiveURL(page)
		return err
	}
	waitMode := strings.TrimSpace(wait)
	if waitMode == "" {
		waitMode = DefaultWaitIdle
	}
	waitIdleQuiet(page, h.Evidence, waitMode == "idle")
	if err := page.GetContext().Err(); err != nil {
		h.syncLiveURL(page)
		return err
	}
	_, err := h.captureURL(page)
	return err
}

// ActReport is what a drive did: each action's result and the page evidence recorded meanwhile.
type ActReport struct {
	Results      []json.RawMessage
	Evidence     PageEvidence
	RoutesActive int
}

// Act runs a bounded action script on the held page, settling after each step.
func (h *HeldPage) Act(ctx context.Context, actions []CaptureAction, onAction func(CaptureAction, json.RawMessage)) (ActReport, error) {
	if h == nil || h.Page == nil || h.Page.GetContext() == nil {
		return ActReport{}, browserengine.Reject(policycode.BrowserUnavailable, map[string]any{"reason": "nil_page"})
	}
	if err := validateActions(actions); err != nil {
		return ActReport{}, err
	}
	ctx, cancel := pageOperationContext(ctx, h.Page, RasterizeTimeout)
	defer cancel()
	page := h.Page.Context(ctx)
	mark := h.Evidence.mark()
	results, err := h.runCaptureActions(page, actions, true, func(act CaptureAction, result json.RawMessage) error {
		if onAction != nil {
			onAction(act, result)
		}
		return nil
	})
	if err != nil {
		return ActReport{}, err
	}
	// The steps are done even when they used up the drive's time, so they are still reported.
	report, err := h.actReport(context.WithoutCancel(ctx), results, mark)
	return report, withCompleted(err, actions, results)
}

func (h *HeldPage) actReport(ctx context.Context, results []json.RawMessage, mark evidenceMark) (ActReport, error) {
	projected, err := projectActionResults(ctx, h.Projector, h.CaptureScope, results)
	if err != nil {
		return ActReport{}, err
	}
	evidence, err := projectEvidence(ctx, h.Projector, h.CaptureScope, h.Evidence.since(mark))
	if err != nil {
		return ActReport{}, err
	}
	return ActReport{Results: projected, Evidence: evidence, RoutesActive: h.drive.routes.len()}, nil
}

// Snapshot returns the universal {state, snapshot, log, artifact} without closing the page.
// Its evidence is that of the document the page shows.
func (h *HeldPage) Snapshot(ctx context.Context, opts SnapshotOpts) (CaptureResult, error) {
	return h.snapshotWith(ctx, opts, (*pageEvidence).ofShownDocument)
}

func (h *HeldPage) snapshotWith(
	ctx context.Context, opts SnapshotOpts, evidence func(*pageEvidence) PageEvidence,
) (CaptureResult, error) {
	if h == nil || h.Page == nil || h.Page.GetContext() == nil {
		return CaptureResult{}, browserengine.Reject(policycode.BrowserUnavailable, map[string]any{"reason": "nil_page"})
	}
	ctx, cancel := pageOperationContext(ctx, h.Page, RasterizeTimeout)
	defer cancel()
	page := h.Page.Context(ctx)
	scrollSelector(page, opts.Selector)
	caption, err := h.projectCaption(ctx, opts.Caption)
	if err != nil {
		return CaptureResult{}, err
	}
	out, err := finalizeCapture(
		ctx,
		page,
		CaptureRequest{Caption: caption, Selector: opts.Selector},
		h, h.Width, h.Height,
		evidence, nil, h.Projector, h.CaptureScope,
	)
	out.RoutesActive = h.drive.routes.len()
	return out, h.withPendingNavigation(err)
}

// Filmstrip runs actions while collecting per-settle frames (keeps page open).
func (h *HeldPage) Filmstrip(ctx context.Context, actions []CaptureAction, selector, caption string) (CaptureResult, error) {
	return h.filmstripWithObserver(ctx, actions, selector, caption, nil)
}

func (h *HeldPage) filmstripWithObserver(
	ctx context.Context,
	actions []CaptureAction,
	selector, caption string,
	onAction func(CaptureAction, json.RawMessage),
) (CaptureResult, error) {
	if h == nil || h.Page == nil {
		return CaptureResult{}, browserengine.Reject(policycode.BrowserUnavailable, map[string]any{"reason": "nil_page"})
	}
	ctx, cancel := pageOperationContext(ctx, h.Page, RasterizeTimeout)
	defer cancel()
	page := h.Page.Context(ctx)
	caption, err := h.projectCaption(ctx, caption)
	if err != nil {
		return CaptureResult{}, err
	}
	req := CaptureRequest{
		Actions: actions, Selector: selector, Caption: caption,
		Mode: CaptureModeFilmstrip, Width: h.Width, Height: h.Height,
		CaptureScope: h.CaptureScope,
	}
	out, err := captureFilmstrip(ctx, page, req, h.Width, h.Height, h, h.WaitIdle, h.Projector, onAction)
	out.RoutesActive = h.drive.routes.len()
	return out, err
}

func (h *HeldPage) projectCaption(ctx context.Context, caption string) (string, error) {
	if h == nil || h.Projector == nil {
		return strings.TrimSpace(caption), nil
	}
	projected, err := h.Projector.Text(
		ctx, h.CaptureScope, "capture.browser.caption", strings.TrimSpace(caption),
	)
	return projected.Value, err
}

// Close tears down the CDP page and fetch mount; teardown outlives ctx's cancellation.
func (h *HeldPage) Close(ctx context.Context) error {
	if h == nil {
		return nil
	}
	// Report teardown failures from all resources.
	var mountErr, pageErr, proxyErr error
	if h.Mount != nil {
		mountErr = h.Mount.Close(ctx)
		h.Mount = nil
	}
	if h.Page != nil {
		pageErr = closePage(ctx, h.Page)
		h.Page = nil
	}
	if h.proxy != nil {
		proxyErr = h.proxy.Close()
		h.proxy = nil
	}
	return errors.Join(mountErr, pageErr, proxyErr)
}

func previewActionObserver(preview *CapturePreview, active bool) (func(CaptureAction, json.RawMessage), func()) {
	if preview == nil || preview.Action == nil || !active {
		return nil, func() {}
	}
	if preview.Driving != nil {
		preview.Driving(true)
		return preview.Action, func() { preview.Driving(false) }
	}
	return preview.Action, func() {}
}

// Capture opens, drives, snapshots, and closes one page.
func (c *CapturePool) Capture(ctx context.Context, req CaptureRequest) (CaptureResult, error) {
	if c == nil || c.Pool == nil {
		return CaptureResult{}, browserengine.Reject(policycode.BrowserUnavailable, map[string]any{"reason": "nil_pool"})
	}
	mode, err := NormalizeCaptureMode(req.Mode)
	if err != nil {
		return CaptureResult{}, err
	}
	req.Mode = mode
	if err := validateActions(req.Actions); err != nil {
		return CaptureResult{}, err
	}
	held, err := OpenHeld(ctx, c.Pool, OpenOpts{
		URL: req.URL, ProjectDir: req.ProjectDir, Path: req.Path,
		Width: req.Width, Height: req.Height, Wait: req.Wait,
		Routes: req.Routes, CaptureScope: req.CaptureScope,
		Loopback: req.Loopback, AdmitFile: req.AdmitFile, DownloadDir: req.DownloadDir, AdmitDownloads: req.AdmitDownloads,
	})
	if err != nil {
		return CaptureResult{}, err
	}
	// A person's review of the attachments can take long, and the page is closed by then.
	out, downloads, err := held.captureAndClose(ctx, req)
	defer downloads.close()
	// A failure without details could not name the files, so none is saved.
	err = settleCaptureDownloads(ctx, &out, downloads, err)
	return out, err
}

func settleCaptureDownloads(ctx context.Context, out *CaptureResult, downloads *takenDownloads, err error) error {
	if rejected := new(browserengine.RejectError); err == nil || errors.As(err, &rejected) {
		out.Downloads = downloads.publish(ctx, fseffect.Replace)
		return err
	}
	if dropped := downloads.completedNames(); len(dropped) > 0 {
		return fmt.Errorf("%w (finished downloads not saved: %s)", err, strings.Join(dropped, ", "))
	}
	return err
}

// captureAndClose ends the page once its capture and its attachments are taken.
func (h *HeldPage) captureAndClose(ctx context.Context, req CaptureRequest) (CaptureResult, *takenDownloads, error) {
	defer func() { _ = h.Close(ctx) }()
	out, err := h.captureDrive(ctx, req)
	return out, h.downloads.take(), err
}

// captureDrive drives and captures the open page within the time for browser work.
func (h *HeldPage) captureDrive(ctx context.Context, req CaptureRequest) (CaptureResult, error) {
	ctx, cancel := context.WithTimeout(ctx, RasterizeTimeout)
	defer cancel()
	if req.Preview != nil && req.Preview.Attach != nil {
		req.Preview.Attach(h)
	}
	if req.Preview != nil && req.Preview.Detach != nil {
		defer req.Preview.Detach()
	}
	defer h.downloads.wait(ctx)

	if req.Mode == CaptureModeFilmstrip && len(req.Actions) > 0 {
		onAction, finishDriving := previewActionObserver(req.Preview, true)
		defer finishDriving()
		return h.filmstripWithObserver(ctx, req.Actions, req.Selector, req.Caption, onAction)
	}
	if req.Mode == CaptureModeTimeline {
		return h.timelineCapture(ctx, req)
	}
	onAction, finishDriving := previewActionObserver(req.Preview, len(req.Actions) > 0)
	defer finishDriving()
	report, err := h.Act(ctx, req.Actions, onAction)
	if err != nil {
		return CaptureResult{}, err
	}
	// The only result of a one-shot capture covers the whole drive, across every document it loaded.
	wholeDrive := func(ev *pageEvidence) PageEvidence { return ev.since(evidenceMark{}) }
	out, err := h.snapshotWith(ctx, SnapshotOpts{Selector: req.Selector, Caption: req.Caption}, wholeDrive)
	if err != nil {
		return CaptureResult{
			ActionLog: report.Results,
		}, withCompleted(err, req.Actions, report.Results)
	}
	out.ActionLog = report.Results
	return out, nil
}

// timelineCapture records the drive, then reads the settled page's state for the result.
// A failed step returns the recording beside its rejection, as Record does.
func (h *HeldPage) timelineCapture(ctx context.Context, req CaptureRequest) (CaptureResult, error) {
	onAction, finishDriving := previewActionObserver(req.Preview, true)
	defer finishDriving()
	rec, err := h.Record(ctx, req.Actions, req.Record, onAction)
	if err != nil {
		if !rec.Recorded() {
			return CaptureResult{}, err
		}
		partial := CaptureResult{
			PageEvidence: rec.Evidence, RoutesActive: rec.RoutesActive,
			Mime: timelinearchive.Mime, Bytes: rec.Archive, Width: h.Width, Height: h.Height,
			ActionLog: rec.Results, Coverage: rec.Coverage, Timeline: rec.Report(),
		}
		projected, perr := projectCaptureResult(ctx, h.Projector, h.CaptureScope, partial)
		if perr != nil {
			return CaptureResult{}, errors.Join(err, perr)
		}
		return projected, err
	}
	out, err := h.timelineResult(ctx, req, rec)
	return out, withCompleted(err, req.Actions, rec.Results)
}

func (h *HeldPage) timelineResult(ctx context.Context, req CaptureRequest, rec Recording) (CaptureResult, error) {
	ctx, cancel := pageOperationContext(ctx, h.Page, RasterizeTimeout)
	defer cancel()
	page := h.Page.Context(ctx)
	state, snapshot, err := captureSemanticEvidence(page)
	if err != nil {
		return CaptureResult{}, err
	}
	rec.Evidence.PendingNavigation = h.Evidence.pendingNavigation()
	finalURL, err := h.captureURL(page)
	if err != nil {
		return CaptureResult{}, err
	}
	caption, err := h.projectCaption(ctx, req.Caption)
	if err != nil {
		return CaptureResult{}, err
	}
	out := CaptureResult{
		State: state, Snapshot: snapshot, PageEvidence: rec.Evidence, RoutesActive: rec.RoutesActive,
		Mime: timelinearchive.Mime, Bytes: rec.Archive, Width: h.Width, Height: h.Height,
		Caption: caption, FinalURL: finalURL, ActionLog: rec.Results, Coverage: rec.Coverage,
		Timeline: rec.Report(),
	}
	return projectCaptureResult(ctx, h.Projector, h.CaptureScope, out)
}
