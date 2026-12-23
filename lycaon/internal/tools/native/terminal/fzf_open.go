package terminal

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/fzfhost"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func startNativeFzfPTY(
	ctx context.Context,
	bg *bgprocess.Registry,
	cfg openConfig,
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
	paths, err := projectpaths.NewProgramPaths(ctx, cfg.boundary, tctx, cwd)
	if err != nil {
		return "", err
	}

	var (
		receiptMu   sync.Mutex
		boundHandle string
		pendingRecs []bgprocess.PTYChildReceipt
	)
	recordChild := func(r fzfhost.ChildReceipt) {
		rec := bgprocess.PTYChildReceipt{
			Kind:        r.Kind,
			ExitCode:    r.ExitCode,
			StdoutBytes: r.StdoutBytes,
			StderrBytes: r.StderrBytes,
			DurationMS:  r.Duration.Milliseconds(),
			Refused:     r.Refused,
			RefusalCode: r.RefusalCode,
			Reason:      r.Reason,
		}
		receiptMu.Lock()
		h := boundHandle
		if h == "" {
			pendingRecs = append(pendingRecs, rec)
			receiptMu.Unlock()
			return
		}
		receiptMu.Unlock()
		bg.Terminal.RecordPTYChildReceipt(tctx.Identity.SessionID, h, rec)
	}

	authCfg := fzfhost.HostAuthorityConfig{
		ToolContext:    tctx,
		Paths:          paths,
		Launch:         req.Launch,
		AllowedRoot:    allowedRoot,
		OnChildReceipt: recordChild,
		Tool:           OpenToolName,
		WriteHistory:   cfg.writeHistory,
	}
	if cfg.listenGrant.Current != nil {
		authCfg.ListenGrant = fzfhost.ListenGrant{
			Current: func(checkCtx context.Context) confine.LocalNetworkGrant {
				return cfg.listenGrant.Current(checkCtx, tctx)
			},
			Watch: cfg.listenGrant.Watch,
		}
	}

	env := lycexec.MergeInlineEnv(req.InlineEnv, stage.Env)
	hostAuth := fzfhost.NewHostAuthority(authCfg)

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

	handle, err := bg.Terminal.StartNativePTY(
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
	if err != nil {
		return "", err
	}

	receiptMu.Lock()
	boundHandle = handle
	flushed := pendingRecs
	pendingRecs = nil
	receiptMu.Unlock()
	for _, rec := range flushed {
		bg.Terminal.RecordPTYChildReceipt(tctx.Identity.SessionID, handle, rec)
	}
	return handle, nil
}
