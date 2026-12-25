package confine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/lineage"
)

// LaunchPaths opens metadata handles under the initiating operation's current
// authority. It grants no source read, execution permission or path conversion.
type LaunchPaths interface {
	OpenExecutable(context.Context, string) (*os.File, error)
	OpenCwd(context.Context) (*os.File, error)
}

var ErrLaunchIdentityChanged = errors.New("selected launch identity changed")

// StartFolderError reports a folder that the program cannot start in, before
// the program ran. Without a Cause the folder is still there and the sandbox
// hides it.
type StartFolderError struct{ Cause error }

func (e *StartFolderError) Error() string {
	if e.Cause == nil {
		return "the start folder is not available inside the sandbox"
	}
	return "the start folder is no longer available: " + e.Cause.Error()
}

func (e *StartFolderError) Unwrap() error { return e.Cause }

// ProcessInputs holds the selected native entry and actual cwd across handoff.
// Kernel pathname lookup is not atomic with the final current-authority check;
// these facts do not assert immutable historical executable or interpreter bytes.
type ProcessInputs struct {
	paths   LaunchPaths
	limits  LaunchVectorLimits
	entry   launchEntry
	cwd     *os.File
	cwdInfo os.FileInfo
	// lineage is the launch the sandbox's own processes are recorded in.
	lineage *lineage.Lineage
	mu      sync.Mutex
	closed  bool
	bound   bool
}
type launchEntry struct {
	path   string
	file   *os.File
	info   os.FileInfo
	change fileChange
}
type fileChange struct {
	Seconds, Nanoseconds int64
	UID, GID             uint32
}

func CaptureProcessInputs(ctx context.Context, path string, paths LaunchPaths, limits LaunchVectorLimits) (*ProcessInputs, error) {
	if ctx == nil || paths == nil || !filepath.IsAbs(path) {
		return nil, fmt.Errorf("launch capture requires context, current path authority and resolved native entry")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := limits.validate(); err != nil {
		return nil, err
	}
	inputs := &ProcessInputs{paths: paths, limits: limits}
	accepted := false
	defer func() {
		if !accepted {
			_ = inputs.Close()
		}
	}()
	var err error
	inputs.cwd, inputs.cwdInfo, err = openStartFolder(ctx, paths)
	if err != nil {
		return nil, err
	}
	if !inputs.cwdInfo.IsDir() {
		return nil, fmt.Errorf("launch cwd is not a directory")
	}
	file, err := paths.OpenExecutable(ctx, path)
	if err != nil {
		return nil, err
	}
	if file == nil {
		return nil, fmt.Errorf("executable authority returned no metadata handle")
	}
	inputs.entry = launchEntry{path: strings.Clone(path), file: file}
	inputs.entry.info, err = file.Stat()
	if err != nil {
		return nil, err
	}
	if !inputs.entry.info.Mode().IsRegular() {
		return nil, fmt.Errorf("selected executable is not a regular file")
	}
	inputs.entry.change, err = nativeFileChange(inputs.entry.info)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	accepted = true
	return inputs, nil
}

// AttributeTo names the boundary whose lineage the launch belongs to.
func (p *ProcessInputs) AttributeTo(c Confinement) { p.lineage = c.lineage }

func sameImage(info os.FileInfo, change fileChange, current os.FileInfo) bool {
	observed, err := nativeFileChange(current)
	return err == nil && os.SameFile(info, current) && info.Mode() == current.Mode() && info.Size() == current.Size() && info.ModTime().Equal(current.ModTime()) && observed == change
}

func (p *ProcessInputs) revalidate(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return ErrLaunchIdentityChanged
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cwd, current, err := openStartFolder(ctx, p.paths)
	if err != nil {
		return err
	}
	_ = cwd.Close()
	if !os.SameFile(p.cwdInfo, current) {
		return &StartFolderError{Cause: ErrLaunchIdentityChanged}
	}
	file, err := p.paths.OpenExecutable(ctx, p.entry.path)
	if err != nil {
		return err
	}
	if file == nil {
		return ErrLaunchIdentityChanged
	}
	current, err = file.Stat()
	_ = file.Close()
	if err != nil {
		return err
	}
	if !sameImage(p.entry.info, p.entry.change, current) {
		return ErrLaunchIdentityChanged
	}
	return nil
}

// openStartFolder opens the folder the program starts in under the current authority.
func openStartFolder(ctx context.Context, paths LaunchPaths) (*os.File, os.FileInfo, error) {
	cwd, err := paths.OpenCwd(ctx)
	if err == nil && cwd == nil {
		return nil, nil, fmt.Errorf("cwd authority returned no handle")
	}
	var info os.FileInfo
	if err == nil {
		if info, err = cwd.Stat(); err == nil {
			return cwd, info, nil
		}
		_ = cwd.Close()
	}
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	return nil, nil, &StartFolderError{Cause: err}
}

func (p *ProcessInputs) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	var err error
	if p.cwd != nil {
		err = p.cwd.Close()
	}
	if p.entry.file != nil {
		err = errors.Join(err, p.entry.file.Close())
	}
	p.paths, p.cwd, p.entry.file = nil, nil, nil
	return err
}

// NativeLaunchPaths retains ordinary native execution metadata authority for
// host-selected callers. It does not grant model read access. Portable callers
// provide the existing invocation path owner instead of deriving a read grant.
func NativeLaunchPaths(cwd string) LaunchPaths { return nativeLaunchPaths{cwd: cwd} }

type nativeLaunchPaths struct{ cwd string }

func (p nativeLaunchPaths) OpenExecutable(ctx context.Context, path string) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return openNativeLaunchMetadata(path, false)
}
func (p nativeLaunchPaths) OpenCwd(ctx context.Context) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return openNativeLaunchMetadata(p.cwd, true)
}
