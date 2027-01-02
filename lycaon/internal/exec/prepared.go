package exec

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/installbinding"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/sandboxmark"
)

type preparedLifecycle struct {
	once            sync.Once
	mu              sync.Mutex
	started, closed bool
	cleanup         func()
	untrack         func()
	record          func(osprocess.Incarnation) error
	confirm         func(context.Context, *exec.Cmd, int) error
	executablePath  string
	kind            LaunchKind
	launchMark      sandboxmark.Launch
	leavesPrograms  bool
	exitReport      *os.File // where a relay confirms its service's exit
}

// leavesPrograms reports LaunchPlan.leavesPrograms of a prepared command.
func leavesPrograms(cmd *exec.Cmd) bool {
	value, ok := preparedLifecycles.Load(cmd)
	return ok && value.(*preparedLifecycle).leavesPrograms
}

var preparedLifecycles sync.Map

// launchEnvironment builds the final child environment and captured cwd for opts.
func launchEnvironment(opts ExecOpts, stageEnv map[string]string, terminal bool) (*exec.Cmd, string, error) {
	final := &exec.Cmd{}
	if err := configureStageCmdEnv(final, opts, stageEnv); err != nil {
		return nil, "", err
	}
	if final.Env == nil {
		final.Env = os.Environ()
	}
	if terminal {
		final.Env = applyDefaultTERM(final.Env, opts.Env, opts.InlineEnv)
	}
	cwd := final.Dir
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return nil, "", err
		}
	}
	if !filepath.IsAbs(cwd) {
		parent, err := os.Getwd()
		if err != nil {
			return nil, "", err
		}
		cwd = parent + string(filepath.Separator) + cwd
	}
	return final, cwd, nil
}

// LaunchLookup reports the program a launch with opts would select for name:
// the same final PATH, captured cwd and not-found refusal, without starting
// anything. opts.Dir must be the absolute directory the launch would use.
func LaunchLookup(name string, opts ExecOpts) (string, error) {
	if !filepath.IsAbs(opts.Dir) {
		return "", fmt.Errorf("launch lookup requires the absolute launch directory")
	}
	final, cwd, err := launchEnvironment(opts, nil, false)
	if err != nil {
		return "", err
	}
	return resolveLaunchEntry(name, cwd, final.Env)
}

func prepareNativeCommand(ctx context.Context, name string, args []string, opts ExecOpts, stageEnv map[string]string, terminal string) (*exec.Cmd, func(), error) {
	final, cwd, err := launchEnvironment(opts, stageEnv, terminal != "")
	if err != nil {
		return nil, nil, err
	}
	paths := opts.Launch.PathAuthority
	if paths == nil {
		if opts.Launch.Kind == LaunchAgentCommand && opts.Launch.CurrentAuthority == nil {
			return nil, nil, fmt.Errorf("agent launch requires current execution authority or an explicit path authority")
		}
		paths = confine.NativeLaunchPaths(cwd)
	} else if opts.Dir == "" {
		held, err := paths.OpenCwd(ctx)
		if err != nil {
			return nil, nil, err
		}
		if held == nil {
			return nil, nil, fmt.Errorf("cwd authority returned no metadata handle")
		}
		if filepath.IsAbs(held.Name()) {
			cwd = held.Name()
		}
		_ = held.Close()
	}
	selected, err := resolveLaunchEntry(name, cwd, final.Env)
	if err != nil {
		return nil, nil, err
	}
	limits := opts.Launch.InputLimits
	if limits == (confine.LaunchVectorLimits{}) {
		limits, err = confine.NativeVectorLimits()
		if err != nil {
			return nil, nil, err
		}
	}
	metadataPath := selected
	if !filepath.IsAbs(metadataPath) {
		metadataPath = cwd + string(filepath.Separator) + metadataPath
	}
	if err := installbinding.Verify(metadataPath); err != nil {
		return nil, nil, err
	}
	inputs, err := confine.CaptureProcessInputs(ctx, metadataPath, paths, limits)
	if err != nil {
		return nil, nil, err
	}
	ownedCtx, cancel := context.WithCancel(ctx)
	ctx = ownedCtx
	self, err := os.Executable()
	if err != nil {
		cancel()
		_ = inputs.Close()
		return nil, nil, err
	}
	if err := installbinding.Verify(self); err != nil {
		cancel()
		_ = inputs.Close()
		return nil, nil, err
	}
	// Choose actual enforcement before constructing the native helper. An
	// explicitly unconfined host disposition never removes an inherited boundary.
	boundary := confine.Confinement{HostExecution: true}
	if opts.Launch.Confinement != nil {
		boundary = *opts.Launch.Confinement
	}
	boundary.Process = opts.Child
	boundary.Process.Terminal = terminal
	args, final.Env, err = confine.ResolveSocketArguments(opts.Launch.Confinement, args, final.Env)
	if err != nil {
		cancel()
		_ = inputs.Close()
		return nil, nil, err
	}
	mark, err := prepareLaunchMark(opts.Launch.Kind, boundary)
	if err != nil {
		cancel()
		_ = inputs.Close()
		return nil, nil, err
	}
	cmd, baseCleanup, err := confine.CommandWithLaunchMark(ctx, self, name, args, boundary, mark)
	if err != nil {
		mark.Remove()
		cancel()
		_ = inputs.Close()
		return nil, nil, err
	}
	check := func(current context.Context) error {
		if err := current.Err(); err != nil {
			return err
		}
		if err := opts.Launch.validate(); err != nil {
			return err
		}
		if opts.Launch.CurrentAuthority != nil {
			return opts.Launch.CurrentAuthority(current)
		}
		return nil
	}
	inputs.AttributeTo(boundary)
	release, err := confine.BindProcessInputs(ctx, cmd, inputs, selected, name, args, final.Env, check)
	if err != nil {
		cancel()
		baseCleanup()
		mark.Remove()
		_ = inputs.Close()
		return nil, nil, err
	}
	state := &preparedLifecycle{
		record: opts.Launch.startRecorder(opts.Dir), executablePath: metadataPath, kind: opts.Launch.Kind, launchMark: mark,
		leavesPrograms: opts.Launch.leavesPrograms(),
		confirm:        LaunchPlan{BeginWriteAccess: opts.Launch.BeginWriteAccess, Confinement: opts.Launch.Confinement}.confirmStage,
	}
	state.cleanup = func() {
		cancel()
		release()
		baseCleanup()
		mark.Remove()
		_ = inputs.Close()
	}
	preparedLifecycles.Store(cmd, state)
	cleanup := func() {
		state.once.Do(func() {
			preparedLifecycles.Delete(cmd)
			state.mu.Lock()
			state.closed = true
			untrack := state.untrack
			state.untrack = nil
			if state.exitReport != nil {
				_ = state.exitReport.Close()
			}
			state.mu.Unlock()
			if untrack != nil {
				untrack()
			}
			state.cleanup()
		})
	}
	return cmd, cleanup, nil
}

func resolveLaunchEntry(name, cwd string, environment []string) (string, error) {
	if strings.ContainsRune(name, '/') || strings.ContainsRune(name, filepath.Separator) {
		path := name
		if !filepath.IsAbs(path) {
			path = cwd + string(filepath.Separator) + path
		}
		found, err := lookExecutable(path)
		if err != nil {
			return "", startRefusal(name, path, err)
		}
		if filepath.IsAbs(name) {
			return found, nil
		}
		return strings.TrimPrefix(found, cwd+string(filepath.Separator)), nil
	}
	var path string
	for _, entry := range environment {
		if value, ok := strings.CutPrefix(entry, "PATH="); ok {
			path = value
		}
	}
	selected, err := LookPathAt(name, path, cwd)
	if err == nil {
		return selected, nil
	}
	if unusable := unusableInPath(name, path, cwd); unusable != "" {
		return "", confine.ClassifyExecError(unusable, syscall.EACCES)
	}
	return "", &confine.CommandNotFoundError{Name: name}
}

// startRefusal gives a program that was looked up by path the reason the system
// has for not starting it. Lookup failed with err, which can name none.
func startRefusal(name, path string, err error) error {
	var lookup *exec.Error
	if !errors.As(err, &lookup) && !errors.Is(err, fs.ErrPermission) {
		return err
	}
	info, statErr := os.Stat(path)
	var reason syscall.Errno
	switch {
	case errors.As(statErr, &reason):
	case statErr == nil && info.IsDir():
		reason = syscall.EISDIR
	default:
		reason = syscall.EACCES
	}
	return confine.ClassifyExecError(name, reason)
}

// StartPrepared starts the captured native invocation, registers its existing
// per-process owner, and releases current-authorized inputs. Failure kills and
// reaps this actual child; it never retries through another launch mechanism.
func StartPrepared(ctx context.Context, cmd *exec.Cmd) error {
	return StartPreparedWith(ctx, cmd, cmd.Start, TrackProcess)
}

// StartPreparedWith lets a retained transport keep its maintained native start
// algorithm while sharing the same admission, registration and settlement door.
// Neither callback grants authority or selects a fallback execution mechanism.
func StartPreparedWith(ctx context.Context, cmd *exec.Cmd, start func() error, register func(int) func()) error {
	if start == nil || register == nil {
		return fmt.Errorf("native start and owner are required")
	}
	state, err := claimPrepared(cmd)
	if err != nil {
		return err
	}
	if err := confine.ValidateProcessInputs(ctx, cmd); err != nil {
		return err
	}
	reported, err := state.reportServiceExit(cmd)
	if err != nil {
		return err
	}
	defer reported()
	startErr := start()
	if cmd.Process == nil {
		if startErr != nil {
			return startErr
		}
		return fmt.Errorf("native start returned no process")
	}
	releaseOwner := register(cmd.Process.Pid)
	var untrack func()
	if releaseOwner != nil {
		var once sync.Once
		untrack = func() { once.Do(releaseOwner) }
	}
	state.mu.Lock()
	closed := state.closed
	if !closed {
		state.untrack = untrack
	}
	state.mu.Unlock()
	fail := func(err error) error {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if untrack != nil {
			untrack()
		}
		state.mu.Lock()
		state.untrack = nil
		state.mu.Unlock()
		return err
	}
	if startErr != nil {
		return fail(startErr)
	}
	if closed || untrack == nil {
		return fail(fmt.Errorf("native process ownership unavailable or already released"))
	}
	if err := recordStarted(cmd, state.record); err != nil {
		return fail(err)
	}
	if err := state.confirm(ctx, cmd, 0); err != nil {
		return fail(fmt.Errorf("native launch handoff: %w", err))
	}
	return nil
}

// RunPrepared settles the same per-process lifecycle; specialized group,
// pipeline and PTY owners retain their existing tree guards instead.
func RunPrepared(ctx context.Context, cmd *exec.Cmd) error {
	if err := StartPrepared(ctx, cmd); err != nil {
		return err
	}
	_, err := WaitPrepared(cmd)
	return err
}

// reportServiceExit gives a relayed service's relay the pipe on which it confirms
// the exit. The returned function closes this process's copy of the relay's end.
func (state *preparedLifecycle) reportServiceExit(cmd *exec.Cmd) (func(), error) {
	if !relayedCommand(cmd) || commandSupervisor(cmd) {
		return func() {}, nil
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.closed {
		return nil, fmt.Errorf("prepared launch already released")
	}
	read, write, err := attachExitReport(cmd)
	if err != nil {
		return nil, err
	}
	state.exitReport = read
	return func() { _ = write.Close() }, nil
}

// WaitPrepared reaps a service started with StartPrepared, before its launch is
// released. The state is the service's own. It is nil when the launch broker did
// not confirm an exit: cmd.ProcessState is then only the relay's.
func WaitPrepared(cmd *exec.Cmd) (*os.ProcessState, error) {
	err := cmd.Wait()
	if !relayedCommand(cmd) || commandSupervisor(cmd) {
		return cmd.ProcessState, err
	}
	value, ok := preparedLifecycles.Load(cmd)
	if !ok {
		return nil, ErrBrokerExitUnknown
	}
	state := value.(*preparedLifecycle)
	state.mu.Lock()
	report := state.exitReport
	state.mu.Unlock()
	if report == nil || !exitConfirmed(report, cmd.ProcessState) {
		return nil, ErrBrokerExitUnknown
	}
	return cmd.ProcessState, err
}

func claimPrepared(cmd *exec.Cmd) (*preparedLifecycle, error) {
	value, ok := preparedLifecycles.Load(cmd)
	if !ok {
		return nil, fmt.Errorf("process lacks prepared lifecycle")
	}
	state := value.(*preparedLifecycle)
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.started || state.closed {
		return nil, fmt.Errorf("prepared process was already consumed")
	}
	state.started = true
	return state, nil
}
