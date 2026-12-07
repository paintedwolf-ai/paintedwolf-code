package browser

import (
	"context"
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
	if err := confine.ValidateAttachedWriteRoots(opts.attachedWriteRoots()); err != nil {
		return nil, nil, fmt.Errorf("validate browser write roots: %w", err)
	}
	cacheDir := opts.resolvedCacheDir()
	resolved, err := browserengine.EnsureBinary(ctx, browserengine.ResolveOptions{CacheDir: cacheDir})
	if err != nil {
		return nil, nil, err
	}

	profileDir, err := os.MkdirTemp(profileParent(cacheDir), "profile-*")
	if err != nil {
		return nil, nil, browserengine.Reject("BROWSER_UNAVAILABLE", map[string]any{
			"reason": "profile_dir_failed",
		})
	}

	launchCtx, cancel := context.WithTimeout(ctx, RasterizeTimeout)
	defer cancel()

	conf, confined, err := browserBoundary(append(opts.attachedWriteRoots(), profileDir))
	if err != nil {
		_ = os.RemoveAll(profileDir)
		return nil, nil, err
	}
	l := newHeadlessLauncher(launchCtx, resolved.Path, profileDir, opts.DisableJS, confined)

	if confined {
		confine.LogApplied("browser", "", conf)
	}
	controlURL, kill, launchErr := launchBrowserProcess(launchCtx, l, resolved.Path, conf)

	if launchErr != nil {
		_ = os.RemoveAll(profileDir)
		reason := "launch_failed"
		detail := launchErr.Error()
		return nil, nil, browserengine.Reject("BROWSER_UNAVAILABLE", map[string]any{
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
		return nil, nil, browserengine.Reject("BROWSER_UNAVAILABLE", map[string]any{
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
	return b, cleanup, nil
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

func profileParent(cacheDir string) string {
	cacheDir = strings.TrimSpace(cacheDir)
	if cacheDir == "" {
		return os.TempDir()
	}
	dir := filepath.Join(cacheDir, "profiles")
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // G301 — ephemeral rod profile dir
		return os.TempDir()
	}
	return dir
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
	browser      *rod.Browser
	cleanup      func()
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

// NewPool returns a browser pool that lazy-launches on first use.
func NewPool(cacheDir string) *Pool {
	return &Pool{cacheDir: cacheDir}
}

// Browser returns a connected JS-enabled browser, launching if needed.
func (p *Pool) Browser(ctx context.Context) (*rod.Browser, error) {
	if p == nil {
		return nil, browserengine.Reject("BROWSER_UNAVAILABLE", map[string]any{"reason": "nil_pool"})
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
	b, cleanup, err := LaunchHeadless(ctx, LaunchOptions{
		CacheDir:  p.cacheDir,
		DisableJS: false,
	})
	if err != nil {
		return nil, err
	}
	p.browser = b
	p.cleanup = cleanup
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

// downloadStaging makes a fresh folder for one page's downloads under the managed
// cache, which is inside the browser's write roots.
func (p *Pool) downloadStaging() (string, error) {
	parent := filepath.Join(LaunchOptions{CacheDir: p.cacheDir}.resolvedCacheDir(), "downloads")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", err
	}
	return os.MkdirTemp(parent, "page-*")
}

// NewPage opens a viewport without invalidating the pool on page errors.
func (p *Pool) NewPage(ctx context.Context, width, height int) (*rod.Page, error) {
	return p.newPageWithProxy(ctx, width, height, "", "")
}

func (p *Pool) newPageWithProxy(ctx context.Context, width, height int, proxyServer, downloadPath string) (*rod.Page, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b, err := p.Browser(ctx)
	if err != nil {
		return nil, err
	}
	page, err := createPageWithProxy(ctx, b, proxyServer, downloadPath)
	if err != nil {
		return nil, cdpUnavailable("page_failed", err)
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
		return nil, cdpUnavailable("viewport_failed", err)
	}
	return page, nil
}
