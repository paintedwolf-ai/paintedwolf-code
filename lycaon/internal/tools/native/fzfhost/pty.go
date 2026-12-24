package fzfhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	fzf "github.com/junegunn/fzf/src"
	"github.com/lycaon/lycaon/internal/commandmode"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/policycode"
)

// ExitCodeError carries a concrete process exit code for in-process PTYs.
type ExitCodeError struct {
	Code int
	Err  error
}

func (e *ExitCodeError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("exit status %d", e.Code)
}

// ExitCode returns the numeric exit status.
func (e *ExitCodeError) ExitCode() int { return e.Code }

// Unwrap returns any underlying error.
func (e *ExitCodeError) Unwrap() error { return e.Err }

// ExecCommandFunc executes an admitted fzf callback command (preview, reload,
// execute, transform, become, FZF_DEFAULT_COMMAND).
type ExecCommandFunc func(ctx context.Context, kind string, command string, env map[string]string) (stdout []byte, stderr []byte, exitCode int, err error)

// SessionConfig configures one isolated native fzf PTY/interactive session.
type SessionConfig struct {
	Argv               []string
	Cwd                string
	Env                map[string]string
	WinSize            lycexec.WinSize
	Input              io.Reader // Nil in terminal_open (triggers FZF_DEFAULT_COMMAND or walker).
	HostAuthority      *HostAuthority
	Authorizer         *DefaultAuthorizer
	ExecCommand        ExecCommandFunc
	Launch             lycexec.LaunchPlan
	ExpectedOptRev     string // Optional revision digest bound at prepare time.
	WriteClipboard     func(ctx context.Context, text string) error
	popupRunner        func(ctx context.Context, tmuxPath string, args []string, env map[string]string) ([]byte, int, error)
	OnRefusal          func(kind string, reason string, err error)
	staticHelperLookup func(name string, env map[string]string) (string, error)
}

// NativePTY adapts *fzf.HostSession to lycexec.PTY for the held-terminal path
// and portable command terminal/effect ports.
type NativePTY struct {
	session        *fzf.HostSession
	classification commandmode.FzfClassification
	temps          *fseffect.PrivateFiles
	hostAuth       *HostAuthority
	cancel         context.CancelFunc
	cleanupOnce    sync.Once
}

// errConflictingEffectOwners reports host wiring that gives a session both
// HostAuthority and a separate effect owner; it is a host fault, not a refusal.
var errConflictingEffectOwners = errors.New("fzf session wiring has more than one effect owner")

// StartSession classifies argv/env/option-file with the shared commandmode
// classifier, verifies revision bindings, and starts an isolated native fzf PTY.
func StartSession(ctx context.Context, cfg SessionConfig) (*NativePTY, error) {
	env := make(map[string]string, len(cfg.Env))
	for k, v := range cfg.Env {
		env[k] = v
	}
	cwd := strings.TrimSpace(cfg.Cwd)
	if cwd == "" {
		return nil, errors.New("fzf session requires an admitted cwd")
	}

	hostAuth := cfg.HostAuthority
	if hostAuth != nil && (cfg.Authorizer != nil || cfg.ExecCommand != nil || cfg.WriteClipboard != nil) {
		return nil, errConflictingEffectOwners
	}
	runCtx, runCancel := context.WithCancel(ctx)
	var auth effectAuthorizer
	switch {
	case hostAuth != nil:
		hostAuth.AttachCancel(runCancel)
		auth = hostAuth
		cfg.Launch = hostAuth.cfg.Launch
	case cfg.Authorizer != nil:
		auth = cfg.Authorizer
	default:
		auth = NewDefaultAuthorizer(PolicyConfig{AllowedRoot: cwd})
	}

	var optFileBytes []byte
	if optPath := env["FZF_DEFAULT_OPTS_FILE"]; optPath != "" {
		if hostAuth == nil {
			runCancel()
			return nil, &RefusalError{Code: policycode.FzfOptsFileRefused, Effect: "option-file", Reason: "no_path_owner"}
		}
		data, _, err := hostAuth.ReadOptionFile(runCtx, optPath)
		if err != nil {
			runCancel()
			return nil, err
		}
		optFileBytes = data
	}

	classified, err := commandmode.ClassifyFzfInvocation(cfg.Argv, env, optFileBytes, true)
	if err != nil {
		runCancel()
		return nil, err
	}
	if cfg.ExpectedOptRev != "" {
		sum := sha256.Sum256(optFileBytes)
		if hex.EncodeToString(sum[:]) != cfg.ExpectedOptRev {
			runCancel()
			return nil, &RefusalError{
				Code:   policycode.FzfOptsFileRefused,
				Effect: "option-file",
				Reason: "revision_changed",
				Detail: "fzf option file revision changed before dispatch",
			}
		}
	}

	// Scoped temporary directory for {f}/{+f} placeholder files, guaranteed removed on Close.
	temps, err := fseffect.NewPrivateFiles(defaultMaxWalkerOutputBytes)
	if err != nil {
		runCancel()
		return nil, fmt.Errorf("create fzf temp dir: %w", err)
	}
	context.AfterFunc(runCtx, func() { _ = temps.Close() })

	execFn := cfg.ExecCommand
	if hostAuth == nil && execFn == nil {
		execFn = defaultConfinedExec(cwd, cfg.Launch)
	}
	lookupHelper := cfg.staticHelperLookup
	if lookupHelper == nil {
		lookupHelper = lookupInEnvPath
	}

	callbacks := buildHostCallbacks(runCtx, cwd, temps, env, cfg, hostAuth, auth, execFn, lookupHelper)

	cols := int(cfg.WinSize.Cols)
	rows := int(cfg.WinSize.Rows)
	if cols == 0 {
		cols = int(lycexec.DefaultPTYCols)
	}
	if rows == 0 {
		rows = int(lycexec.DefaultPTYRows)
	}

	if addr, ok := classified.Options.ListenAddress(); ok {
		if err := auth.AuthorizeListen(runCtx, addr, classified.Options.ListenUnsafe); err != nil {
			runCancel()
			if cfg.OnRefusal != nil {
				cfg.OnRefusal("listen", "not_granted", err)
			}
			if closeErr := temps.Close(); closeErr != nil {
				return nil, errors.Join(err, closeErr)
			}
			return nil, err
		}
		if !addr.IsLocal() && env["FZF_API_KEY"] == "" {
			ref := &RefusalError{
				Code:   policycode.FzfListenRefused,
				Effect: "listen",
				Reason: "api_key_required",
				Detail: "FZF_API_KEY is required to allow remote access",
			}
			runCancel()
			if cfg.OnRefusal != nil {
				cfg.OnRefusal("listen", ref.Reason, ref)
			}
			if closeErr := temps.Close(); closeErr != nil {
				return nil, errors.Join(ref, closeErr)
			}
			return nil, ref
		}
	}

	sess, err := fzf.NewHostSession(runCtx, classified.Options, cols, rows, cfg.Input, env, callbacks)
	if err != nil {
		runCancel()
		if closeErr := temps.Close(); closeErr != nil {
			return nil, errors.Join(err, closeErr)
		}
		return nil, err
	}

	return &NativePTY{
		session:        sess,
		classification: classified,
		temps:          temps,
		hostAuth:       hostAuth,
		cancel:         runCancel,
	}, nil
}

func buildHostCallbacks(
	ctx context.Context,
	cwd string,
	temps *fseffect.PrivateFiles,
	env map[string]string,
	cfg SessionConfig,
	hostAuth *HostAuthority,
	auth effectAuthorizer,
	execFn ExecCommandFunc,
	lookupHelper func(name string, env map[string]string) (string, error),
) fzf.HostCallbacks {
	return fzf.HostCallbacks{
		ExecCommand: func(callCtx context.Context, kind string, command string, callEnv map[string]string) ([]byte, []byte, int, error) {
			if hostAuth != nil {
				return hostAuth.ExecCommand(callCtx, kind, command, callEnv)
			}
			if err := auth.AuthorizeCommand(callCtx, kind, command); err != nil {
				return nil, nil, 2, err
			}
			return execFn(callCtx, kind, command, callEnv)
		},
		WalkFiles: func(walkCtx context.Context, roots []string, skip []string, wopts fzf.HostWalkerOpts) ([]string, error) {
			if hostAuth == nil {
				return nil, &RefusalError{Code: policycode.FzfWalkerRefused, Effect: "walker", Reason: "no_path_owner"}
			}
			return hostAuth.WalkFiles(walkCtx, roots, skip, wopts)
		},
		ReadHistory: func(hCtx context.Context, path string) ([]string, error) {
			if hostAuth == nil {
				return nil, &RefusalError{Code: policycode.FzfHistoryRefused, Effect: "history", Reason: "no_path_owner"}
			}
			return hostAuth.ReadHistoryLines(hCtx, path)
		},
		AppendHistory: func(hCtx context.Context, path string, entry string, maxSize int) error {
			if hostAuth == nil {
				return &RefusalError{Code: policycode.FzfHistoryRefused, Effect: "history", Reason: "no_path_owner"}
			}
			return hostAuth.AppendHistoryLine(hCtx, path, entry, maxSize)
		},
		WriteClipboard: func(cCtx context.Context, text string) error {
			if err := auth.AuthorizeClipboard(cCtx); err != nil {
				return err
			}
			sink := cfg.WriteClipboard
			if hostAuth != nil {
				sink = hostAuth.cfg.ClipboardSink
			}
			if sink == nil {
				return &RefusalError{
					Code:   policycode.FzfClipboardRefused,
					Effect: "clipboard",
					Reason: "no_clipboard_sink",
				}
			}
			return sink(cCtx, text)
		},
		OpenPopup: func(pCtx context.Context, tmuxSpec string, _ []string) ([]byte, int, error) {
			return runTmuxPopupHelper(pCtx, cwd, tmuxSpec, env, cfg, hostAuth, auth, lookupHelper)
		},
		StartListener: func(lCtx context.Context, addr fzf.HostListenAddr, unsafe bool, apiKey string, onActions func(spec string) error, onState func() map[string]any) (io.Closer, string, error) {
			if err := auth.AuthorizeListen(lCtx, addr, unsafe); err != nil {
				return nil, "", err
			}
			if addr.Sock != "" {
				resolved, err := resolveInsideRoot(cwd, addr.Sock)
				if err != nil {
					return nil, "", err
				}
				addr.Sock = resolved
			}
			checkAuth := func(checkCtx context.Context, boundAddr fzf.HostListenAddr) error {
				if hostAuth != nil {
					return hostAuth.CheckListenAuthority(checkCtx, boundAddr, unsafe)
				}
				return auth.AuthorizeListen(checkCtx, boundAddr, unsafe)
			}
			listenerCfg := hostListenerConfig{
				Addr:           addr,
				APIKey:         apiKey,
				CheckAuthority: checkAuth,
				OnActions:      onActions,
				OnState:        onState,
			}
			if hostAuth != nil {
				listenerCfg.WatchAuthority = hostAuth.WatchListenAuthority
			}
			listener, err := startHostListener(lCtx, listenerCfg)
			if err != nil {
				return nil, "", err
			}
			if hostAuth != nil {
				hostAuth.trackListener(listener)
			}
			return listener, listener.addr, nil
		},
		CreateTempFile: func(data []byte) (string, error) {
			if hostAuth != nil {
				if err := hostAuth.CheckCurrentAuthority(ctx); err != nil {
					return "", err
				}
			}
			return temps.Create(ctx, data)
		},
		RemoveTempFile: temps.Remove,
		OnRefusal:      cfg.OnRefusal,
	}
}

// Read implements io.Reader for lycexec.PTY.
func (p *NativePTY) Read(b []byte) (int, error) { return p.session.Read(b) }

// Write implements io.Writer for lycexec.PTY.
func (p *NativePTY) Write(b []byte) (int, error) { return p.session.Write(b) }

// Resize implements lycexec.PTY.
func (p *NativePTY) Resize(size lycexec.WinSize) error {
	return p.session.Resize(int(size.Cols), int(size.Rows))
}

// Wait implements lycexec.PTY, returning *ExitCodeError on non-zero status.
func (p *NativePTY) Wait() error {
	code, err := p.session.Wait()
	if closeErr := p.cleanupTempDir(); closeErr != nil {
		err = errors.Join(err, closeErr)
	}
	if code == 0 {
		return err
	}
	return &ExitCodeError{Code: code, Err: err}
}

// Kill implements lycexec.PTY.
func (p *NativePTY) Kill() {
	p.session.Kill()
	_ = p.cleanupTempDir() // Wait or Close reports cleanup failures.
}

// Close implements io.Closer for lycexec.PTY.
func (p *NativePTY) Close() error {
	return errors.Join(p.session.Close(), p.cleanupTempDir())
}

// Pid implements lycexec.PTY (in-process native PTY has no child OS PID).
func (p *NativePTY) Pid() int { return -1 }

// Cmd implements lycexec.PTY (in-process native PTY has no *exec.Cmd).
func (p *NativePTY) Cmd() *exec.Cmd { return nil }

// Session returns the underlying HostSession for state/listener inspection.
func (p *NativePTY) Session() *fzf.HostSession { return p.session }

// Classification returns the resolved FzfClassification for this session.
func (p *NativePTY) Classification() commandmode.FzfClassification { return p.classification }

// TempDir returns the scoped temp directory path (for leak assertions in tests).
func (p *NativePTY) TempDir() string { return p.temps.Dir() }

// ChildReceipts returns a snapshot of recorded child command receipts.
func (p *NativePTY) ChildReceipts() []ChildReceipt {
	if p.hostAuth == nil {
		return nil
	}
	return p.hostAuth.ChildReceipts()
}

func runTmuxPopupHelper(
	pCtx context.Context,
	cwd string,
	tmuxSpec string,
	env map[string]string,
	cfg SessionConfig,
	hostAuth *HostAuthority,
	auth effectAuthorizer,
	lookupHelper func(name string, env map[string]string) (string, error),
) ([]byte, int, error) {
	if err := auth.AuthorizePopup(pCtx, tmuxSpec); err != nil {
		if hostAuth != nil {
			code, reason := structuredReceiptOutcome(err)
			hostAuth.recordReceipt(ChildReceipt{Kind: "popup", Refused: true, RefusalCode: code, Reason: reason})
		}
		return nil, 2, err
	}
	if strings.TrimSpace(env["TMUX"]) == "" {
		ref := &RefusalError{
			Code:   policycode.FzfPopupRefused,
			Effect: "popup",
			Reason: "tmux_session_missing",
			Detail: "fzf --tmux requires an active TMUX environment",
		}
		if hostAuth != nil {
			hostAuth.recordReceipt(ChildReceipt{Kind: "popup", Refused: true, RefusalCode: ref.Code.String(), Reason: ref.Reason})
		}
		return nil, 2, ref
	}
	tmuxPath, lookErr := lookupHelper("tmux", env)
	if lookErr != nil {
		ref := &RefusalError{
			Code:   policycode.FzfPopupRefused,
			Effect: "popup",
			Reason: "tmux_helper_missing",
			Detail: lookErr.Error(),
		}
		if hostAuth != nil {
			hostAuth.recordReceipt(ChildReceipt{Kind: "popup", Refused: true, RefusalCode: ref.Code.String(), Reason: ref.Reason})
		}
		return nil, 2, ref
	}
	popupArgs := buildTmuxPopupArgs(tmuxSpec, cfg.Argv)
	start := time.Now()
	var (
		out  []byte
		code int
		err  error
	)
	switch {
	case cfg.popupRunner != nil:
		out, code, err = cfg.popupRunner(pCtx, tmuxPath, popupArgs, env)
	case cfg.Launch.Confinement == nil && cfg.Launch.Kind == "":
		ref := &RefusalError{
			Code:   policycode.FzfPopupRefused,
			Effect: "popup",
			Reason: "no_launch_plan",
			Detail: "confined launch plan required for tmux popup helper",
		}
		if hostAuth != nil {
			hostAuth.recordReceipt(ChildReceipt{Kind: "popup", Refused: true, RefusalCode: ref.Code.String(), Reason: ref.Reason})
		}
		return nil, 2, ref
	default:
		out, code, err = lycexec.Run(pCtx, tmuxPath, popupArgs, lycexec.ExecOpts{
			Dir:       cwd,
			InlineEnv: env,
			Launch:    cfg.Launch,
		})
	}
	if hostAuth != nil {
		rec := ChildReceipt{
			Kind:        "popup",
			ExitCode:    code,
			StdoutBytes: len(out),
			Duration:    time.Since(start),
		}
		if err != nil {
			rec.RefusalCode, rec.Reason = structuredReceiptOutcome(err)
		}
		hostAuth.recordReceipt(rec)
	}
	return out, code, err
}

func buildTmuxPopupArgs(tmuxSpec string, argv []string) []string {
	args := []string{"display-popup", "-E"}
	if tmuxSpec != "" {
		args = append(args, "-T", tmuxSpec)
	}
	if len(argv) > 0 {
		args = append(args, "--")
		args = append(args, argv...)
	}
	return args
}

func (p *NativePTY) cleanupTempDir() error {
	p.cleanupOnce.Do(func() {
		if p.hostAuth != nil {
			p.hostAuth.ReleaseListeners()
		}
		if p.cancel != nil {
			p.cancel()
		}
	})
	return p.temps.Close()
}

func defaultConfinedExec(cwd string, launch lycexec.LaunchPlan) ExecCommandFunc {
	return func(ctx context.Context, _ string, command string, env map[string]string) ([]byte, []byte, int, error) {
		if launch.Confinement == nil && launch.Kind == "" {
			return nil, nil, 2, &RefusalError{
				Code:   policycode.FzfExecRefused,
				Effect: "exec",
				Reason: "no_launch_plan",
				Detail: "confined launch plan required for callback command execution",
			}
		}
		out, code, err := lycexec.Run(ctx, "sh", []string{"-c", command}, lycexec.ExecOpts{
			Dir:       cwd,
			InlineEnv: env,
			Launch:    launch,
		})
		return out, nil, code, err
	}
}

func lookupInEnvPath(name string, env map[string]string) (string, error) {
	pathVal := env["PATH"]
	if pathVal == "" {
		return "", fmt.Errorf("%s not found in invocation PATH", name)
	}
	for _, dir := range filepath.SplitList(pathVal) {
		if dir == "" {
			continue
		}
		candidate := filepath.Join(dir, name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%s not found in invocation PATH", name)
}
