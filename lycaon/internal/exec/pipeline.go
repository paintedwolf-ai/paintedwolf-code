package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/argv"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/osprocess"
)

// PipelineWaitDelay bounds output draining after a command leader exits.
const PipelineWaitDelay = 5 * time.Second

// StageRun records one stage's outcome after a run.
type StageRun struct {
	Command string
	// ExitCode is nil for skipped stages.
	ExitCode *int
	// Failed reports a status that fails the stage's group: non-zero, except
	// SIGPIPE ending a stage whose reader finished first.
	Failed bool
	// expectedConsumerClosure is an executor-classified pipe settlement fact,
	// separate from raw signal status and owner/publication outcomes.
	expectedConsumerClosure bool
	// Skipped means the preceding group's exit status did not satisfy the connector.
	Skipped bool
	// Connector is empty for the first stage and defaults to a pipe for subsequent stages.
	Connector argv.Connector
	// UserTime and SystemTime are the processor time the stage's process
	// reported when it was reaped.
	UserTime, SystemTime time.Duration
	// SettledProcesses are the programs that this stage had left running and that
	// the host ended.
	SettledProcesses osprocess.Ended
}

// ExitStatus reports the stage's exit code, or -1 for a stage that never ran.
func (s StageRun) ExitStatus() int {
	if s.ExitCode == nil {
		return -1
	}
	return *s.ExitCode
}

// ExpectedConsumerClosure reports the executor's classified upstream closure.
// It does not erase the raw exit status or authorize file publication.
func (s StageRun) ExpectedConsumerClosure() bool { return s.expectedConsumerClosure }

// PipelineResult is the outcome of RunPipeline.
type PipelineResult struct {
	Stages   []StageRun
	ExitCode int
	// Signal names the signal behind ExitCode, when one ended the deciding stage.
	Signal string
	Output []byte
	// Stderr is separate only when requested.
	Stderr   []byte
	TimedOut bool
	// Interrupted records cancellation observed before the stages settled.
	Interrupted error
	// SettledProcesses are those of all stages.
	SettledProcesses osprocess.Ended
	// EndedByItself says that the last stages had ended before a stop or the time
	// limit reached them, so that what they left running goes on.
	EndedByItself bool
	// OutputLeftOpen says that such a program still has the output open. What it
	// writes there later is not kept.
	OutputLeftOpen bool
}

// FinalProcessEnvironment is the environment a launched program receives,
// including its confinement's proxy and Git SSH entries.
func FinalProcessEnvironment(opts ExecOpts, stageEnv map[string]string) ([]string, error) {
	env, err := processEnvironment(opts, stageEnv)
	if err != nil || opts.Launch.Confinement == nil {
		return env, err
	}
	boundary, err := confine.EnvironmentBoundary(*opts.Launch.Confinement)
	if err != nil {
		return nil, err
	}
	env = confine.ProcessEnvironment(env, boundary)
	env = withoutConfinedGitFsmonitor(env, boundary)
	if boundary.Network == confine.NetworkProxyOnly {
		if self, err := os.Executable(); err == nil {
			knownHosts, err := confine.PrepareSSHKnownHosts(boundary)
			if err != nil {
				return nil, fmt.Errorf("prepare SSH host keys: %w", err)
			}
			if socket := strings.TrimSpace(opts.Launch.ManagedGitSSHSocket); socket != "" {
				env = overlayProcessEnv(env, confine.ManagedGitSSHEnv(boundary, self, knownHosts, socket))
			} else {
				env = overlayProcessEnv(env, confine.GitSSHEnv(boundary, self, knownHosts))
			}
		}
	}
	return env, nil
}

func processEnvironment(opts ExecOpts, stageEnv map[string]string) ([]string, error) {
	provided := opts.Env
	if opts.Launch.reduced() {
		provided = ReducedEnviron()
	}
	if len(opts.Launch.ExtraEnv) > 0 {
		if provided == nil {
			provided = InheritedEnviron()
		}
		var extras []string
		for _, e := range opts.Launch.ExtraEnv {
			if strings.TrimSpace(e) != "" {
				extras = append(extras, e)
			}
		}
		provided = overlayProcessEnv(provided, extras)
	}
	inline := opts.InlineEnv
	if len(stageEnv) > 0 {
		merged := make(map[string]string, len(inline)+len(stageEnv))
		for k, v := range inline {
			merged[k] = v
		}
		for k, v := range stageEnv {
			merged[k] = v
		}
		inline = merged
	}
	env, err := buildProcessEnv(provided, inline, opts.PathExtra)
	if err != nil {
		return nil, err
	}
	if env == nil && provided != nil {
		// A non-nil empty environment prevents inheritance from the sidecar.
		env = []string{}
	}
	for _, e := range opts.AppendEnv {
		if strings.TrimSpace(e) != "" {
			env = append(env, e)
		}
	}
	var service []string
	for _, e := range opts.ServiceEnv {
		name, _, ok := strings.Cut(e, "=")
		if _, exported := inline[name]; ok && !exported {
			service = append(service, e)
		}
	}
	return overlayProcessEnv(env, service), nil
}

func configureStageCmdEnv(cmd *exec.Cmd, opts ExecOpts, stageEnv map[string]string) error {
	if opts.Dir != "" {
		cmd.Dir = opts.Dir
	}
	env, err := FinalProcessEnvironment(opts, stageEnv)
	if err != nil {
		return err
	}
	cmd.Env = env
	return nil
}

// PrepareCommand constructs a caller-managed subprocess.
func PrepareCommand(ctx context.Context, name string, args []string, opts ExecOpts) (*exec.Cmd, func(), error) {
	if err := opts.Launch.validate(); err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(name) == "" {
		return nil, nil, argv.ErrCommandRequired
	}
	if argv.ContainsShellMetacharacters(name) {
		return nil, nil, fmt.Errorf("%w: command name", argv.ErrShellMetacharacters)
	}
	lease, err := pipelineLease(nil)
	if err != nil {
		return nil, nil, err
	}
	owned := true
	defer func() {
		if owned {
			lease.Release()
		}
	}()
	cmd, cleanup, err := prepareNativeCommand(ctx, name, args, opts, nil, "")
	if err != nil {
		return nil, nil, err
	}
	if err := relayThroughBroker(cmd); err != nil {
		cleanup()
		return nil, nil, err
	}
	owned = false
	return cmd, func() { cleanup(); lease.Release() }, nil
}

// overlayProcessEnv replaces duplicate keys before appending overrides.
func overlayProcessEnv(base, overrides []string) []string {
	if len(overrides) == 0 {
		return base
	}
	keys := make(map[string]struct{}, len(overrides))
	for _, entry := range overrides {
		key, _, ok := strings.Cut(entry, "=")
		if ok && key != "" {
			keys[key] = struct{}{}
		}
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, replaced := keys[key]; replaced {
			continue
		}
		out = append(out, entry)
	}
	return append(out, overrides...)
}

type wiredStage struct {
	cmd     *exec.Cmd
	guard   runGuard
	cleanup func()
	// stdout is the read end of the pipe into the next stage.
	stdout     *os.File
	consumer   *consumerEvidence
	pipeWriter *os.File
	// intoNext writes this stage's output into that pipe.
	intoNext *consumerWriter
}

// redirectFiles holds the call-level copies of the output streams.
type redirectFiles struct {
	spec   *RedirectSpec
	stdout *os.File
	stderr *os.File
}

func validatePipelineStages(stages []Stage) error {
	if len(stages) == 0 {
		return fmt.Errorf("pipeline requires at least one stage")
	}
	for i, stage := range stages {
		if strings.TrimSpace(stage.Name) == "" {
			return fmt.Errorf("pipeline stage %d: %w", i, argv.ErrCommandRequired)
		}
		if argv.ContainsShellMetacharacters(stage.Name) {
			return fmt.Errorf("pipeline stage %d: %w in command name", i, argv.ErrShellMetacharacters)
		}
	}
	return ValidateStreams(stages)
}

func openRedirectFiles(spec *RedirectSpec) (redirectFiles, error) {
	files := redirectFiles{spec: spec}
	if spec == nil {
		return files, nil
	}
	var err error
	if spec.Stdout != nil {
		files.stdout, err = openOutputFile(spec, *spec.Stdout)
		if err != nil {
			return files, err
		}
	}
	if spec.Stderr != nil {
		// Shared targets need one descriptor to preserve write offsets.
		if spec.Stdout != nil && spec.Stderr.Location == spec.Stdout.Location {
			files.stderr = files.stdout
			return files, nil
		}
		files.stderr, err = openOutputFile(spec, *spec.Stderr)
		if err != nil {
			files.close()
			return files, err
		}
	}
	return files, nil
}

func (f redirectFiles) commit(ctx context.Context) error {
	if f.spec == nil || f.spec.Commit == nil {
		return nil
	}
	for i, pair := range []struct {
		file   *os.File
		target *OutputTarget
	}{{f.stdout, f.spec.Stdout}, {f.stderr, f.spec.Stderr}} {
		if pair.file == nil || pair.target == nil || (i == 1 && f.stderr == f.stdout) {
			continue
		}
		if err := commitOutputFile(ctx, f.spec, pair.file, *pair.target); err != nil {
			return err
		}
	}
	return nil
}

// openOutputFile opens a review buffer when output commits through Commit,
// and the destination itself otherwise.
func openOutputFile(spec *RedirectSpec, target OutputTarget) (*os.File, error) {
	if spec.Commit != nil {
		return os.CreateTemp("", "command-output-*")
	}
	return openRedirectFile(target.Location, target.Append)
}

func commitOutputFile(ctx context.Context, spec *RedirectSpec, file *os.File, target OutputTarget) error {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return spec.Commit(ctx, target.Location, file, target.Append)
}

func closeOutputFile(spec *RedirectSpec, file *os.File) {
	if file == nil {
		return
	}
	_ = file.Close()
	if spec != nil && spec.Commit != nil {
		_ = os.Remove(file.Name())
	}
}

func (f redirectFiles) close() {
	closeOutputFile(f.spec, f.stdout)
	if f.stderr != f.stdout {
		closeOutputFile(f.spec, f.stderr)
	}
}

// callStreams are the call's output writers every stage's default streams reach.
type callStreams struct {
	stdout io.Writer
	stderr io.Writer
}

func newCallStreams(opts ExecOpts, stdout, stderr io.Writer, redirect redirectFiles) callStreams {
	if opts.Stdout != nil {
		stdout = opts.Stdout
	}
	if redirect.stdout != nil {
		stdout = io.MultiWriter(stdout, redirect.stdout)
	}
	if redirect.stderr != nil {
		stderr = io.MultiWriter(stderr, redirect.stderr)
	}
	return callStreams{stdout: stdout, stderr: stderr}
}

func wirePipelineStages(
	runCtx context.Context,
	stages []Stage,
	opts ExecOpts,
	call callStreams,
	files *stageFiles,
) ([]wiredStage, error) {
	wired := make([]wiredStage, len(stages))
	for i, stage := range stages {
		guard, err := newRunGuard(opts.ProcessPriority)
		if err != nil {
			return nil, errors.Join(err, releaseWired(wired[:i]))
		}
		cmd, cleanup, err := prepareNativeCommand(runCtx, stage.Name, stage.Args, opts, stage.Env, "")
		if err != nil {
			return nil, errors.Join(err, guard.release(), releaseWired(wired[:i]))
		}
		cmd, cleanup, err = superviseCommand(cmd, cleanup, opts.ProcessPriority)
		if err != nil {
			return nil, errors.Join(err, guard.release(), releaseWired(wired[:i]))
		}
		guard.configure(cmd)
		wired[i] = wiredStage{cmd: cmd, guard: guard, cleanup: cleanup}
		if i < len(stages)-1 {
			reader, writer, err := os.Pipe()
			if err != nil {
				return nil, errors.Join(err, releaseWired(wired[:i+1]))
			}
			wired[i].stdout, wired[i].pipeWriter = reader, writer
		}
		if i == len(stages)-1 && opts.HostConsumer != nil {
			// Either descriptor may reach the downstream pipe after shell redirection.
			evidence := &consumerEvidence{host: opts.HostConsumer}
			wired[i].consumer = evidence
			call = callStreams{stdout: evidence.wrap(call.stdout), stderr: evidence.wrap(call.stderr)}
		}
		cmd.Stdout = stageSinkWriter(stage.Streams.StdoutSink(), wired[i].pipeWriter, call, files)
		cmd.Stderr = stageSinkWriter(stage.Streams.StderrSink(), wired[i].pipeWriter, call, files)
		if writer := wired[i].pipeWriter; writer != nil {
			sink := &consumerWriter{dest: writer, pipe: writer, consumerEnded: make(chan struct{}), consumerEvidence: &consumerEvidence{}}
			wired[i].intoNext = sink
			if cmd.Stdout == writer {
				cmd.Stdout = sink
				wired[i].consumer = sink.consumerEvidence
			}
			if cmd.Stderr == writer {
				cmd.Stderr = sink
				wired[i].consumer = sink.consumerEvidence
			}
		}
	}
	return wired, nil
}

// stageSinkWriter maps one descriptor's destination to a writer. A nil writer
// gives the child the null device.
func stageSinkWriter(sink argv.Sink, pipe *os.File, call callStreams, files *stageFiles) io.Writer {
	switch sink.Kind {
	case argv.SinkStdout:
		if pipe != nil {
			return pipe
		}
		return call.stdout
	case argv.SinkFile:
		return files.writer(sink.Path)
	case argv.SinkNull:
		return nil
	default:
		return call.stderr
	}
}

// startWiredStages starts every stage, or ends those it started. The caller
// releases them in either case.
func startWiredStages(ctx context.Context, wired []wiredStage, plan LaunchPlan, dir string, firstStage int, started func(pid int)) error {
	record := plan.startRecorder(dir)
	for i := range wired {
		err := confine.ValidateProcessInputs(ctx, wired[i].cmd)
		if err == nil {
			err = wired[i].guard.start(wired[i].cmd)
		}
		if err != nil {
			closePipelineReaders(wired)
			killWired(wired[:i])
			reapWired(wired[:i])
			return err
		}
		if wired[i].pipeWriter != nil && wired[i].consumer == nil {
			_ = wired[i].pipeWriter.Close()
			wired[i].pipeWriter = nil
		}
		err = wired[i].guard.onStarted(wired[i].cmd, record)
		if err == nil {
			err = plan.confirmStage(ctx, wired[i].cmd, firstStage+i)
		}
		if err != nil {
			closePipelineReaders(wired)
			killWired(wired[:i+1])
			reapWired(wired[:i+1])
			return err
		}
		if started != nil {
			pid := wired[i].guard.servedPID()
			if pid <= 0 {
				pid = wired[i].cmd.Process.Pid
			}
			started(pid)
		}
	}
	closePipelineReaders(wired)
	return nil
}

// reapWired waits on every started stage after setup fails.
func reapWired(stages []wiredStage) {
	for i := range stages {
		stageEnded(stages, i) // all of them were killed
	}
	for i := range stages {
		if stages[i].cmd != nil && stages[i].cmd.Process != nil {
			if stages[i].guard != nil {
				_ = stages[i].guard.wait(stages[i].cmd)
			} else {
				_ = stages[i].cmd.Wait()
			}
		}
	}
}

// stageEnded tells the stage before i that nobody waits for its output any more.
func stageEnded(stages []wiredStage, i int) {
	if i > 0 && stages[i-1].intoNext != nil {
		close(stages[i-1].intoNext.consumerEnded)
	}
}

func waitWiredStages(runCtx context.Context, wired []wiredStage) (interrupted error, waitErrs []error) {
	waitErrs = make([]error, len(wired))
	waitDone := make(chan struct{})
	go func() {
		var stages sync.WaitGroup
		for i := range wired {
			stages.Go(func() {
				if pipe := wired[i].pipeWriter; pipe != nil {
					defer func() { _ = pipe.Close() }()
				}
				if wired[i].guard != nil {
					waitErrs[i] = wired[i].guard.wait(wired[i].cmd)
				} else {
					waitErrs[i] = wired[i].cmd.Wait()
				}
				stageEnded(wired, i)
			})
		}
		stages.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-runCtx.Done():
		interrupted = runCtx.Err()
		// Synchronous teardown keeps the following wait ordered.
		terminateWired(wired)
		<-waitDone
	}
	return interrupted, waitErrs
}

// RunPipeline executes connected stages and returns the first counted failure.
func RunPipeline(ctx context.Context, stages []Stage, opts ExecOpts) (*PipelineResult, error) {
	return runPipeline(ctx, stages, opts, PipelineWaitDelay)
}

func runPipeline(ctx context.Context, stages []Stage, opts ExecOpts, waitDelay time.Duration) (*PipelineResult, error) {
	if err := opts.Launch.validate(); err != nil {
		return nil, err
	}
	if err := validatePipelineStages(stages); err != nil {
		return nil, err
	}

	lease, err := pipelineLease(stages)
	if err != nil {
		return nil, err
	}
	defer lease.Release()
	timeout := opts.Timeout
	if timeout <= 0 && !opts.NoTimeout {
		timeout = DefaultGitTimeout
	}
	maxOut := opts.MaxOutputBytes
	if maxOut <= 0 {
		maxOut = DefaultMaxOutputBytes
	}

	var runCtx context.Context
	var cancel context.CancelFunc
	if opts.NoTimeout {
		runCtx, cancel = context.WithCancel(ctx)
	} else {
		runCtx, cancel = context.WithTimeoutCause(ctx, timeout, errCommandDeadline)
	}
	defer cancel()

	stdinReader, closeStdin, err := openStdin(opts.Stdin)
	if err != nil {
		return nil, err
	}
	if closeStdin != nil {
		defer closeStdin()
	}

	redirect, err := openRedirectFiles(opts.Redirect)
	if err != nil {
		return nil, err
	}
	defer redirect.close()

	capture := newCappedOutput(maxOut, opts.KeepOutputTail)
	errCapture := capture
	if opts.SeparateStderr || opts.Stdout != nil {
		errCapture = newCappedOutput(maxOut, opts.KeepOutputTail)
	}

	if waitDelay <= 0 {
		waitDelay = PipelineWaitDelay
	}
	call := newCallStreams(opts, capture, errCapture, redirect)
	run := newSequenceRun(stages, opts, call, stdinReader, waitDelay)
	if err := run.start(runCtx); err != nil {
		if !errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			// A stage can emit output before launch confirmation finishes.
			// start has reaped all started stages, so their streams are drained.
			res := &PipelineResult{ExitCode: -1, Output: capture.Bytes()}
			if opts.SeparateStderr {
				res.Stderr = errCapture.Bytes()
			}
			if len(res.Output) != 0 || len(res.Stderr) != 0 {
				return res, err
			}
			return nil, err
		}
		run.timeout = commandTimeout(runCtx, run.started)
	} else {
		run.drive(runCtx)
	}

	res, err := run.finalize(capture.Bytes(), capture.Truncated(), maxOut)
	if res != nil && opts.SeparateStderr {
		res.Stderr = errCapture.Bytes()
	}
	if commitErr := redirect.commit(ctx); commitErr != nil {
		err = errors.Join(err, fmt.Errorf("%w: %w", ErrRedirectCommit, commitErr))
	}
	return res, err
}

func exitCodeFromWait(err error) int {
	if err == nil || errors.Is(err, exec.ErrWaitDelay) {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		// A shell reports a process a signal ended as 128 plus the signal.
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal())
		}
		return exitErr.ExitCode()
	}
	return -1
}

func killWired(stages []wiredStage) {
	for i := range stages {
		if stages[i].guard != nil {
			stages[i].guard.kill(stages[i].cmd)
		}
	}
}

// terminateWired asks every stage's tree to exit, with the guard's kill fallback.
func terminateWired(stages []wiredStage) {
	for i := range stages {
		if stages[i].guard != nil {
			stages[i].guard.terminate(stages[i].cmd)
		}
	}
}

// releaseWired frees the stages' resources and returns what stops left running.
func releaseWired(stages []wiredStage) error {
	var left []error
	for i := range stages {
		if stages[i].stdout != nil {
			_ = stages[i].stdout.Close()
		}
		if stages[i].pipeWriter != nil {
			_ = stages[i].pipeWriter.Close()
		}
		if stages[i].cleanup != nil {
			stages[i].cleanup()
		}
		if stages[i].guard != nil {
			left = append(left, stages[i].guard.release())
		}
	}
	return errors.Join(left...)
}
