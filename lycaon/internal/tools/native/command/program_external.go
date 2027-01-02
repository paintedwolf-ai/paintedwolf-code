package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/egressproxy"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command/programstages"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
)

// ExternalStages launches literal argv under the admitted boundary.
type ExternalStages struct {
	Boundary        *sandbox.Boundary
	ToolContext     tools.ToolContext
	Cwd             projectpaths.Resolved
	BaseEnvironment []string
	ObserveStage    func(tools.ToolContext, confine.StampedRefusal, []confine.EgressHost, bool)
	DeclareLaunch   func(ctx context.Context, tc tools.ToolContext, executionID, cwd string, argv []string) error
	// NotStarted hears that the program could not be started.
	NotStarted func()
	// window observes the source changes of the program this launch belongs to.
	window *programWindow
}

// Launch runs argv (after an optional "external --") with the request's
// streams and settles with the process's actual status.
func (l ExternalStages) Launch(ctx context.Context, request commandprogram.OperationRequest, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
	fields := externalFields(request.Argv)
	argv := fields.Values()
	if len(argv) == 0 {
		return refusedResult(policycode.CommandOperandInvalid), fmt.Errorf("external launch requires a program")
	}
	tctx := l.ToolContext
	cwd := l.Cwd.Abs
	if cwd == "" {
		return refusedResult(policycode.CommandOperandInvalid), fmt.Errorf("external launch requires a bound directory frame")
	}
	rootID := reachedRootID(tctx, l.Cwd)
	if l.Cwd.External {
		rootID = ""
	}
	policyTargets := []agentpolicy.Target{{RootID: rootID, Path: cwd, Mutation: true}}
	if err := tctx.CheckPolicyTargets(ctx, policyTargets); err != nil {
		return externalLaunchFailure(err, refusedResult(policycode.PolicyContextChanged))
	}
	if err := tools.ValidateWorkerBranch(ctx, tctx); err != nil {
		if ctx.Err() != nil {
			return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, errors.Join(ctx.Err(), err)
		}
		return externalLaunchFailure(err, refusedResult(policycode.CommandOperandInvalid))
	}
	commandLine := (lycexec.Stage{Name: argv[0], Args: argv[1:]}).CommandLine()
	bound, err := bindCommandForegroundConfine(ctx, tctx, nil, commandLine, "command", true)
	if err != nil {
		if ctx.Err() != nil {
			return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, errors.Join(ctx.Err(), err)
		}
		return externalLaunchFailure(err, refusedResult(policycode.CommandExecDenied))
	}
	defer bound.close(context.WithoutCancel(ctx))
	boundary := confine.BoundaryOf(bound.confinement)
	report := CommandConfinementReport(boundary, "", tools.LocalNetworkGrantOf(tctx), tctx.Files.PackageExecution)
	launch := agentCommandLaunch(tctx, "command", bound.confinement, bound.lease, commandLine).WithTrustedEnvironment(l.BaseEnvironment)
	opts, err := lycexec.AgentLaunchOptions(launch, cwd, request.Environment, tctx.Host.HostResourcePathExtra)
	if err != nil {
		return refusedResult(policycode.CommandOperandInvalid), errors.Join(err, projectpaths.RefuseOperandEarly(toolcontract.ExternalLaunchForm(), "", argv[0], "an environment without host-reserved keys"))
	}
	if _, err := lycexec.LaunchLookup(argv[0], opts); err != nil {
		return l.startFailure(ctx, err, argv[0], nonNilWriter(streams.Error))
	}
	opts.ServiceEnv = append([]string(nil), tctx.Host.HostResourceEnv...)
	opts.NoTimeout, opts.SeparateStderr, opts.Stdout, opts.HostConsumer = true, true, nonNilWriter(streams.Output), request.Process.ConsumerClosed
	opts.Child = confine.ProcessAttributes{Limits: childLimits(request.Process.Limits), IgnoreHangup: request.Process.IgnoreHangup}
	if streams.Input != nil && !commandprogram.IsNullInput(streams.Input) {
		stdin := streams.Input
		if osInput, ok := streams.Input.(commandprogram.OSFileInput); ok {
			file, err := osInput.MaterializeOSFile()
			if err != nil {
				return externalLaunchFailure(err, refusedResult(policycode.ToolOwnerFailed))
			}
			stdin = file
		}
		opts.Stdin = &lycexec.StdinSpec{Reader: stdin}
	}
	if err := tctx.CheckPolicyTargets(ctx, policyTargets); err != nil {
		return externalLaunchFailure(err, refusedResult(policycode.PolicyContextChanged))
	}
	if _, err := tctx.Effects.Secrets.PrepareLocalDelivery(ctx); err != nil {
		if ctx.Err() != nil {
			return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, errors.Join(ctx.Err(), err)
		}
		return externalLaunchFailure(err, refusedResult(policycode.CommandExecDenied))
	}
	launchArgv, cleanupArgv, refused, err := l.launchArgv(ctx, tctx, fields)
	if err != nil {
		return refused, err
	}
	defer cleanupArgv()
	if _, err := tools.SaveLaunchDrafts(ctx, tctx); err != nil {
		if ctx.Err() != nil {
			return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, errors.Join(ctx.Err(), err)
		}
		return externalLaunchFailure(err, refusedResult(policycode.ToolOwnerFailed))
	}
	release, err := l.window.enter(ctx, tctx, boundary)
	if err != nil {
		return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, err
	}
	defer release()
	if res, err := l.declareLaunchInputs(ctx, tctx, request.Invocation.Identity.ExecutionID, cwd, launchArgv); err != nil {
		return res, err
	}
	if tctx.Effects.Secrets.HasBoundValues() {
		opts.Launch.PrepareStage = func(ctx context.Context, _ int) (confine.ProcessDelivery, error) {
			delivery, err := tctx.Effects.Secrets.PrepareLocalDelivery(ctx)
			if err != nil {
				return nil, toolrejection.HeldHandOffReject("command", err)
			}
			return delivery, nil
		}
	}
	leave, err := programstages.Enter(ctx, commandFolder(tctx, cwd))
	if err != nil {
		return externalLaunchFailure(err, toolcontract.ProducerResult{Status: 127, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone})
	}
	defer leave()
	opts.Started = func(pid int) { noteJobProcess(ctx, pid, launchArgv) }
	async, err := lycexec.StartPipelineAsync(ctx, []lycexec.Stage{{Name: launchArgv[0], Args: launchArgv[1:]}}, opts, nonNilWriter(streams.Output), nonNilWriter(streams.Error))
	if err != nil {
		return l.startFailure(ctx, err, argv[0], nonNilWriter(streams.Error))
	}
	stage := bgprocess.ProgramStage{Boundary: boundary, Report: report}
	if bound.lease != nil {
		stage.Lease = bound.lease
	}
	settleJob := programstages.Attach(ctx, stage)
	logExternalLaunchProvenance(ctx, request.Invocation.Identity.ExecutionID, async.ExecutablePath())
	if bound.directIPApplied {
		tools.EmitDirectIPLifecycle(tctx, tools.DirectIPLifecycleStarted)
		defer tools.EmitDirectIPLifecycle(tctx, tools.DirectIPLifecycleCompleted)
	}
	detach := request.Process.Signals.Attach(func(sig commandprogram.Signal) bool {
		return async.Signal(syscall.Signal(sig.Number))
	})
	unblock, blockErr := async.ObserveWait(func() (func(), error) { return request.Wait.Process(ctx) })
	if blockErr != nil {
		async.Kill()
	} else {
		defer unblock()
		select {
		case <-async.Done():
		case <-ctx.Done():
			async.Kill()
		}
	}
	run, waitErr := async.Wait()
	detach()
	l.settleStageConfine(ctx, tctx, bound, boundary, report, settleJob, commandLine, launchArgv, request.Environment, run)
	if blockErr != nil {
		return ownerFailure(blockErr), blockErr
	}
	if run != nil && len(run.Stages) == 1 {
		request.Process.Times.Add(run.Stages[0].UserTime, run.Stages[0].SystemTime)
	}
	return settledLaunch(run, waitErr)
}

// settledLaunch tells how a program that was started has ended.
func settledLaunch(run *lycexec.PipelineResult, waitErr error) (toolcontract.ProducerResult, error) {
	if run != nil && run.Interrupted != nil {
		return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectUnknown}, errors.Join(run.Interrupted, waitErr)
	}
	if run == nil {
		return toolcontract.ProducerResult{Status: 127, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectUnknown}, waitErr
	}
	if errors.Is(waitErr, lycexec.ErrBrokerExitUnknown) {
		return ownerFailure(waitErr), waitErr
	}
	var socketErr *confine.SocketResolveError
	if errors.As(waitErr, &socketErr) {
		reject := capabilityrequest.SocketResolveReject(socketErr)
		return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, StopCode: reject.Code, EffectCertainty: toolcontract.EffectAttempted}, reject
	}
	status := run.ExitCode
	if len(run.Stages) == 1 {
		status = run.Stages[0].ExitStatus()
		if run.Stages[0].ExpectedConsumerClosure() {
			status = 141
		}
	}
	if status < 0 || status > 255 {
		status = 255
	}
	// An external process may have done anything it was confined to do.
	result := toolcontract.ProducerResult{Status: status, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: status == 0, EffectCertainty: toolcontract.EffectAttempted}
	if len(run.Stages) == 1 && run.Stages[0].ExpectedConsumerClosure() {
		// The executor's own SIGPIPE classification travels to pipeline settlement.
		return result, errors.Join(waitErr, launchClosure{run.Stages[0]})
	}
	return result, waitErr
}

// startFailure settles a launch whose program did not start.
func (l ExternalStages) startFailure(ctx context.Context, err error, program string, stderr io.Writer) (toolcontract.ProducerResult, error) {
	if ctx.Err() != nil {
		return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectUnknown}, errors.Join(ctx.Err(), err)
	}
	if reject := projectpaths.StartFolderReject(ctx, err, l.Cwd.DisplayPath); reject != nil {
		return externalLaunchFailure(reject, refusedResult(policycode.CwdOutOfScope))
	}
	if status, reason, ok := l.shellStartFailure(ctx, err, program); ok {
		if l.NotStarted != nil {
			l.NotStarted()
		}
		return notStarted(stderr, status, reason), nil
	}
	return externalLaunchFailure(err, toolcontract.ProducerResult{Status: 127, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone})
}

// The statuses a shell gives a command that did not start: one that it did not
// find, and one that it found and could not run.
const (
	statusNotFound    = 127
	statusNotRunnable = 126
)

// shellStartFailure reads how Bash reports that program did not start: its
// status, and the word or path it tried with the reason. It reports false when
// the host, not the program, is why nothing started.
func (l ExternalStages) shellStartFailure(ctx context.Context, err error, program string) (status int, reason string, ok bool) {
	if errors.Is(err, osexec.ErrNotFound) || confine.IsCommandNotFound(err) {
		return statusNotFound, program + ": command not found", true
	}
	path, errno, refused := confine.StartRefusal(err)
	if !refused {
		// The arguments also pass through the host's own helper.
		if !errors.Is(err, syscall.E2BIG) {
			return 0, "", false
		}
		errno = syscall.E2BIG
	}
	if path == "" || strings.ContainsRune(program, '/') {
		path = program
	}
	status, text := statusNotRunnable, projectpaths.UtilityMessage(errno)
	if errors.Is(errno, syscall.ENOENT) {
		status = statusNotFound
	}
	if script, info, openErr := l.openGuardedRead(ctx, path); openErr == nil {
		defer func() { _ = script.Close() }()
		if info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			if interpreter := l.unusableInterpreter(ctx, script); interpreter != "" {
				return statusNotRunnable, path + ": " + interpreter + ": bad interpreter: " + text, true
			}
			if status == statusNotFound {
				// The file is there, but not the loader that it needs.
				text = "cannot execute: required file not found"
			}
		}
	}
	return status, path + ": " + text, true
}

func (l ExternalStages) openGuardedRead(ctx context.Context, target string) (*os.File, os.FileInfo, error) {
	if !filepath.IsAbs(target) {
		target = filepath.Join(l.Cwd.Abs, target)
	}
	resolved, err := projectpaths.ResolveRead(ctx, l.Boundary, l.ToolContext, target)
	if err != nil {
		return nil, nil, err
	}
	if err := projectpaths.AdmitRuledRead(l.ToolContext, resolved.Abs); err != nil {
		return nil, nil, err
	}
	file, err := resolved.OpenRead(ctx, l.ToolContext, nil)
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	return file, info, nil
}

// unusableInterpreter is the interpreter on the first line of a script, if the
// system cannot run it.
func (l ExternalStages) unusableInterpreter(ctx context.Context, file *os.File) string {
	start, err := io.ReadAll(io.LimitReader(file, 256))
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(string(start), "\n")
	named, isScript := strings.CutPrefix(line, "#!")
	words := strings.Fields(named)
	if !isScript || len(words) == 0 {
		return ""
	}
	if interp, info, err := l.openGuardedRead(ctx, words[0]); err == nil {
		_ = interp.Close()
		if !info.IsDir() && info.Mode()&0o111 != 0 {
			return ""
		}
	}
	return words[0]
}

// notStarted settles a command that did not start as a shell does: the reason on
// stderr and an ordinary status, after which the script goes on.
func notStarted(stderr io.Writer, status int, reason string) toolcontract.ProducerResult {
	_, _ = fmt.Fprintf(stderr, "bash: %s\n", reason)
	return toolcontract.ProducerResult{Status: status, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}
}

// runEmptyWord settles a command whose word is empty after expansion. There is
// no program to review or start, so only its redirections take place.
func (d *ProgramDispatcher) runEmptyWord(ctx context.Context, request commandprogram.OperationRequest, streams commandprogram.Streams) (commandprogram.CallOutcome, error) {
	d.noteNotStarted(request)
	request.OperationID, request.Argv = ":", commandprogram.Fields{{Value: ":", Span: request.Argv[0].Span}}
	return d.InvokeEvaluator(ctx, request, streams, func(_ context.Context, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
		return notStarted(nonNilWriter(streams.Error), statusNotFound, ": command not found"), nil
	})
}

// noteNotStarted keeps the variables without a value in the word that named a
// program which did not start, for the program's result.
func (d *ProgramDispatcher) noteNotStarted(request commandprogram.OperationRequest) {
	words := externalFields(request.Argv)
	if len(words) == 0 || len(words[0].UnsetExpansions()) == 0 {
		return
	}
	word := words[0]
	unstarted := tools.UnstartedProgram{Program: request.Marks.Shown(word.Value), Line: request.Invocation.Span.Line}
	for _, unset := range word.UnsetExpansions() {
		unstarted.Unset = append(unstarted.Unset, unset.Name)
	}
	d.run.tc.Effects.Out.AddUnstartedProgram(unstarted)
}

// Installed reports whether the confined launch would find name: the same
// final PATH, launch directory and environment as Launch.
func (l ExternalStages) Installed(name string, environment []string) bool {
	opts, err := lycexec.AgentLaunchOptions(lycexec.LaunchPlan{}.WithTrustedEnvironment(l.BaseEnvironment), l.Cwd.Abs, environment, l.ToolContext.Host.HostResourcePathExtra)
	if err != nil {
		return false
	}
	_, err = lycexec.LaunchLookup(name, opts)
	return err == nil
}

// programEnvironment is the external launch environment. Shell expansion reads
// it and every program inherits it, so a folder has one name in both.
func programEnvironment(tc tools.ToolContext, added ...string) ([]string, error) {
	confinement, _ := confine.ConfinementFor(hitl.ActionConfineRequest(tools.ActionConfineInputsForContext(tc, nil)), "command_review")
	launch := projectpaths.WithFolderVariables(tc, agentCommandLaunch(tc, "command", confinement, nil, "")).WithExtraEnv(added...)
	opts, err := lycexec.AgentLaunchOptions(launch, "", nil, tc.Host.HostResourcePathExtra)
	if err != nil {
		return nil, err
	}
	return lycexec.FinalProcessEnvironment(opts, nil)
}

// externalArgv drops the explicit "external --" selector.
func externalArgv(argv []string) []string {
	if len(argv) >= 2 && toolcontract.IsExternalLaunchForm(argv[0]) && argv[1] == "--" {
		return argv[2:]
	}
	return argv
}

// externalFields drops the explicit "external --" selector while keeping the
// remaining Field values and any attached ProcessSubstitution references.
func externalFields(argv commandprogram.Fields) commandprogram.Fields {
	if len(argv) >= 2 && toolcontract.IsExternalLaunchForm(argv[0].Value) && argv[1].Value == "--" {
		return argv[2:]
	}
	return argv
}

// launchArgv gives every argument the path the process opens: a FIFO for a
// process substitution, a staged copy for a retained version.
func (l ExternalStages) launchArgv(ctx context.Context, tctx tools.ToolContext, fields commandprogram.Fields) ([]string, func(), toolcontract.ProducerResult, error) {
	argv, closeFIFOs, err := materializeExternalArgv(tctx.Host.SessionScratchDir, fields)
	if err != nil {
		return nil, nil, toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, err
	}
	argv, removeVersions, err := sourcerelations.StageExternalVersionArgs(ctx, l.Boundary, tctx, argv)
	if err != nil {
		closeFIFOs()
		result, cause := externalLaunchFailure(err, refusedResult(policycode.CommandRecordsNotAvailable))
		return nil, nil, result, cause
	}
	return argv, func() { removeVersions(); closeFIFOs() }, toolcontract.ProducerResult{}, nil
}

// materializeExternalArgv creates one FIFO per distinct ProcessSubstitution
// referenced in fields and replaces only the FieldPart spans carrying a
// non-nil Substitution with the corresponding FIFO path. Literal /dev/fd/N
// strings in ordinary fields remain untouched.
func materializeExternalArgv(scratchDir string, fields commandprogram.Fields) ([]string, func(), error) {
	var streams []lycexec.ProcessSubstitutionStream
	indexBySubst := map[*commandprogram.ProcessSubstitution]int{}
	for _, field := range fields {
		for _, part := range field.Parts() {
			subst := part.Substitution
			if subst == nil {
				continue
			}
			if _, seen := indexBySubst[subst]; seen {
				continue
			}
			stream := lycexec.ProcessSubstitutionStream{}
			switch {
			case subst.IsInput():
				reader, ok := subst.OpenReader()
				if !ok {
					continue
				}
				stream.Reader = reader
			case subst.IsOutput():
				writer, ok := subst.OpenWriter()
				if !ok {
					continue
				}
				stream.Writer = writer
			default:
				continue
			}
			indexBySubst[subst] = len(streams)
			streams = append(streams, stream)
		}
	}
	if len(streams) == 0 {
		return fields.Values(), func() {}, nil
	}
	fifoPaths, cleanup, err := lycexec.BindProcessSubstitutions(scratchDir, streams)
	if err != nil {
		return nil, func() {}, err
	}
	argv := make([]string, len(fields))
	for i, field := range fields {
		parts := field.Parts()
		if len(parts) == 0 {
			argv[i] = field.Value
			continue
		}
		var b strings.Builder
		for _, part := range parts {
			if idx, ok := indexBySubst[part.Substitution]; ok {
				b.WriteString(fifoPaths[idx])
			} else {
				b.WriteString(part.Value)
			}
		}
		argv[i] = b.String()
	}
	return argv, cleanup, nil
}

func nonNilWriter(w io.Writer) io.Writer {
	if w == nil {
		return io.Discard
	}
	return w
}

func externalLaunchFailure(err error, fallback toolcontract.ProducerResult) (toolcontract.ProducerResult, error) {
	var socketErr *confine.SocketResolveError
	if errors.As(err, &socketErr) {
		err = capabilityrequest.SocketResolveReject(socketErr)
	}
	if rejection := toolrejection.AsToolReject(err); rejection != nil {
		return refusedResult(rejection.Code), err
	}
	return fallback, err
}

func refusedResult(code policycode.Code) toolcontract.ProducerResult {
	return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerRefused, StopCode: code, EffectCertainty: toolcontract.EffectNone}
}

// launchClosure reports the executor's classification that an external
// producer ended by SIGPIPE after its host consumer stopped reading.
type launchClosure struct{ lycexec.StageRun }

func (launchClosure) Error() string { return "external producer stopped after its consumer closed" }

func (l ExternalStages) settleStageConfine(ctx context.Context, tctx tools.ToolContext, bound commandForegroundConfine, boundary confine.Boundary, report confine.Report, settleJob programstages.Settler, commandLine string, launchArgv, stageEnv []string, run *lycexec.PipelineResult) {
	settleCtx := context.WithoutCancel(ctx)
	refusals := bound.lease.SettledRefusals(settleCtx)
	network := bound.close(settleCtx)
	exitCode := 127
	var settledProcesses osprocess.Ended
	var outputOpen bool
	if run != nil {
		exitCode = run.ExitCode
		settledProcesses, outputOpen = run.SettledProcesses, run.OutputLeftOpen
		if len(run.Stages) == 1 {
			exitCode = run.Stages[0].ExitStatus()
		}
	}
	var sshRecoveries []confine.SSHRecoveryObservation
	if boundary.Applied {
		refusals, sshRecoveries = evaluateDirectSSHStage(settleCtx, tctx, boundary, commandLine, launchArgv, stageEnv, exitCode, network, refusals)
	}
	end := bgprocess.StageEnd{Refusals: refusals, Network: network}
	if !boundary.Applied && settledProcesses.Count == 0 && !outputOpen {
		settleJob(end)
		return
	}
	termination := string(bgprocess.TerminationExited)
	var failed, succeeded []string
	var program string
	if len(launchArgv) > 0 {
		program = launchArgv[0]
	}
	switch {
	case run != nil && run.TimedOut:
		termination = string(bgprocess.TerminationTimedOut)
	case run != nil && run.Interrupted != nil:
		termination = string(bgprocess.TerminationReasonFromContext(ctx, bgprocess.TerminationStopped))
	case run == nil:
		failed = []string{commandLine}
	case len(run.Stages) == 1:
		if run.Stages[0].Failed {
			failed = []string{commandLine}
		} else if commandLine != "" {
			succeeded = []string{commandLine}
		}
	case run.ExitCode != 0:
		failed = []string{commandLine}
	default:
		if commandLine != "" {
			succeeded = []string{commandLine}
		}
	}
	stamped := confine.StampRefusal("command", tctx.Identity.SessionID, boundary, confine.RefusalContext{
		MediatedNetwork:        network,
		RemotePackageExecution: report.RemotePackageExecution,
		CommandLine:            commandLine,
		Program:                program,
		FailedStages:           failed,
		SucceededStages:        succeeded,
		TerminationReason:      termination,
		SettledProcesses:       settledProcesses,
		OutputLeftOpen:         outputOpen,
		Refusals:               refusals,
		SSHRecoveries:          sshRecoveries,
	})
	end.Programs = stamped.Observation.ProgramRefusals()
	settleJob(end)
	if l.ObserveStage != nil {
		l.ObserveStage(tctx, stamped, network, bound.directIPApplied)
		return
	}
	if tctx.Effects.Out != nil {
		tctx.Effects.Out.Facts = tools.ApplyRefusalFacts(tctx.Effects.Out.Facts, stamped)
		tools.CaptureExternalAccess(tctx, network, bound.directIPApplied)
	}
}

func (d *ProgramDispatcher) recordExternalStage(admitted tools.ToolContext, stamped confine.StampedRefusal, hosts []confine.EgressHost, directIPApplied bool) {
	if d == nil || d.run == nil || d.run.tc.Effects.Out == nil {
		return
	}
	d.run.tc.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) {
		out.Facts = tools.ApplyRefusalFacts(out.Facts, stamped)
		childTC := admitted
		childTC.Effects.Out = out
		tools.CaptureExternalAccess(childTC, hosts, directIPApplied)
	})
}

// reachedNetworkURLs names the destinations beyond this machine a stage's
// processes connected to, in the URL form the evidence ledger keys hosts by.
func reachedNetworkURLs(hosts []confine.EgressHost) []string {
	var urls []string
	for _, h := range hosts {
		if !h.Allowed || h.Attempts == 0 || h.Host == "" || egress.SyntacticLoopback(h.Host) {
			continue
		}
		var scheme string
		switch egressproxy.Transport(h.Transport) {
		case egressproxy.TransportHTTPConnect:
			scheme = "https"
		case egressproxy.TransportHTTPRequest:
			scheme = "http"
		default:
			// SOCKS tunnels and unknown transports carry a raw TCP stream.
			scheme = "tcp"
		}
		u := url.URL{Scheme: scheme, Host: h.Host}
		if h.Port != 0 {
			u.Host = net.JoinHostPort(h.Host, strconv.Itoa(int(h.Port)))
		}
		if scheme == "http" {
			u.Path = h.RequestPath
		}
		urls = appendUniqueProvenanceStrings(urls, u.String())
	}
	return urls
}
