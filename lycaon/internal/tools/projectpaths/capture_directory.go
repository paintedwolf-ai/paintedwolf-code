package projectpaths

import (
	"context"
	"os"
	"slices"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/tools"
)

// Captures keep native executable lookup and use the command program's checked cwd.
type capturePaths struct {
	confine.LaunchPaths
	directory *ProgramPaths
}

func (p capturePaths) OpenCwd(ctx context.Context) (*os.File, error) {
	return p.directory.OpenCwd(ctx)
}

// BindCaptureDirectory runs before approval and again at the command door.
// Direct command callers without a prior review bind at that door.
func BindCaptureDirectory(ctx context.Context, tc *tools.ToolContext, plan *commandsurface.Plan) error {
	capture := tc.Execution.Capture
	if capture == nil {
		dir, display, err := CommandCwd(ctx, *tc, plan.IO.Cwd)
		if err != nil {
			return err
		}
		paths, err := NewProgramPaths(ctx, nil, *tc, dir)
		if err != nil {
			return err
		}
		capture = &tools.CaptureDirectory{
			Abs: paths.Directory(), Display: display,
			Paths: capturePaths{confine.NativeLaunchPaths(dir), paths},
		}
	} else if err := capture.Check(ctx); err != nil {
		return callCwdReject(ctx, policycode.CwdNotDirectory, capture.Display, err)
	}
	if tc.Execution.VerificationCheck {
		if area, _, _, ok := sessionRel(*tc, capture.Abs); ok && area == projectroot.VirtualScratchLabel {
			return callCwdReject(ctx, policycode.CwdScratchNotVerification, capture.Display, nil)
		}
	}
	plan.IO.Cwd = capture.Abs
	files := append(plan.WritePaths(), plan.ReadPaths()...)
	if tc.Execution.Capture == nil {
		capture.Files = files
		tc.Execution.Capture = capture
	} else if !slices.Equal(files, capture.Files) {
		return confine.ErrLaunchIdentityChanged
	}
	return nil
}
