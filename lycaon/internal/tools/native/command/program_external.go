package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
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
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
)

// ExternalStages launches literal argv under the admitted boundary.
type ExternalStages struct {
	ToolContext     tools.ToolContext
	Cwd             projectpaths.Resolved
	BaseEnvironment []string
	ObserveStage    func(tools.ToolContext, confine.StampedRefusal, []confine.EgressHost, bool)
	DeclareLaunch   func(ctx context.Context, tc tools.ToolContext, executionID, cwd string, argv []string) error
	// window observes the source changes of the program this launch belongs to.
	window *programWindow
}

var _ commandprogram.ExternalLauncher = ExternalStages{}

// Launch runs argv (after an optional "external --") with the request's
// streams and settles with the process's actual status.
func (l ExternalStages) Launch(ctx context.Context, request commandprogram.OperationRequest, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
	fields := externalFields(request.Argv)
	argv := fields.Values()
	if len(argv) == 0 {
		return refusedResult("COMMAND_OPERAND_INVALID"), fmt.Errorf("external launch requires a program")
	}
	tctx := l.ToolContext
	cwd := l.Cwd.Abs
	if cwd == "" {
		return refusedResult("COMMAND_OPERAND_INVALID"), fmt.Errorf("external launch requires a bound directory frame")
	}
	rootID := reachedRootID(tctx, l.Cwd)
	if l.Cwd.External {
		rootID = ""
	}
	policyTargets := []agentpolicy.Target{{RootID: rootID, Path: cwd, Mutation: true}}
	if err := tctx.CheckPolicyTargets(ctx, policyTargets); err != nil {
		return externalLaunchFailure(err, refusedResult("POLICY_CONTEXT_CHANGED")), err
	}
	if err := tools.ValidateWorkerBranch(ctx, tctx); err != nil {
		if ctx.Err() != nil {
			return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.NoEffect}, errors.Join(ctx.Err(), err)
		}
		return externalLaunchFailure(err, refusedResult("COMMAND_OPERAND_INVALID")), err
	}
	commandLine := (lycexec.Stage{Name: argv[0], Args: argv[1:]}).CommandLine()
	bound, err := bindCommandForegroundConfine(ctx, tctx, nil, nil, commandLine, "command", true)
	if err != nil {
		if ctx.Err() != nil {
			return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.NoEffect}, errors.Join(ctx.Err(), err)
		}
		return externalLaunchFailure(err, refusedResult("COMMAND_EXEC_DENIED")), err
	}
	defer bound.close(context.WithoutCancel(ctx))
	boundary := confine.BoundaryOf(bound.confinement)
	report := CommandConfinementReport(boundary, "", tools.LocalNetworkGrantOf(tctx), tctx.Files.PackageExecution)
	stage := bgprocess.ProgramStage{Boundary: boundary, Report: report}
	if bound.lease != nil {
		stage.Lease = bound.lease
	}
	settleJob := attachProgramStage(ctx, stage)
	// A launch that never starts its process still detaches the stage.
	defer settleJob(confine.SandboxRefusals{}, nil)
	launch := agentCommandLaunch(tctx, "command", bound.confinement, bound.lease, commandLine).WithTrustedEnvironment(l.BaseEnvironment)
	opts, err := lycexec.AgentLaunchOptions(launch, cwd, request.Environment, tctx.Host.HostResourcePathExtra)
	if err != nil {
		return refusedResult("COMMAND_OPERAND_INVALID"), toolrejection.RejectInvalidArguments("COMMAND_OPERAND_INVALID", map[string]any{"command": "external", "reason": err.Error(), "expected": "an environment without host-reserved keys"})
	}
	if _, err := lycexec.LaunchLookup(argv[0], opts); confine.IsCommandNotFound(err) {
		_, _ = fmt.Fprintf(nonNilWriter(streams.Error), "bash: %s: command not found\n", argv[0])
		return toolcontract.ProducerResult{Status: 127, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.NoEffect}, nil
	}
	opts.ServiceEnv = append([]string(nil), tctx.Host.HostResourceEnv...)
	opts.NoTimeout, opts.SeparateStderr, opts.Stdout, opts.HostConsumer = true, true, nonNilWriter(streams.Output), true
	opts.Child = confine.ProcessAttributes{Limits: childLimits(request.Process.Limits), IgnoreHangup: request.Process.IgnoreHangup}
	if streams.Input != nil && !commandprogram.IsNullInput(streams.Input) {
		opts.Stdin = &lycexec.StdinSpec{Reader: streams.Input}
	}
	if err := tctx.CheckPolicyTargets(ctx, policyTargets); err != nil {
		return externalLaunchFailure(err, refusedResult("POLICY_CONTEXT_CHANGED")), err
	}
	if _, err := tctx.Effects.Secrets.PrepareLocalDelivery(ctx); err != nil {
		if ctx.Err() != nil {
			return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.NoEffect}, errors.Join(ctx.Err(), err)
		}
		return externalLaunchFailure(err, refusedResult("COMMAND_EXEC_DENIED")), err
	}
	launchArgv, cleanupProcSubst, err := materializeExternalArgv(tctx.Host.SessionScratchDir, fields)
	if err != nil {
		return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.NoEffect}, err
	}
	defer cleanupProcSubst()
	if err := materializeExternalVersionArgs(ctx, tctx, launchArgv); err != nil {
		return externalLaunchFailure(err, refusedResult("COMMAND_RECORDS_NOT_AVAILABLE")), err
	}
	if _, err := tools.SaveLaunchDrafts(ctx, tctx); err != nil {
		if ctx.Err() != nil {
			return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.NoEffect}, errors.Join(ctx.Err(), err)
		}
		return externalLaunchFailure(err, refusedResult("TOOL_OWNER_FAILED")), err
	}
	release, err := l.window.enter(ctx, tctx, boundary)
	if err != nil {
		return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.NoEffect}, err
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
	opts.Started = func(pid int) { noteJobProcess(ctx, pid, launchArgv) }
	async, err := lycexec.StartPipelineAsync(ctx, []lycexec.Stage{{Name: launchArgv[0], Args: launchArgv[1:]}}, opts, nonNilWriter(streams.Output), nonNilWriter(streams.Error))
	if err != nil {
		if ctx.Err() != nil {
			return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectUnknown}, errors.Join(ctx.Err(), err)
		}
		if errors.Is(err, exec.ErrNotFound) || confine.IsCommandNotFound(err) {
			_, _ = fmt.Fprintf(nonNilWriter(streams.Error), "bash: %s: command not found\n", argv[0])
			return toolcontract.ProducerResult{Status: 127, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.NoEffect}, nil
		}
		return externalLaunchFailure(err, toolcontract.ProducerResult{Status: 127, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.NoEffect}), err
	}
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
		_, _ = async.Wait()
		detach()
		return ownerFailure(blockErr), blockErr
	}
	defer unblock()
	select {
	case <-async.Done():
	case <-ctx.Done():
		async.Kill()
	}
	run, waitErr := async.Wait()
	detach()
	l.settleStageConfine(ctx, tctx, bound, boundary, report, settleJob, commandLine, launchArgv, request.Environment, run)
	if run != nil && len(run.Stages) == 1 {
		request.Process.Times.Add(run.Stages[0].UserTime, run.Stages[0].SystemTime)
	}
	if ctx.Err() != nil {
		return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectUnknown}, errors.Join(ctx.Err(), waitErr)
	}
	if run == nil {
		return toolcontract.ProducerResult{Status: 127, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectUnknown}, waitErr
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

// programEnvironment uses the external launch environment for shell expansion.
func programEnvironment(tc tools.ToolContext) ([]string, error) {
	confinement, _ := confine.ConfinementFor(hitl.ActionConfineRequest(tools.ActionConfineInputsForContext(tc, nil)), "command_review")
	launch := agentCommandLaunch(tc, "command", confinement, nil, "")
	opts, err := lycexec.AgentLaunchOptions(launch, "", nil, tc.Host.HostResourcePathExtra)
	if err != nil {
		return nil, err
	}
	return lycexec.FinalProcessEnvironment(opts, nil)
}

// externalArgv drops the explicit "external --" selector.
func externalArgv(argv []string) []string {
	if len(argv) >= 2 && argv[0] == "external" && argv[1] == "--" {
		return argv[2:]
	}
	return argv
}

// externalFields drops the explicit "external --" selector while keeping the
// remaining Field values and any attached ProcessSubstitution references.
func externalFields(argv commandprogram.Fields) commandprogram.Fields {
	if len(argv) >= 2 && argv[0].Value == "external" && argv[1].Value == "--" {
		return argv[2:]
	}
	return argv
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

func externalLaunchFailure(err error, fallback toolcontract.ProducerResult) toolcontract.ProducerResult {
	var socketErr *confine.SocketResolveError
	if errors.As(err, &socketErr) {
		return refusedResult(capabilityrequest.SocketResolveReject(socketErr).Code)
	}
	if rejection := toolrejection.AsToolReject(err); rejection != nil {
		return refusedResult(rejection.Code)
	}
	return fallback
}

func refusedResult(code string) toolcontract.ProducerResult {
	return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerRefused, StopCode: strings.TrimSpace(code), EffectCertainty: toolcontract.NoEffect}
}

// launchClosure reports the executor's classification that an external
// producer ended by SIGPIPE after its host consumer stopped reading.
type launchClosure struct{ lycexec.StageRun }

func (launchClosure) Error() string { return "external producer stopped after its consumer closed" }

func (l ExternalStages) settleStageConfine(ctx context.Context, tctx tools.ToolContext, bound commandForegroundConfine, boundary confine.Boundary, report confine.Report, settleJob stageSettler, commandLine string, launchArgv, stageEnv []string, run *lycexec.PipelineResult) {
	settleCtx := context.WithoutCancel(ctx)
	refusals := bound.lease.SettledRefusals(settleCtx)
	network := bound.close(settleCtx)
	exitCode := 127
	settledProcesses := 0
	if run != nil {
		exitCode = run.ExitCode
		settledProcesses = run.SettledProcesses
		if len(run.Stages) == 1 {
			exitCode = run.Stages[0].ExitStatus()
		}
	}
	var sshRecoveries []confine.SSHRecoveryObservation
	if boundary.Applied {
		refusals, sshRecoveries = evaluateDirectSSHStage(settleCtx, tctx, boundary, commandLine, launchArgv, stageEnv, exitCode, network, refusals)
	}
	settleJob(refusals, network)
	if !boundary.Applied {
		return
	}
	termination := string(bgprocess.TerminationExited)
	var failed, succeeded []string
	switch {
	case ctx.Err() != nil:
		termination = string(bgprocess.TerminationReasonFromContext(ctx, bgprocess.TerminationStoppedByAgent))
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
		FailedStages:           failed,
		SucceededStages:        succeeded,
		TerminationReason:      termination,
		SettledProcesses:       settledProcesses,
		Refusals:               refusals,
		SSHRecoveries:          sshRecoveries,
	})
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

// materializeExternalVersionArgs writes each @output/versions/ file explicitly
// named in an installed program's expanded arguments before launch. Paths the
// program computes for itself are never pre-materialized.
func materializeExternalVersionArgs(ctx context.Context, tctx tools.ToolContext, argv []string) error {
	outputDir := strings.TrimSpace(tctx.Host.SessionOutputDir)
	if outputDir == "" || tctx.Source.History.Files == nil || len(argv) <= 1 {
		return nil
	}
	cleanOutput := filepath.Clean(outputDir)
	for _, arg := range argv[1:] {
		rel, ok := extractOutputVersionRel(cleanOutput, arg)
		if !ok {
			continue
		}
		_, _, err := sourcerelations.MaterializeVersionFile(ctx, tctx, nil, cleanOutput, rel)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			continue
		}
		if _, notRetained := sourcerelations.IsVersionNotRetained(err); notRetained {
			continue
		}
		return err
	}
	return nil
}

func extractOutputVersionRel(cleanOutputDir, arg string) (string, bool) {
	if area, rel, ok := projectroot.SessionAddress(arg); ok && area == projectroot.VirtualOutputLabel {
		if strings.HasPrefix(rel, "versions/") {
			return rel, true
		}
		return "", false
	}
	if !filepath.IsAbs(arg) {
		return "", false
	}
	rel, err := filepath.Rel(cleanOutputDir, filepath.Clean(arg))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	slash := filepath.ToSlash(rel)
	if strings.HasPrefix(slash, "versions/") {
		return slash, true
	}
	return "", false
}
