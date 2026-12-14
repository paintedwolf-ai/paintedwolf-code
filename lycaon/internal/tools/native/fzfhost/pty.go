package fzfhost

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	fzf "github.com/junegunn/fzf/src"
	"github.com/lycaon/lycaon/internal/commandmode"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/fseffect"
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
	Authorizer         EffectAuthorizer
	ExecCommand        ExecCommandFunc
	Launch             lycexec.LaunchPlan
	ExpectedOptRev     string // Optional revision digest bound at prepare time.
	WriteClipboard     func(ctx context.Context, text string) error
	PopupRunner        func(ctx context.Context, tmuxPath string, args []string, env map[string]string) ([]byte, int, error)
	OnRefusal          func(kind string, reason string, err error)
	StaticHelperLookup func(name string, env map[string]string) (string, error)
}

// NativePTY adapts *fzf.HostSession to lycexec.PTY for the held-terminal path
// and portable command terminal/effect ports.
type NativePTY struct {
	session        *fzf.HostSession
	classification commandmode.FzfClassification
	tempDir        string
	hostAuth       *HostAuthority
	cancel         context.CancelFunc
	cleanupOnce    sync.Once
}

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

	runCtx, runCancel := context.WithCancel(ctx)
	hostAuth := cfg.HostAuthority
	auth := cfg.Authorizer
	if hostAuth != nil {
		hostAuth.AttachCancel(runCancel)
		if auth == nil {
			auth = hostAuth
		}
	}
	if auth == nil {
		// Fail closed: never enable capabilities via default booleans.
		auth = NewDefaultAuthorizer(PolicyConfig{AllowedRoot: cwd})
	}

	// Read FZF_DEFAULT_OPTS_FILE through the held-path owner when HostAuthority
	// is present (never raw os.ReadFile in production paths).
	var optFileBytes []byte
	if optPath := env["FZF_DEFAULT_OPTS_FILE"]; optPath != "" {
		if hostAuth != nil {
			data, _, err := hostAuth.ReadOptionFile(runCtx, optPath)
			if err != nil {
				runCancel()
				return nil, err
			}
			optFileBytes = data
		} else {
			resolved, err := resolveInsideRoot(cwd, optPath)
			if err != nil {
				runCancel()
				return nil, &RefusalError{
					Code:   "FZF_OPTS_FILE_REFUSED",
					Effect: "option-file",
					Reason: "path_outside_root",
					Detail: err.Error(),
				}
			}
			data, err := os.ReadFile(resolved)
			if err != nil {
				runCancel()
				return nil, fmt.Errorf("read FZF_DEFAULT_OPTS_FILE %q: %w", optPath, err)
			}
			optFileBytes = data
		}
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
			return nil, errors.New("fzf option file revision changed before dispatch")
		}
	}

	// Scoped temporary directory for {f}/{+f} placeholder files, guaranteed removed on Close.
	tempDir, err := os.MkdirTemp("", "pw-fzf-*")
	if err != nil {
		runCancel()
		return nil, fmt.Errorf("create fzf temp dir: %w", err)
	}
	removeTempDir := func() {
		_ = os.RemoveAll(tempDir)
	}

	execFn := cfg.ExecCommand
	if execFn == nil {
		if hostAuth != nil {
			execFn = hostAuth.ExecCommand
		} else {
			execFn = defaultConfinedExec(cwd, cfg.Launch)
		}
	}
	lookupHelper := cfg.StaticHelperLookup
	if lookupHelper == nil {
		lookupHelper = lookupInEnvPath
	}

	callbacks := buildHostCallbacks(cwd, tempDir, env, cfg, hostAuth, auth, execFn, lookupHelper)

	cols := int(cfg.WinSize.Cols)
	rows := int(cfg.WinSize.Rows)
	if cols == 0 {
		cols = int(lycexec.DefaultPTYCols)
	}
	if rows == 0 {
		rows = int(lycexec.DefaultPTYRows)
	}

	sess, err := fzf.NewHostSession(runCtx, classified.Options, cols, rows, cfg.Input, env, callbacks)
	if err != nil {
		runCancel()
		removeTempDir()
		return nil, err
	}

	return &NativePTY{
		session:        sess,
		classification: classified,
		tempDir:        tempDir,
		hostAuth:       hostAuth,
		cancel:         runCancel,
	}, nil
}

func buildHostCallbacks(
	cwd string,
	tempDir string,
	env map[string]string,
	cfg SessionConfig,
	hostAuth *HostAuthority,
	auth EffectAuthorizer,
	execFn ExecCommandFunc,
	lookupHelper func(name string, env map[string]string) (string, error),
) fzf.HostCallbacks {
	return fzf.HostCallbacks{
		ExecCommand: func(callCtx context.Context, kind string, command string, callEnv map[string]string) ([]byte, []byte, int, error) {
			if hostAuth != nil && cfg.ExecCommand == nil {
				return hostAuth.ExecCommand(callCtx, kind, command, callEnv)
			}
			if err := auth.AuthorizeCommand(callCtx, kind, command); err != nil {
				return nil, nil, 2, err
			}
			return execFn(callCtx, kind, command, callEnv)
		},
		WalkFiles: func(walkCtx context.Context, roots []string, skip []string, wopts fzf.HostWalkerOpts) ([]string, error) {
			if hostAuth != nil {
				return hostAuth.WalkFiles(walkCtx, roots, skip, wopts)
			}
			return walkAdmittedFiles(walkCtx, cwd, auth, roots, skip, wopts)
		},
		ReadHistory: func(hCtx context.Context, path string) ([]string, error) {
			if hostAuth != nil {
				return hostAuth.ReadHistoryLines(hCtx, path)
			}
			resolved, err := auth.AuthorizeHistory(hCtx, path, false)
			if err != nil {
				return nil, err
			}
			data, err := os.ReadFile(resolved) // #nosec G304 -- resolved inside admitted root
			if err != nil {
				if os.IsNotExist(err) {
					return nil, nil
				}
				return nil, err
			}
			trimmed := strings.Trim(string(data), "\n")
			if trimmed == "" {
				return nil, nil
			}
			return strings.Split(trimmed, "\n"), nil
		},
		AppendHistory: func(hCtx context.Context, path string, entry string, maxSize int) error {
			if entry == "" {
				return nil
			}
			if hostAuth != nil {
				return hostAuth.AppendHistoryLine(hCtx, path, entry, maxSize)
			}
			resolved, err := auth.AuthorizeHistory(hCtx, path, true)
			if err != nil {
				return err
			}
			var existing []string
			if data, readErr := os.ReadFile(resolved); readErr == nil { // #nosec G304 -- resolved inside admitted root
				if trimmed := strings.Trim(string(data), "\n"); trimmed != "" {
					existing = strings.Split(trimmed, "\n")
				}
			}
			existing = append(existing, entry)
			if maxSize > 0 && len(existing) > maxSize {
				existing = existing[len(existing)-maxSize:]
			}
			content := strings.Join(existing, "\n") + "\n"
			rootDir := cwd
			if evalCwd, evalErr := filepath.EvalSymlinks(cwd); evalErr == nil {
				rootDir = evalCwd
			}
			rel, err := filepath.Rel(rootDir, resolved)
			if err != nil {
				return err
			}
			_, err = fseffect.Replace(fseffect.ReplaceRequest{
				Location: fseffect.Location{Root: rootDir, Rel: rel},
				Source:   bytes.NewReader([]byte(content)),
				Mode:     0o600,
			})
			return err
		},
		WriteClipboard: func(cCtx context.Context, text string) error {
			if err := auth.AuthorizeClipboard(cCtx); err != nil {
				return err
			}
			sink := cfg.WriteClipboard
			if sink == nil && hostAuth != nil {
				sink = hostAuth.cfg.ClipboardSink
			}
			if sink == nil {
				return &RefusalError{
					Code:   "FZF_CLIPBOARD_REFUSED",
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
			closer, boundAddr, err := StartHostListener(lCtx, HostListenerConfig{
				Addr:           addr,
				APIKey:         apiKey,
				CheckAuthority: checkAuth,
				OnActions:      onActions,
				OnState:        onState,
			})
			if err != nil {
				return nil, "", err
			}
			if hostAuth != nil {
				hostAuth.TrackListener(closer)
			}
			return closer, boundAddr, nil
		},
		CreateTempFile: func(data []byte) (string, error) {
			f, err := os.CreateTemp(tempDir, "arg-*")
			if err != nil {
				return "", err
			}
			path := f.Name()
			if _, werr := f.Write(data); werr != nil {
				_ = f.Close()
				_ = os.Remove(path)
				return "", werr
			}
			if cerr := f.Close(); cerr != nil {
				_ = os.Remove(path)
				return "", cerr
			}
			return path, nil
		},
		RemoveTempFile: os.Remove,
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
	p.cleanupTempDir()
	if code == 0 && err == nil {
		return nil
	}
	return &ExitCodeError{Code: code, Err: err}
}

// Kill implements lycexec.PTY.
func (p *NativePTY) Kill() {
	p.session.Kill()
}

// Close implements io.Closer for lycexec.PTY.
func (p *NativePTY) Close() error {
	err := p.session.Close()
	p.cleanupTempDir()
	return err
}

// Pid implements lycexec.PTY (in-process native PTY has no child OS PID).
func (p *NativePTY) Pid() int { return -1 }

// Cmd implements lycexec.PTY (in-process native PTY has no *exec.Cmd).
func (p *NativePTY) Cmd() *exec.Cmd { return nil }

// Session returns the underlying HostSession for state/listener inspection.
func (p *NativePTY) Session() *fzf.HostSession { return p.session }

// OutputBytes returns the exact raw settled payload bytes emitted by the native
// fzf session, separate from PTY display frames (empty on cancel/no-match).
func (p *NativePTY) OutputBytes() []byte { return p.session.OutputBytes() }

// Classification returns the resolved FzfClassification for this session.
func (p *NativePTY) Classification() commandmode.FzfClassification { return p.classification }

// TempDir returns the scoped temp directory path (for leak assertions in tests).
func (p *NativePTY) TempDir() string { return p.tempDir }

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
	auth EffectAuthorizer,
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
			Code:   "FZF_POPUP_REFUSED",
			Effect: "popup",
			Reason: "tmux_session_missing",
			Detail: "fzf --tmux requires an active TMUX environment",
		}
		if hostAuth != nil {
			hostAuth.recordReceipt(ChildReceipt{Kind: "popup", Refused: true, RefusalCode: ref.Code, Reason: ref.Reason})
		}
		return nil, 2, ref
	}
	tmuxPath, lookErr := lookupHelper("tmux", env)
	if lookErr != nil {
		if hostAuth != nil {
			hostAuth.recordReceipt(ChildReceipt{Kind: "popup", Refused: true, RefusalCode: "FZF_POPUP_REFUSED", Reason: "tmux_helper_missing"})
		}
		return nil, 2, fmt.Errorf("fzf --tmux requires installed tmux helper: %w", lookErr)
	}
	popupArgs := buildTmuxPopupArgs(tmuxSpec, cfg.Argv)
	start := time.Now()
	var (
		out  []byte
		code int
		err  error
	)
	switch {
	case cfg.PopupRunner != nil:
		out, code, err = cfg.PopupRunner(pCtx, tmuxPath, popupArgs, env)
	case cfg.Launch.Confinement == nil && cfg.Launch.Kind == "":
		ref := &RefusalError{
			Code:   "FZF_POPUP_REFUSED",
			Effect: "popup",
			Reason: "no_launch_plan",
			Detail: "confined launch plan required for tmux popup helper",
		}
		if hostAuth != nil {
			hostAuth.recordReceipt(ChildReceipt{Kind: "popup", Refused: true, RefusalCode: ref.Code, Reason: ref.Reason})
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

func (p *NativePTY) cleanupTempDir() {
	p.cleanupOnce.Do(func() {
		if p.hostAuth != nil {
			p.hostAuth.ReleaseListeners()
		}
		if p.cancel != nil {
			p.cancel()
		}
		if p.tempDir != "" {
			_ = os.RemoveAll(p.tempDir)
		}
	})
}

func defaultConfinedExec(cwd string, launch lycexec.LaunchPlan) ExecCommandFunc {
	return func(ctx context.Context, _ string, command string, env map[string]string) ([]byte, []byte, int, error) {
		if launch.Confinement == nil && launch.Kind == "" {
			return nil, nil, 2, &RefusalError{
				Code:   "FZF_EXEC_REFUSED",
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

func walkAdmittedFiles(ctx context.Context, cwd string, auth EffectAuthorizer, roots []string, skip []string, wopts fzf.HostWalkerOpts) ([]string, error) {
	if len(roots) == 0 {
		roots = []string{"."}
	}
	skipSet := make(map[string]struct{}, len(skip))
	for _, s := range skip {
		if s != "" {
			skipSet[s] = struct{}{}
		}
	}
	var out []string
	for _, root := range roots {
		resolved, err := auth.AuthorizeWalker(ctx, root)
		if err != nil {
			return nil, err
		}
		err = filepath.WalkDir(resolved, func(path string, d fs.DirEntry, walkErr error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if walkErr != nil {
				return nil //nolint:nilerr // skip unreadable entry during fallback walk
			}
			if path == resolved {
				return nil
			}
			name := d.Name()
			if !wopts.Hidden && strings.HasPrefix(name, ".") {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				if _, skipped := skipSet[name]; skipped {
					return filepath.SkipDir
				}
				if wopts.Dir {
					if rel, rerr := filepath.Rel(cwd, path); rerr == nil {
						out = append(out, filepath.ToSlash(rel))
					}
				}
				return nil
			}
			if wopts.File {
				if rel, rerr := filepath.Rel(cwd, path); rerr == nil {
					out = append(out, filepath.ToSlash(rel))
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	slices.Sort(out)
	return out, nil
}
