package projectpaths

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/tools"
)

// OutputFiles keeps a session's @output files in place while one call or
// program can still look at them. The files come back once per lifetime.
type OutputFiles struct {
	mu      sync.Mutex
	named   bool
	closed  bool
	held    bool
	heldErr error
	release func()
}

type outputFilesKey struct{}

// WithOutputFiles opens a lifetime for the call or program that owns ctx.
func WithOutputFiles(ctx context.Context) (context.Context, *OutputFiles) {
	files := &OutputFiles{}
	if outer, ok := ctx.Value(outputFilesKey{}).(*OutputFiles); ok {
		files.named = outer.namesFolder()
	}
	return context.WithValue(ctx, outputFilesKey{}, files), files
}

// EnsureOutputFiles joins the lifetime ctx already has. Only the opener of a
// lifetime gets one it must close.
func EnsureOutputFiles(ctx context.Context) (context.Context, *OutputFiles) {
	if _, ok := ctx.Value(outputFilesKey{}).(*OutputFiles); ok {
		return ctx, nil
	}
	return WithOutputFiles(ctx)
}

// Close lets the files make way again.
func (f *OutputFiles) Close() {
	if f == nil {
		return
	}
	f.mu.Lock()
	release := f.release
	f.release, f.closed = nil, true
	f.mu.Unlock()
	if release != nil {
		release()
	}
}

func (f *OutputFiles) hold(ctx context.Context, tc tools.ToolContext) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return tools.ErrSessionOutputUnavailable
	}
	if f.held {
		return f.heldErr
	}
	release, err := tc.Host.SessionOutputViews.HoldSessionFiles(ctx, tc.Identity.SessionID, filepath.Clean(tc.Host.SessionOutputDir))
	var lost *outputviews.LostOutputError
	if err != nil && !errors.As(err, &lost) {
		release()
		return err
	}
	f.release, f.held, f.heldErr = release, true, err
	return err
}

func (f *OutputFiles) namesFolder() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.named
}

func (f *OutputFiles) complete() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.held && f.heldErr == nil && !f.closed
}

// NoteSource records whether the program text names the output folder, so that
// every process it starts finds all files there.
func (f *OutputFiles) NoteSource(ctx context.Context, tc tools.ToolContext, source string) {
	named := namesOutputFolder(ctx, tc, source)
	f.mu.Lock()
	f.named = f.named || named
	f.mu.Unlock()
}

func namesOutputFolder(ctx context.Context, tc tools.ToolContext, source string) bool {
	if strings.Contains(source, "@"+projectroot.VirtualOutputLabel) {
		return true
	}
	if dir := strings.TrimSpace(tc.Host.SessionOutputDir); dir != "" && strings.Contains(source, filepath.Clean(dir)) {
		return true
	}
	return commandsurface.ExpandsVariable(ctx, source, projectroot.VirtualOutputLabel)
}

// HoldOutputForLaunch brings back all files before a process starts whose
// command names the output folder. A file whose stored copy is gone does not
// keep the process from starting.
func HoldOutputForLaunch(ctx context.Context, tc tools.ToolContext, commandLine string) error {
	files, ok := ctx.Value(outputFilesKey{}).(*OutputFiles)
	if !ok || tc.Host.SessionOutputViews == nil || strings.TrimSpace(tc.Host.SessionOutputDir) == "" {
		return nil
	}
	files.NoteSource(ctx, tc, commandLine)
	if !files.namesFolder() {
		return nil
	}
	err := files.hold(ctx, tc)
	var lost *outputviews.LostOutputError
	if errors.As(err, &lost) {
		slog.WarnContext(ctx, "output file lost before launch", "session_id", tc.Identity.SessionID, "tool", lost.ToolName, "tool_call_id", lost.ToolCallID, "error", err)
		return nil
	}
	return err
}

// PresentOutput makes the file or the whole folder at rel readable. A folder
// is complete until the lifetime of ctx ends.
func PresentOutput(ctx context.Context, tc tools.ToolContext, rel string) error {
	views := tc.Host.SessionOutputViews
	if views == nil {
		return nil
	}
	if !scratch.OutputFolderRel(rel) {
		return views.VerifyAndRepairView(ctx, tc.Identity.SessionID, filepath.Clean(tc.Host.SessionOutputDir), rel)
	}
	files, _ := ctx.Value(outputFilesKey{}).(*OutputFiles)
	if files == nil {
		return tools.ErrSessionOutputUnavailable
	}
	return files.hold(ctx, tc)
}

// PresentPythonOutput serves a guest read or listing in the lifetime of the
// run that started the guest. A name without a file is left to the read.
func PresentPythonOutput(readCtx, runCtx context.Context, tc tools.ToolContext, rel string) error {
	files, ok := runCtx.Value(outputFilesKey{}).(*OutputFiles)
	if ok && files.complete() {
		return nil
	}
	err := PresentOutput(context.WithValue(readCtx, outputFilesKey{}, files), tc, rel)
	if errors.Is(err, outputviews.ErrOutputViewNotFound) || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
