package browser

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"

	"github.com/lycaon/lycaon/internal/browserengine"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/policycode"
)

// LaunchOptions configures a headless browser launch.
type LaunchOptions struct {
	// CacheDir holds managed binaries and ephemeral profiles.
	CacheDir string
	// Roots adds project write roots to the sandbox.
	Roots []string
	// DisableJS disables JavaScript in the launched browser.
	DisableJS bool
}

// resolvedCacheDir keeps binary resolution and confinement on one cache root.
func (o LaunchOptions) resolvedCacheDir() string {
	if dir := strings.TrimSpace(o.CacheDir); dir != "" {
		return dir
	}
	return browserengine.ManagedCacheDir()
}

// attachedWriteRoots includes the managed cache with project roots.
func (o LaunchOptions) attachedWriteRoots() []string {
	return nonEmptyRoots(append(append([]string(nil), o.Roots...), o.resolvedCacheDir())...)
}

// LaunchHeadless starts the pinned browser with an isolated profile.
// Auto-confine uses BrowserConfinement.
func LaunchHeadless(ctx context.Context, opts LaunchOptions) (*rod.Browser, func(), error) {
	l, err := launchHeadless(ctx, opts)
	if err != nil {
		return nil, nil, err
	}
	return l.browser, l.cleanup, nil
}

// launchedBrowser is a connected browser and the folder its pages may save into.
type launchedBrowser struct {
	browser   *rod.Browser
	cleanup   func()
	downloads string
}

func launchHeadless(ctx context.Context, opts LaunchOptions) (*launchedBrowser, error) {
	if err := confine.ValidateAttachedWriteRoots(opts.attachedWriteRoots()); err != nil {
		return nil, fmt.Errorf("validate browser write roots: %w", err)
	}
	cacheDir := opts.resolvedCacheDir()
	resolved, err := browserengine.EnsureBinary(ctx, browserengine.ResolveOptions{CacheDir: cacheDir})
	if err != nil {
		return nil, err
	}

	parent, _ := profileParent(cacheDir)
	profileDir, err := os.MkdirTemp(parent, "profile-*")
	if err != nil {
		return nil, browserengine.Reject(policycode.BrowserUnavailable, map[string]any{
			"reason": "profile_dir_failed",
		})
	}
	// Downloads land in the profile, a write root that exists before the browser starts.
	// Chromium creates each download in its temporary folder before naming it, so that
	// folder lives in the profile too: inside the browser's roots, on the same file system.
	downloads := filepath.Join(profileDir, "downloads")
	tempDir := filepath.Join(profileDir, "tmp")
	if err := errors.Join(os.Mkdir(downloads, 0o700), os.Mkdir(tempDir, 0o700)); err != nil {
		_ = os.RemoveAll(profileDir)
		return nil, browserengine.Reject(policycode.BrowserUnavailable, map[string]any{
			"reason": "profile_dir_failed",
		})
	}

	launchCtx, cancel := context.WithTimeout(ctx, RasterizeTimeout)
	defer cancel()

	conf, confined, err := browserBoundary(append(opts.attachedWriteRoots(), profileDir))
	if err != nil {
		_ = os.RemoveAll(profileDir)
		return nil, err
	}
	l := newHeadlessLauncher(launchCtx, resolved.Path, profileDir, opts.DisableJS, confined)

	if confined {
		confine.LogApplied("browser", "", conf)
	}
	controlURL, kill, launchErr := launchBrowserProcess(launchCtx, l, resolved.Path, conf, tempDir)

	if launchErr != nil {
		_ = os.RemoveAll(profileDir)
		reason := "launch_failed"
		detail := launchErr.Error()
		return nil, browserengine.Reject(policycode.BrowserUnavailable, map[string]any{
			"reason":   reason,
			"source":   resolved.Source,
			"detail":   detail,
			"confined": confined,
		})
	}

	browserCtx, cancelBrowser := context.WithCancel(context.WithoutCancel(ctx))
	stopConnect := context.AfterFunc(launchCtx, cancelBrowser)
	b := rod.New().Context(browserCtx).ControlURL(controlURL)
	connectErr := b.Connect()
	stopConnect()
	if connectErr != nil || browserCtx.Err() != nil {
		cancelBrowser()
		kill()
		_ = os.RemoveAll(profileDir)
		return nil, browserengine.Reject(policycode.BrowserUnavailable, map[string]any{
			"reason": "connect_failed",
			"source": resolved.Source,
		})
	}
	cleanup := func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(browserCtx), pageCloseTimeout)
		defer cancel()
		_ = b.Context(closeCtx).Close()
		cancelBrowser()
		kill()
		_ = os.RemoveAll(profileDir)
	}
	return &launchedBrowser{browser: b, cleanup: cleanup, downloads: downloads}, nil
}

// newHeadlessLauncher configures the pinned browser. Its own sandbox is turned
// off only inside the host boundary, which already confines every browser
// process and forbids the namespace and profile calls that sandbox makes;
// launched without the boundary, the browser keeps its sandbox or fails.
func newHeadlessLauncher(ctx context.Context, browserPath, profileDir string, disableJS, confined bool) *launcher.Launcher {
	l := launcher.New().
		Bin(browserPath).
		// Reuse the resolved executable after confinement applies.
		Set("browser-subprocess-path", browserPath).
		Headless(true).
		NoSandbox(confined).
		UserDataDir(profileDir).
		Set("disable-extensions", "true").
		Set("disable-dev-shm-usage", "true").
		Set("no-first-run", "true").
		Set("disable-gpu", "true").
		Set("use-mock-keychain", "true").
		Set("password-store", "basic").
		Context(ctx)
	if disableJS {
		l = l.Set("disable-javascript", "true")
	}
	return l
}

func profileParent(cacheDir string) (string, bool) {
	cacheDir = strings.TrimSpace(cacheDir)
	if cacheDir == "" {
		return os.TempDir(), false
	}
	dir := filepath.Join(cacheDir, "profiles")
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // G301 — ephemeral rod profile dir
		return os.TempDir(), false
	}
	return dir, true
}

func nonEmptyRoots(paths ...string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	return out
}

func trimBuf(s string) string {
	const max = 2000
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[len(s)-max:]
}

// Pool manages a reusable headless browser for a sidecar process.
type Pool struct {
	mu           sync.Mutex
	cacheDir     string
	holdRoot     string
	browser      *rod.Browser
	cleanup      func()
	downloads    string
	projector    *captureprojection.Projector
	disconnected <-chan struct{}
}

// SetCaptureProjector installs the shared safe capture projection.
func (p *Pool) SetCaptureProjector(projector *captureprojection.Projector) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.projector = projector
	p.mu.Unlock()
}

func (p *Pool) captureProjector() *captureprojection.Projector {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.projector
}

// NewPool returns a browser pool that lazy-launches on first use, clearing any
// held downloads left behind in the host's own folder by a previous process.
func NewPool(cacheDir string) *Pool {
	parent, owned := profileParent((LaunchOptions{CacheDir: cacheDir}).resolvedCacheDir())
	holdRoot := filepath.Join(parent, heldDownloadsDirName)
	if owned {
		clearHeldDownloads(holdRoot)
	}
	return &Pool{cacheDir: cacheDir, holdRoot: holdRoot}
}

// Browser returns a connected JS-enabled browser, launching if needed.
func (p *Pool) Browser(ctx context.Context) (*rod.Browser, error) {
	if p == nil {
		return nil, browserengine.Reject(policycode.BrowserUnavailable, map[string]any{"reason": "nil_pool"})
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.browserLocked(ctx)
}

func (p *Pool) browserLocked(ctx context.Context) (*rod.Browser, error) {
	if p.browser != nil {
		select {
		case <-p.disconnected:
			p.invalidateLocked()
		default:
			return p.browser, nil
		}
	}
	l, err := launchHeadless(ctx, LaunchOptions{
		CacheDir:  p.cacheDir,
		DisableJS: false,
	})
	if err != nil {
		return nil, err
	}
	b := l.browser
	p.browser = b
	p.cleanup = l.cleanup
	p.downloads = l.downloads
	done := make(chan struct{})
	p.disconnected = done
	events := b.Event()
	go func() {
		defer close(done)
		for range events {
		}
	}()
	return p.browser, nil
}

func (p *Pool) invalidateLocked() {
	if p.cleanup != nil {
		p.cleanup()
	}
	p.browser = nil
	p.cleanup = nil
	p.downloads = ""
	p.disconnected = nil
}

// Close shuts down the pooled browser.
func (p *Pool) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.invalidateLocked()
}

// NewPage opens a viewport without invalidating the pool on page errors.
func (p *Pool) NewPage(ctx context.Context, width, height int) (*rod.Page, error) {
	page, _, err := p.newPageWithProxy(ctx, width, height, "", false)
	return page, err
}

func (p *Pool) browserWithDownloads(ctx context.Context) (*rod.Browser, string, error) {
	if p == nil {
		return nil, "", browserengine.Reject(policycode.BrowserUnavailable, map[string]any{"reason": "nil_pool"})
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	b, err := p.browserLocked(ctx)
	return b, p.downloads, err
}

// newPageWithProxy opens a page; with allowDownloads its attachments save into the
// launch's download folder, which it returns.
func (p *Pool) newPageWithProxy(ctx context.Context, width, height int, proxyServer string, allowDownloads bool) (*rod.Page, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	b, downloads, err := p.browserWithDownloads(ctx)
	if err != nil {
		return nil, "", err
	}
	if !allowDownloads {
		downloads = ""
	} else if downloads == "" {
		return nil, "", cdpUnavailable("download_folder_missing", errors.New("browser launched without a download folder"))
	}
	page, err := createPageWithProxy(ctx, b, proxyServer, downloads)
	if err != nil {
		return nil, "", cdpUnavailable("page_failed", err)
	}
	ctx, cancel := pageOperationContext(ctx, page, RasterizeTimeout)
	defer cancel()
	op := page.Context(ctx)
	if err := op.SetViewport(&proto.EmulationSetDeviceMetricsOverride{
		Width:             width,
		Height:            height,
		DeviceScaleFactor: RasterScale(width, height),
		Mobile:            false,
	}); err != nil {
		_ = closePage(ctx, page)
		return nil, "", cdpUnavailable("viewport_failed", err)
	}
	return page, downloads, nil
}
