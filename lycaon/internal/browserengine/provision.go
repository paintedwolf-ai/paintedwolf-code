package browserengine

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/egressclass"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/httpclient"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
)

var ensureMu sync.Mutex

// cftPlatform maps host platforms to artifact IDs.
func cftPlatform() (string, error) {
	return cftPlatformFor(runtime.GOOS, runtime.GOARCH)
}

func cftPlatformFor(goos, goarch string) (string, error) {
	switch goos + "/" + goarch {
	case "darwin/arm64":
		return "mac-arm64", nil
	case "darwin/amd64":
		return "mac-x64", nil
	case "linux/amd64":
		return "linux64", nil
	case "linux/arm64":
		return "linux-arm64", nil
	case "windows/amd64":
		return "win64", nil
	case "windows/386":
		return "win32", nil
	default:
		return "", fmt.Errorf("unsupported platform %s/%s for chrome-headless-shell", goos, goarch)
	}
}

// ManagedCacheDir returns the shared browser cache under engine data.
func ManagedCacheDir() string {
	base, err := configdir.UserConfigDir()
	if err != nil || base == "" {
		return ""
	}
	return enginepaths.BrowserCacheRootUnder(base)
}

// managedRoot resolves the pinned install tree inside an explicit cache.
func managedRoot(cacheDir string) string {
	cacheDir = strings.TrimSpace(cacheDir)
	if cacheDir == "" {
		return ""
	}
	plat, err := cftPlatform()
	if err != nil {
		return ""
	}
	return filepath.Join(cacheDir, "managed", PinnedChromeHeadlessShell, plat)
}

// ManagedBinary returns a runnable browser in the pinned cache directory.
func ManagedBinary(cacheDir string) string {
	root := managedRoot(cacheDir)
	if root == "" {
		return ""
	}
	bin := filepath.Join(root, headlessShellName())
	if installReady(bin) {
		return bin
	}
	return ""
}

// EnsureBinary resolves env → bundle → managed, provisioning the managed cache
// when AllowDownload permits. A miss is a typed refusal; there is no
// system-browser step.
func EnsureBinary(ctx context.Context, opts ResolveOptions) (ResolvedBrowser, error) {
	if resolved, ok := ResolveBinary(opts); ok {
		return resolved, nil
	}

	var provisionErr error
	if opts.AllowDownload && !skipDownload() {
		path, err := ensureManaged(ctx, opts.CacheDir, httpclient.DefaultDownloadRetry())
		if err == nil {
			return ResolvedBrowser{Path: path, Source: SourceManaged}, nil
		}
		provisionErr = err
		slog.WarnContext(ctx, "managed browser provisioning failed", "err", err)
	}

	// The shipped app carries its own tree, so a miss there is a broken install
	// and gets a distinct code from a failed provision.
	if !opts.AllowDownload {
		return ResolvedBrowser{}, Reject(policycode.BrowserEngineUnavailable, map[string]any{
			"reason": "no_bundled_browser",
		})
	}

	reason := "no_browser"
	if provisionErr != nil {
		reason = "provision_failed"
	}
	return ResolvedBrowser{}, Reject(policycode.BrowserUnavailable, map[string]any{
		"reason": reason,
	})
}

func ensureManaged(ctx context.Context, cacheDir string, policy httpclient.RetryPolicy) (string, error) {
	ensureMu.Lock()
	defer ensureMu.Unlock()

	if bin := ManagedBinary(cacheDir); bin != "" {
		return bin, nil
	}
	plat, err := cftPlatform()
	if err != nil {
		return "", err
	}
	root := managedRoot(cacheDir)
	if root == "" {
		return "", fmt.Errorf("browser cache dir unavailable")
	}
	parentDir := filepath.Dir(root)
	if err := os.MkdirAll(parentDir, 0o755); err != nil { //nolint:gosec // G301 — managed browser cache under ~/.config/paintedwolf
		return "", err
	}

	version := PinnedChromeHeadlessShell
	url := fmt.Sprintf("%s/%s/%s/chrome-headless-shell-%s.zip",
		chromeForTestingBase, version, plat, plat)

	tmpZip, err := os.CreateTemp("", "lycaon-chrome-headless-shell-*.zip")
	if err != nil {
		return "", err
	}
	zipPath := tmpZip.Name()
	defer func() { _ = os.Remove(zipPath) }()

	if err := downloadArchive(ctx, url, tmpZip, policy); err != nil {
		_ = tmpZip.Close()
		return "", err
	}
	if err := tmpZip.Close(); err != nil {
		return "", err
	}
	if err := verifyPinnedArchive(zipPath, plat); err != nil {
		return "", err
	}

	staging, err := os.MkdirTemp(parentDir, "staging-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(staging) }()

	if err := unzipFlat(zipPath, staging); err != nil {
		return "", err
	}
	srcBin, err := findHeadlessShell(staging)
	if err != nil {
		return "", err
	}
	publishStage, err := os.MkdirTemp(parentDir, "install-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(publishStage) }()
	if (hostos.Host{}).Conventions().PermissionBits {
		if err := os.Chmod(publishStage, 0o755); err != nil { //nolint:gosec // G302 — managed browser cache dir
			return "", err
		}
	}
	srcDir := filepath.Dir(srcBin)
	if err := mirrorDir(srcDir, publishStage); err != nil {
		return "", err
	}
	stagedBin := filepath.Join(publishStage, headlessShellName())
	if (hostos.Host{}).Conventions().PermissionBits {
		if err := os.Chmod(stagedBin, 0o755); err != nil { //nolint:gosec // G302 — chrome-headless-shell must be executable
			return "", err
		}
	}
	_ = clearMacQuarantine(stagedBin)
	marker := filepath.Join(publishStage, ".complete")
	if err := os.WriteFile(marker, []byte(version+"\n"), 0o644); err != nil { //nolint:gosec // G306 — version marker is non-secret
		return "", err
	}
	if !isExecutable(stagedBin) {
		return "", fmt.Errorf("provisioned browser is not executable: %s", stagedBin)
	}
	if err := publishBrowserStage(parentDir, filepath.Base(publishStage), filepath.Base(root)); err != nil {
		return "", err
	}
	dstBin := filepath.Join(root, headlessShellName())
	pruneSupersededManaged(ctx, cacheDir, version)
	return dstBin, nil
}

// pruneSupersededManaged keeps one install tree: the pinned version.
func pruneSupersededManaged(ctx context.Context, cacheDir, keep string) {
	managed := filepath.Join(strings.TrimSpace(cacheDir), "managed")
	entries, err := os.ReadDir(managed)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == keep {
			continue
		}
		path := filepath.Join(managed, entry.Name())
		if err := os.RemoveAll(path); err != nil {
			slog.WarnContext(ctx, "superseded managed browser not removed", "path", path, "err", err)
			continue
		}
		slog.InfoContext(ctx, "removed superseded managed browser", "path", path)
	}
}

// verifyPinnedArchive checks the downloaded zip against the per-platform
// sha256 pin before anything is unpacked. Fail closed: no pin for the
// platform is as fatal as a mismatch.
func verifyPinnedArchive(zipPath, plat string) error {
	want, ok := pinnedChromeHeadlessShellSHA256[plat]
	if !ok || want == "" {
		return fmt.Errorf("no pinned sha256 for chrome-headless-shell %s on %s: refusing unverified archive",
			PinnedChromeHeadlessShell, plat)
	}
	f, err := os.Open(zipPath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, want) {
		return fmt.Errorf("chrome-headless-shell %s %s sha256 mismatch: expected %s, actual %s",
			PinnedChromeHeadlessShell, plat, want, got)
	}
	return nil
}

// downloadAttempts bounds retries of a failed or stalled archive transfer.
const downloadAttempts = httpclient.DefaultDownloadMaxAttempts

// downloadArchive retries transient transfer failures, each attempt from an empty file.
func downloadArchive(ctx context.Context, url string, file *os.File, policy httpclient.RetryPolicy) error {
	var failures []string
	var unresolvedErr error
	err := httpclient.DoRetry(ctx, policy, func(attempt int) error {
		if err := rewind(file); err != nil {
			return err
		}
		err := downloadFile(ctx, url, file)
		if err == nil {
			return nil
		}
		var unresolved *net.DNSError
		if errors.As(err, &unresolved) && !unresolved.IsTemporary && !unresolved.IsTimeout {
			slog.WarnContext(ctx, "browser archive host cannot be resolved", "host", unresolved.Name, "err", err)
			unresolvedErr = fmt.Errorf("download %s: cannot resolve %s; the network or its resolver is unreachable: %w", url, unresolved.Name, err)
			return err
		}
		failures = append(failures, fmt.Sprintf("attempt %d: %v", attempt, err))
		slog.WarnContext(ctx, "browser archive download failed", "url", url, "attempt", attempt, "err", err)
		return err
	})
	if err == nil {
		return nil
	}
	if unresolvedErr != nil {
		return unresolvedErr
	}
	if len(failures) == 0 {
		return err
	}
	return fmt.Errorf("download %s: %s: %w", url, strings.Join(failures, "; "), err)
}

func rewind(file *os.File) error {
	if err := file.Truncate(0); err != nil {
		return err
	}
	_, err := file.Seek(0, io.SeekStart)
	return err
}

// downloadClient is replaceable so tests can fail a transfer before it reaches the network.
var downloadClient = func() *http.Client { return httpclient.Download(egressclass.BrowserEngineDownload) }

func downloadFile(ctx context.Context, url string, w io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := downloadClient().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return &httpclient.HTTPStatusError{
			StatusCode: resp.StatusCode,
			RetryAfter: resp.Header.Get("Retry-After"),
			Message:    fmt.Sprintf("download %s: HTTP %d", url, resp.StatusCode),
		}
	}
	n, err := io.Copy(w, resp.Body)
	if err != nil {
		return err
	}
	if resp.ContentLength >= 0 && n != resp.ContentLength {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func publishBrowserStage(parentDir, stageName, targetName string) error {
	parentRoot, err := os.OpenRoot(parentDir)
	if err != nil {
		return err
	}
	defer func() { _ = parentRoot.Close() }()
	if err := parentRoot.RemoveAll(targetName); err != nil {
		return err
	}
	return parentRoot.Rename(stageName, targetName)
}

// unzipFlat extracts an archive that verifyPinnedArchive has already matched
// to its pinned digest; only the destination confinement remains to enforce.
func unzipFlat(zipPath, dest string) error {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	extractRoot, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer func() { _ = extractRoot.Close() }()
	for _, f := range r.File {
		if f.Name == "" || strings.HasPrefix(f.Name, "/") || strings.HasPrefix(f.Name, "\\") || filepath.IsAbs(f.Name) || sandbox.HasParentTraversal(f.Name) {
			return fmt.Errorf("zip entry escapes: %s", f.Name)
		}
		name := filepath.Clean(filepath.FromSlash(f.Name))
		if name == "." || !filepath.IsLocal(name) {
			return fmt.Errorf("zip entry escapes: %s", f.Name)
		}
		mode := f.Mode()
		if mode&os.ModeSymlink != 0 {
			return fmt.Errorf("zip entry is symlink: %s", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := extractRoot.MkdirAll(name, 0o755); err != nil {
				return err
			}
			info, err := extractRoot.Lstat(name)
			if err != nil {
				return err
			}
			if !info.IsDir() {
				return fmt.Errorf("zip directory collides with non-directory: %s", f.Name)
			}
			continue
		}
		if !mode.IsRegular() {
			return fmt.Errorf("zip entry is not a regular file: %s", f.Name)
		}
		if dir := filepath.Dir(name); dir != "." {
			if err := extractRoot.MkdirAll(dir, 0o755); err != nil {
				return err
			}
		}
		if err := extractZipFile(extractRoot, f, name); err != nil {
			return err
		}
	}
	return nil
}

func extractZipFile(root *os.Root, f *zip.File, name string) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	perm := f.Mode().Perm()
	if perm == 0 {
		perm = 0o644
	}
	out, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, rc) //nolint:gosec // G110 — entries come from the archive verified against its pinned SHA-256
	return errors.Join(err, out.Close())
}

func findHeadlessShell(root string) (string, error) {
	want := headlessShellName()
	var found string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		if info.Name() == want {
			found = path
			return io.EOF
		}
		return nil
	})
	if found != "" {
		return found, nil
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return "", fmt.Errorf("chrome-headless-shell binary not found in archive")
}

func copyFileIntoRoot(dstRoot *os.Root, src, rel string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	perm := os.FileMode(0o755)
	if mode != 0 && (hostos.Host{}).Conventions().PermissionBits {
		perm = mode.Perm()
		if perm&0o111 != 0 {
			perm |= 0o111
		}
		if perm == 0 {
			perm = 0o755
		}
	}
	out, err := dstRoot.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()
	_, err = io.Copy(out, in)
	return err
}

// mirrorDir copies sibling resources into a flat runtime directory.
func mirrorDir(src, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil { //nolint:gosec // G301 — managed CfT install tree
		return err
	}
	dstRoot, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer func() { _ = dstRoot.Close() }()
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink in staged browser tree: %s", path)
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if !filepath.IsLocal(rel) {
			return fmt.Errorf("staged browser entry escapes root: %s", rel)
		}
		if info.IsDir() {
			return dstRoot.MkdirAll(rel, 0o755)
		}
		if dir := filepath.Dir(rel); dir != "." {
			if err := dstRoot.MkdirAll(dir, 0o755); err != nil {
				return err
			}
		}
		return copyFileIntoRoot(dstRoot, path, rel, info.Mode())
	})
}
