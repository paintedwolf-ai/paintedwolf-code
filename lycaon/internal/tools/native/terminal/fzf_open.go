package terminal

import (
	"context"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/fzfhost"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func startNativeFzfPTY(
	ctx context.Context,
	bg *bgprocess.Registry,
	tctx tools.ToolContext,
	cwd string,
	req hostcmd.Request,
	runner *hostcmd.Runner,
	winsize lycexec.WinSize,
	facts confine.SpawnFacts,
) (string, error) {
	stage := req.Stages[0]
	argv := make([]string, 0, len(stage.Args)+1)
	argv = append(argv, "fzf")
	argv = append(argv, stage.Args...)

	allowedRoot := tctx.ActiveRootPath()
	if allowedRoot == "" {
		allowedRoot = cwd
	}
	boundary := sandbox.NewBoundary(sandbox.Config{
		ProjectRootRequired: true,
		RejectSymlinkEscape: true,
	}, nil)
	paths, err := projectpaths.NewProgramPaths(ctx, boundary, tctx, cwd)
	if err != nil {
		return "", err
	}

	env := lycexec.MergeInlineEnv(req.InlineEnv, stage.Env)
	hostAuth := fzfhost.NewHostAuthority(fzfhost.HostAuthorityConfig{
		ToolContext: tctx,
		Paths:       paths,
		Launch:      req.Launch,
		AllowedRoot: allowedRoot,
	})

	// Bind FZF_DEFAULT_OPTS_FILE revision at prepare time through the held-path
	// owner, matching IS04's option-file revision binding contract.
	var expectedOptRev string
	if optPath := env["FZF_DEFAULT_OPTS_FILE"]; optPath != "" {
		_, rev, optErr := hostAuth.ReadOptionFile(ctx, optPath)
		if optErr != nil {
			return "", optErr
		}
		expectedOptRev = rev
	}

	return bg.Terminal.StartNativePTY(
		ctx,
		tctx.Identity.SessionID,
		tctx.Identity.ParentSessionID,
		tctx.Identity.ProjectID,
		req,
		runner,
		winsize,
		facts,
		func(runCtx context.Context, size lycexec.WinSize) (lycexec.PTY, error) {
			return fzfhost.StartSession(runCtx, fzfhost.SessionConfig{
				Argv:           argv,
				Cwd:            cwd,
				Env:            env,
				WinSize:        size,
				HostAuthority:  hostAuth,
				Launch:         req.Launch,
				ExpectedOptRev: expectedOptRev,
			})
		},
	)
}
