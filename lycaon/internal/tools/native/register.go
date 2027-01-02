package native

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/browser/pagesession"
	"github.com/lycaon/lycaon/internal/browser/renderhandle"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/page"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/native/terminal"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// RegisterCapturePageTool registers capture_page for driving a user's web app.
func RegisterCapturePageTool(reg *tools.DefaultRegistry, pool *browser.Pool, bg *bgprocess.Registry, live page.LivePreview) error {
	if reg == nil {
		return fmt.Errorf("registry required")
	}
	if pool == nil {
		return fmt.Errorf("browser pool required")
	}
	return reg.Register(page.CaptureToolName, page.CaptureHandler(pool, bg, live))
}

// RegisterMeasurePageTool registers measure_page for render-tree geometry probes.
func RegisterMeasurePageTool(reg *tools.DefaultRegistry, pool *browser.Pool, pages *pagesession.Registry, bg *bgprocess.Registry) error {
	if reg == nil {
		return fmt.Errorf("registry required")
	}
	if pool == nil {
		return fmt.Errorf("browser pool required")
	}
	if pages == nil {
		return fmt.Errorf("page registry required")
	}
	return reg.Register(page.MeasureToolName, page.MeasureHandler(pool, pages, bg))
}

// scopedWriter writes a tool's destination file through the host write door.
func scopedWriter(boundary *sandbox.Boundary, toolName string) func(ctx context.Context, tctx tools.ToolContext, relPath string, data []byte) error {
	return func(ctx context.Context, tctx tools.ToolContext, relPath string, data []byte) error {
		if err := assertProfileWriteScope(ctx, boundary, tctx, relPath, toolName); err != nil {
			return writeScopeReject(ctx, boundary, tctx, relPath, tctx.ProfileID(), toolName, err)
		}
		resolved, err := projectpaths.ResolveWrite(ctx, boundary, tctx, relPath)
		if err != nil {
			return err
		}
		if err := replaceWholeFile(ctx, tctx, resolvedMutationTarget(resolved), bytes.NewReader(data)); err != nil {
			return err
		}
		afterSuccessfulMutationResolved(ctx, tctx, resolved)
		return nil
	}
}

func init() {
	command.SetOutputCommitter(commitCommandOutput)
}

func commitCommandOutput(ctx context.Context, tc tools.ToolContext, loc fseffect.Location, output io.Reader, appendMode bool) error {
	target := mutationTarget{Abs: filepath.Join(loc.Root, loc.Rel), Location: loc}
	if !appendMode {
		return replaceWholeFile(ctx, tc, target, output)
	}
	before, err := projectpaths.OpenForHost(loc.Root, loc.Rel)
	if os.IsNotExist(err) {
		return replaceWholeFile(ctx, tc, target, output)
	}
	if err != nil {
		return err
	}
	defer func() { _ = before.Close() }()
	hash := sha256.New()
	_, err = applyAgentStream(ctx, tc, sourceview.Edited(target.Abs), agentStreamRequest{
		Target: target, Source: io.MultiReader(io.TeeReader(before, hash), output),
		BeforeCommit: func(fseffect.Target, fseffect.Result) error {
			return verifyMutationSnapshot(ctx, loc, hex.EncodeToString(hash.Sum(nil)), false)
		},
	})
	return err
}

// replaceWholeFile makes content the file at target, whatever is there.
func replaceWholeFile(ctx context.Context, tc tools.ToolContext, target mutationTarget, content io.Reader) error {
	checked, err := checkTaken(ctx, tc, nil, taking{}, target)
	if err != nil {
		return err
	}
	result, err := applyAgentStream(ctx, tc, checked, agentStreamRequest{Target: target, Source: content})
	if result.Publication.Committed() {
		checked.Report(ctx, tc)
	}
	return err
}

// RegisterRenderViewTool registers render_view for authored mockup rasterization.
func RegisterRenderViewTool(reg *tools.DefaultRegistry, boundary *sandbox.Boundary, raster *browser.Rasterizer, handleStore renderhandle.Store) error {
	if reg == nil {
		return fmt.Errorf("registry required")
	}
	if raster == nil {
		return fmt.Errorf("browser rasterizer required")
	}
	destWriter := scopedWriter(boundary, page.RenderViewToolName)
	return reg.Register(page.RenderViewToolName, page.RenderViewHandler(raster, destWriter, handleStore))
}

// RegisterViewImageTool registers view_image for inspecting images visually.
func RegisterViewImageTool(reg *tools.DefaultRegistry, deps page.ViewImageDeps) error {
	if reg == nil {
		return fmt.Errorf("registry required")
	}
	return reg.Register(page.ViewImageToolName, page.ViewImageHandler(deps))
}

// RegisterViewVideoTool registers view_video for drawing frames from recordings.
func RegisterViewVideoTool(reg *tools.DefaultRegistry, deps page.ViewVideoDeps) error {
	if reg == nil {
		return fmt.Errorf("registry required")
	}
	if deps.Pool == nil {
		return fmt.Errorf("browser pool required")
	}
	return reg.Register(page.ViewVideoToolName, page.ViewVideoHandler(deps))
}

// RegisterPageSessionTools registers page_open / page_act / page_snapshot / page_close.
func RegisterPageSessionTools(reg *tools.DefaultRegistry, pool *browser.Pool, pages *pagesession.Registry, bg *bgprocess.Registry, live page.LivePreview, objectives ...progress.Store) error {
	if reg == nil {
		return fmt.Errorf("registry required")
	}
	if pool == nil {
		return fmt.Errorf("browser pool required")
	}
	if pages == nil {
		return fmt.Errorf("page registry required")
	}
	if err := reg.Register(page.OpenToolName, page.OpenHandler(pool, pages, bg, live)); err != nil {
		return err
	}
	if err := reg.Register(page.ActToolName, page.ActHandler(pages, live, objectives...)); err != nil {
		return err
	}
	if err := reg.Register(page.SnapshotToolName, page.SnapshotHandler(pages, live)); err != nil {
		return err
	}
	return reg.Register(page.CloseToolName, page.CloseHandler(pages, live))
}

// RegisterTerminalSessionTools registers terminal_open/send/read/snapshot/close.
func RegisterTerminalSessionTools(reg *tools.DefaultRegistry, bg *bgprocess.Registry) error {
	if reg == nil {
		return fmt.Errorf("registry required")
	}
	if bg == nil {
		return fmt.Errorf("background registry required")
	}
	if err := reg.Register(terminal.OpenToolName, terminal.OpenHandler(bg)); err != nil {
		return err
	}
	if err := reg.Register(terminal.SendToolName, terminal.SendHandler(bg)); err != nil {
		return err
	}
	if err := reg.Register(terminal.ReadToolName, terminal.ReadHandler(bg)); err != nil {
		return err
	}
	if err := reg.Register(terminal.SnapshotToolName, terminal.SnapshotHandler(bg)); err != nil {
		return err
	}
	return reg.Register(terminal.CloseToolName, terminal.CloseHandler(bg))
}
