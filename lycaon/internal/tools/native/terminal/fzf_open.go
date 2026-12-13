package terminal

import (
	"context"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/fzfhost"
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
	env := lycexec.MergeInlineEnv(req.InlineEnv, stage.Env)
	auth := fzfhost.NewDefaultAuthorizer(fzfhost.PolicyConfig{
		AllowedRoot:       allowedRoot,
		AllowExec:         req.Launch.Confinement != nil || req.Launch.Kind != "",
		AllowHistoryRead:  true,
		AllowHistoryWrite: true,
		AllowListen:       tools.LocalNetworkGrantOf(tctx).Listen,
		AllowWalker:       true,
	})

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
				Argv:       argv,
				Cwd:        cwd,
				Env:        env,
				WinSize:    size,
				Authorizer: auth,
				Launch:     req.Launch,
			})
		},
	)
}
